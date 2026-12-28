package connect

import (
	"context"
	"net/netip"
	"net/url"
	"slices"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// How long the one default asked while the primaries are down is alone, and how
// long the backups then are, before more servers are asked.
const dohDownHeadStart = time.Second

// How long a "no such name" or empty reply waits for the servers asked before it.
const dohMissHoldCap = 3 * time.Second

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
	// any DNS response from a server, even when checkDohAnswer stripped all addresses
	anyResponded bool
	exhausted    bool
	// only a private address of a public platform name (checkDohAnswer)
	lastResort bool
	// a miss the lookup ended on because dohMissHoldCap or a deadline ended the wait
	capped bool
	// whether this reply came from the backup servers
	fromBackup bool
}

// clampDohNegativeTtl lowers the negative TTL of a raw "no such name" or empty
// response to limit. A response it cannot rewrite is returned as it is.
func clampDohNegativeTtl(response []byte, limit time.Duration) []byte {
	var message dnsmessage.Message
	if message.Unpack(response) != nil {
		return response
	}
	seconds := uint32(max(limit, 0) / time.Second)
	for i := range message.Authorities {
		if soa, ok := message.Authorities[i].Body.(*dnsmessage.SOAResource); ok {
			message.Authorities[i].Header.TTL = min(message.Authorities[i].Header.TTL, seconds)
			soa.MinTTL = min(soa.MinTTL, seconds)
		}
	}
	clamped, err := message.Pack()
	if err != nil {
		return response
	}
	return clamped
}

// dohServerIpFamily reports 4 or 6 when the server url hosts an IP literal, and
// 0 otherwise.
func dohServerIpFamily(rawUrl string) int {
	u, err := url.Parse(rawUrl)
	if err != nil {
		return 0
	}
	addr, err := netip.ParseAddr(u.Hostname())
	if err != nil {
		return 0
	}
	if addr.Unmap().Is4() {
		return 4
	}
	return 6
}

// selectDownProbeServers picks the first-stage probe defaults and the remaining
// defaults. When defaults include both IPv4 and IPv6 literals, one default of
// each family is probed so a one-family host does not waste probes on an
// unreachable family.
func selectDownProbeServers(state *dohPrimaryState, named []DohServer, defaults []DohServer) (first []DohServer, rest []DohServer, dualProbe bool) {
	if len(defaults) == 0 {
		return named, nil, false
	}
	var v4, v6, other []DohServer
	for _, server := range defaults {
		switch dohServerIpFamily(server.Url) {
		case 4:
			v4 = append(v4, server)
		case 6:
			v6 = append(v6, server)
		default:
			other = append(other, server)
		}
	}
	if 0 < len(v4) && 0 < len(v6) {
		n := state.probeNext.Add(1) - 1
		i4 := int(n % uint64(len(v4)))
		i6 := int(n % uint64(len(v6)))
		first = slices.Concat(named, v4[i4:i4+1], v6[i6:i6+1])
		rest = slices.Concat(v4[:i4], v4[i4+1:], v6[:i6], v6[i6+1:], other)
		return first, rest, true
	}
	i := int((state.probeNext.Add(1) - 1) % uint64(len(defaults)))
	first = slices.Concat(named, defaults[i:i+1])
	rest = slices.Concat(defaults[:i], defaults[i+1:])
	return first, rest, false
}

type dohStage[R any] func(ctx context.Context, settings *DohSettings, servers []DohServer) dohStageReply[R]

