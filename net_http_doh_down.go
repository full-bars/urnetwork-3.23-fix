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
	miss      bool
	responded bool
	exhausted bool
}

type dohStage[R any] func(ctx context.Context, settings *DohSettings, servers []DohServer) dohStageReply[R]

// askWhileDown is a lookup while the primaries are marked down. It asks the
// named servers and one default, in turn over the defaults, so a dead list is
// not waited for. The backups follow after a head start, and the other defaults
// when the backups fail or stay silent. A response of any kind from a primary
// clears the mark and keeps out the backups not yet asked.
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

	stageCtx, stageCancel := context.WithCancel(ctx)
	defer stageCancel()
	backupCtx, backupCancel := context.WithCancel(stageCtx)
	defer backupCancel()

	start := func(ctx context.Context, servers []DohServer) chan dohStageReply[R] {
		reply := make(chan dohStageReply[R], 1)
		go HandleError(func() {
			reply <- ask(ctx, &staged, servers)
		})
		return reply
	}

	firstC := start(stageCtx, first)
	var backupC, restC chan dohStageReply[R]
	backupStarted, restStarted := false, false
	backupTimer := time.NewTimer(stagger*time.Duration(len(named)) + head)
	defer backupTimer.Stop()
	var restTimer <-chan time.Time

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

	// the response of the first default, when it was not an answer
	var said *dohStageReply[R]
	var last dohStageReply[R]
	exhausted := true
	primaryResponded := false
	end := func(reply dohStageReply[R]) dohStageReply[R] {
		state.observe(primaryResponded, reply.responded || reply.exhausted)
		return reply
	}
	for firstC != nil || backupC != nil || restC != nil {
		select {
		case reply := <-firstC:
			firstC = nil
			last = reply
			exhausted = exhausted && reply.exhausted
			if reply.responded {
				primaryResponded = true
				if reply.answered {
					return end(reply)
				}
				// the other defaults may still have an answer
				said = &reply
				backupCancel()
				backupC, backupStarted, restTimer = nil, true, nil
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
			if reply.responded {
				return end(reply)
			}
			startRest()
		case <-restTimer:
			startRest()
		case reply := <-restC:
			restC = nil
			last = reply
			exhausted = exhausted && reply.exhausted
			if reply.responded {
				primaryResponded = true
				if said != nil && !reply.answered && said.miss {
					return end(*said)
				}
				return end(reply)
			}
		}
	}
	if said != nil {
		return end(*said)
	}
	last.exhausted = exhausted
	return end(last)
}
