package connect

import (
	"context"
	"slices"
	"time"
)

// How long the one default asked while the primaries are down is alone, and how
// long the backups then are, before more servers are asked.
const dohDownHeadStart = time.Second

// What one group of servers said.
type dohStageReply[R any] struct {
	value R
	// an answer the lookup can end with
	answered bool
	// "no such name" or no records
	miss bool
	// a response the first stage ends the lookup on, an answer or not
	final     bool
	responded bool
	exhausted bool
	// only a private address of a public platform name (checkDohAnswer)
	lastResort bool
}

type dohStage[R any] func(ctx context.Context, settings *DohSettings, servers []DohServer) dohStageReply[R]

// askWhileDown is a lookup while the primaries are marked down. It asks the
// named servers and one default, in turn over the defaults, so a dead list is
// not waited for. The backups follow after a head start, and the other defaults
// when the backups fail or stay silent. A response of any kind from a primary
// clears the mark and keeps out the backups not yet asked. An answer ends the
// lookup at once. A response with no answer waits for the stages before its own.
// After a last resort every server is asked, and a public answer is waited for
// only briefly.
func askWhileDown[R any](
	ctx context.Context,
	state *dohPrimaryState,
	settings *DohSettings,
	primaries []DohServer,
	backups []DohServer,
	ask dohStage[R],
) dohStageReply[R] {
	named := []DohServer{}
	defaults := []DohServer{}
	for _, server := range primaries {
		if slices.Contains(settings.NamedRemoteDohUrls, server.Url) {
			named = append(named, server)
		} else {
			defaults = append(defaults, server)
		}
	}
	first := named
	rest := defaults
	if 0 < len(defaults) {
		i := int((state.probeNext.Add(1) - 1) % uint64(len(defaults)))
		first = slices.Concat(named, defaults[i:i+1])
		rest = slices.Concat(defaults[:i], defaults[i+1:])
	}

	// a short lookup brings the launches closer, so that all fit in it
	head := dohDownHeadStart
	stagger := settings.DohServerStagger
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		head = min(head, remaining/4)
		stagger = min(stagger, remaining/time.Duration(2*(len(primaries)+len(backups))))
	}
	staged := *settings
	staged.DohServerStagger = stagger
	// one reservation for the lookup: the stages overlap, and each reserving
	// would leave a small budget's later stages waiting for the first
	if settings.MemoryTarget != nil {
		if !settings.MemoryTarget.Acquire(ctx, dohQueryReserveByteCount) {
			return dohStageReply[R]{}
		}
		defer settings.MemoryTarget.Release(dohQueryReserveByteCount)
		staged.MemoryTarget = nil
	}
	stageSettings := &staged

	stageCtx, stageCancel := context.WithCancel(ctx)
	defer stageCancel()
	backupCtx, backupCancel := context.WithCancel(stageCtx)
	defer backupCancel()

	start := func(ctx context.Context, servers []DohServer) chan dohStageReply[R] {
		reply := make(chan dohStageReply[R], 1)
		settings := stageSettings
		go HandleError(func() {
			reply <- ask(ctx, settings, servers)
		})
		return reply
	}

	firstC := start(stageCtx, first)
	var backupC, restC chan dohStageReply[R]
	backupStarted, restStarted := false, false
	backupTimer := time.NewTimer(stagger*time.Duration(len(named)) + head)
	defer backupTimer.Stop()
	var restTimer, lastResortTimer <-chan time.Time

	startBackups := func() {
		if backupStarted || ctx.Err() != nil {
			return
		}
		backupStarted = true
		backupC = start(backupCtx, backups)
		restTimer = time.After(stagger*time.Duration(len(backups)-1) + head)
	}
	startRest := func() {
		if restStarted || len(rest) == 0 || ctx.Err() != nil {
			return
		}
		restStarted = true
		restC = start(stageCtx, rest)
	}

	// the responses with no answer, held by the stage that gave them
	var firstSaid, backupSaid, restSaid, lastResort *dohStageReply[R]
	var last dohStageReply[R]
	exhausted := true
	primaryResponded := false
	end := func(reply dohStageReply[R]) dohStageReply[R] {
		state.observe(primaryResponded, reply.responded || reply.exhausted)
		return reply
	}
	// a server gave an address: a public one may still come, from any server
	holdLastResort := func(reply dohStageReply[R]) {
		if !reply.lastResort || lastResort != nil {
			return
		}
		lastResort = &reply
		hurried := *stageSettings
		hurried.DohServerStagger = 0
		stageSettings = &hurried
		lastResortTimer = time.After(dohLastResortWait)
		startBackups()
		startRest()
	}
	// whether a held response has no earlier stage left to wait for
	settled := func() bool {
		if lastResort != nil || firstC != nil {
			return false
		}
		return backupSaid != nil || restSaid != nil && backupC == nil
	}
wait:
	for !settled() && (firstC != nil || backupC != nil || restC != nil) {
		select {
		case reply := <-firstC:
			firstC = nil
			last = reply
			exhausted = exhausted && reply.exhausted
			holdLastResort(reply)
			if reply.responded {
				primaryResponded = true
				if reply.answered || reply.final {
					return end(reply)
				}
				// the other defaults may still have an answer
				firstSaid = &reply
				if lastResort == nil {
					backupCancel()
					backupC, backupStarted, restTimer = nil, true, nil
				}
				startRest()
			} else {
				startBackups()
			}
		case <-backupTimer.C:
			startBackups()
		case reply := <-backupC:
			backupC = nil
			last = reply
			exhausted = exhausted && reply.exhausted
			holdLastResort(reply)
			if reply.responded {
				if reply.answered {
					return end(reply)
				}
				backupSaid = &reply
				restTimer = nil
			} else {
				startRest()
			}
		case <-restTimer:
			startRest()
		case reply := <-restC:
			restC = nil
			last = reply
			exhausted = exhausted && reply.exhausted
			holdLastResort(reply)
			if reply.responded {
				primaryResponded = true
				if reply.answered {
					return end(reply)
				}
				restSaid = &reply
			}
		case <-lastResortTimer:
			break wait
		}
	}
	// an address before none, and a default before a backup. Between two
	// defaults, "no such name" before a failure code.
	switch {
	case lastResort != nil:
		return end(*lastResort)
	case firstSaid != nil && (restSaid == nil || firstSaid.miss):
		return end(*firstSaid)
	case restSaid != nil:
		return end(*restSaid)
	case backupSaid != nil:
		return end(*backupSaid)
	}
	last.exhausted = exhausted
	return end(last)
}