// askWhileDown is a lookup while the primaries are marked down. It asks the
// named servers and one default (or one per family on a dual-stack list), in
// turn over the defaults, so a dead list is not waited for. The backups follow
// after a head start, after checking the other family's defaults when family is
// set, and the other defaults follow when the backups fail or stay silent. A
// response of any kind from a primary clears the mark and keeps out the backups
// not yet asked. An answer ends the lookup at once, while a still-running probe
// finishes in the background so slow working defaults still clear the mark. A
// response with no answer waits for the stages before its own, and a "no such
// name" or empty reply for no longer than dohMissHoldCap. After a last resort
// every server is asked, and a public answer is waited for only briefly.
func askWhileDown[R any](
	ctx context.Context,
	probeParent context.Context,
	state *dohPrimaryState,
	family *dohFamilyStage,
	settings *DohSettings,
	primaries []DohServer,
	backups []DohServer,
	ask dohStage[R],
	askOther dohStage[R],
) dohStageReply[R] {
	startTime := time.Now()
	named := []DohServer{}
	defaults := []DohServer{}
	for _, server := range primaries {
		if slices.Contains(settings.NamedRemoteDohUrls, server.Url) {
			named = append(named, server)
		} else {
			defaults = append(defaults, server)
		}
	}
	first, rest, dualProbe := selectDownProbeServers(state, named, defaults)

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
	// would leave a small budget's later stages waiting for the first. The
	// reservation is released on return so a detached probe does not block the
	// next lookup on a one-query budget.
	if settings.MemoryTarget != nil {
		if !settings.MemoryTarget.Acquire(ctx, dohQueryReserveByteCount) {
			family.end(false, false)
			return dohStageReply[R]{}
		}
		defer settings.MemoryTarget.Release(dohQueryReserveByteCount)
		staged.MemoryTarget = nil
	}
	// a group of servers holds its miss until all of them finish, so the cap
	// starts when the first one arrives
	missSeen := make(chan struct{}, 1)
	staged.missSeen = func() {
		select {
		case missSeen <- struct{}{}:
		default:
		}
	}
	stageSettings := &staged

	stageCtx, stageCancel := context.WithCancel(ctx)
	defer stageCancel()
	backupCtx, backupCancel := context.WithCancel(stageCtx)
	defer backupCancel()

	// The probe uses probeParent (the cache lifecycle when available) bounded by
	// RequestTimeout so a backup answer at 1s does not cancel a slow but working
	// default before it can reply and clear the down mark.
	probeBase := probeParent
	if probeBase == nil {
		probeBase = ctx
	}
	probeTimeout := settings.RequestTimeout
	if probeTimeout <= 0 {
		probeTimeout = 5 * time.Second
	}
	firstCtx, firstCancel := context.WithTimeout(probeBase, probeTimeout)
	probeDetached := false
	defer func() {
		if !probeDetached {
			firstCancel()
		}
	}()

	startWith := func(runCtx context.Context, runSettings *DohSettings, servers []DohServer, fn dohStage[R]) chan dohStageReply[R] {
		reply := make(chan dohStageReply[R], 1)
		go HandleError(func() {
			reply <- fn(runCtx, runSettings, servers)
		})
		return reply
	}
	start := func(runCtx context.Context, servers []DohServer) chan dohStageReply[R] {
		return startWith(runCtx, stageSettings, servers, ask)
	}

	firstSettings := stageSettings
	if dualProbe && len(named) == 0 {
		noStagger := *stageSettings
		noStagger.DohServerStagger = 0
		firstSettings = &noStagger
	}
	firstC := startWith(firstCtx, firstSettings, first, ask)
	var backupC, restC chan dohStageReply[R]
	backupStarted, restStarted := false, false
	backupTimer := time.NewTimer(stagger*time.Duration(len(named)) + head)
	defer backupTimer.Stop()
	var restTimer, lastResortTimer, missTimer <-chan time.Time
	startMissCap := func() {
		if missTimer == nil {
			missTimer = time.After(dohMissHoldCap)
		}
	}
	capped := false
	deadlineCutShort := false

	startRest := func() {
		if restStarted || len(rest) == 0 || stageCtx.Err() != nil {
			return
		}
		restStarted = true
		restC = start(stageCtx, rest)
	}
	startBackups := func() {
		if backupStarted || stageCtx.Err() != nil {
			return
		}
		backupStarted = true
		// end our family stage before waiting on the other family so two down
		// families never wait on each other
		family.end(false, false)
		if dohBackupDisabled.Load() && (family == nil || askOther == nil) {
			startRest()
			return
		}
		runSettings := stageSettings
		reply := make(chan dohStageReply[R], 1)
		go HandleError(func() {
			if family != nil && askOther != nil {
				useOther, skipBackups := family.otherResultWhileDown(backupCtx)
				if skipBackups {
					reply <- dohStageReply[R]{}
					return
				}
				if useOther {
					if others := family.otherDohServers(settings, primaries); 0 < len(others) && backupCtx.Err() == nil {
						otherReply := askOther(backupCtx, runSettings, others)
						if !otherReply.exhausted {
							reply <- otherReply
							return
						}
					}
				}
			}
			// the switch is read again: it may have been turned off since the lookup began
			if backupCtx.Err() != nil || dohBackupDisabled.Load() {
				reply <- dohStageReply[R]{}
				return
			}
			backupReply := ask(backupCtx, runSettings, backups)
			backupReply.fromBackup = true
			reply <- backupReply
		})
		backupC = reply
		restTimer = time.After(stagger*time.Duration(len(backups)-1) + head)
	}

	// the responses with no answer, held by the stage that gave them
	var firstSaid, backupSaid, restSaid, lastResort *dohStageReply[R]
	var last dohStageReply[R]
	exhausted := true
	primaryResponded := false
	end := func(reply dohStageReply[R]) dohStageReply[R] {
		family.end(primaryResponded, reply.answered && !reply.fromBackup)
		reply.capped = (capped || deadlineCutShort) && reply.miss && !reply.answered
		if !probeDetached {
			state.observe(startTime, primaryResponded, firstC == nil && (reply.responded || reply.exhausted))
		}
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
		if firstSaid != nil {
			return restC == nil
		}
		return (backupSaid != nil && restC == nil) || (restSaid != nil && backupC == nil)
	}
	ctxDone := ctx.Done()
wait:
	for !settled() && (firstC != nil || backupC != nil || restC != nil) {
		select {
		case reply := <-firstC:
			firstC = nil
			last = reply
			exhausted = exhausted && reply.exhausted
			holdLastResort(reply)
			if reply.responded || reply.anyResponded {
				primaryResponded = true
			}
			if reply.responded {
				family.end(true, reply.answered)
				if reply.answered || reply.final {
					return end(reply)
				}
				// the other defaults may still have an answer
				firstSaid = &reply
				if reply.miss {
					startMissCap()
				}
				if lastResort == nil {
					backupCancel()
					backupC, backupStarted, restTimer = nil, true, nil
				}
				startRest()
			} else {
				family.end(false, false)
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
					if reply.fromBackup && firstC != nil && ctx.Err() == nil {
						probeDetached = true
						ch := firstC
						go HandleError(func() {
							defer firstCancel()
							probeReply := <-ch
							if probeReply.responded || probeReply.anyResponded {
								state.responded()
							} else if probeReply.exhausted {
								state.observe(startTime, false, true)
							}
						})
					}
					return end(reply)
				}
				backupSaid = &reply
				startMissCap()
				restTimer = nil
				startRest()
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
			if reply.responded || reply.anyResponded {
				primaryResponded = true
			}
			if reply.responded {
				family.end(true, reply.answered)
				if reply.answered {
					return end(reply)
				}
				restSaid = &reply
				if reply.miss {
					startMissCap()
				}
			}
		case <-missSeen:
			startMissCap()
		case <-missTimer:
			// every group still asked ends now, with what it has. A held last
			// resort has its own, shorter wait.
			if lastResort == nil {
				capped = true
				stageCancel()
				firstCancel()
			}
		case <-ctxDone:
			ctxDone = nil
			if !settled() {
				deadlineCutShort = true
			}
			firstCancel()
		case <-lastResortTimer:
			break wait
		}
	}
	// an address before none, a miss before a failure code, and a default
	// before a backup.
	switch {
	case lastResort != nil:
		return end(*lastResort)
	case firstSaid != nil && firstSaid.miss:
		return end(*firstSaid)
	case restSaid != nil && restSaid.miss:
		return end(*restSaid)
	case backupSaid != nil && backupSaid.miss:
		return end(*backupSaid)
	case firstSaid != nil:
		return end(*firstSaid)
	case restSaid != nil:
		return end(*restSaid)
	case backupSaid != nil:
		return end(*backupSaid)
	}
	last.exhausted = exhausted
	return end(last)
}
