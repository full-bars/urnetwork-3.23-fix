package main

import (
	"sync"
	"time"
)

// exitWriteBudget bounds each block of last writes of an exit or a handoff. A
// var so tests can shorten it.
var exitWriteBudget = 10 * time.Second

// exitWritesRunning counts the blocks still writing, an abandoned one included.
var exitWritesRunning sync.WaitGroup

// writeBeforeExit runs the last writes of an exit or a handoff and returns when
// they finish or the budget is spent. A state disk that stopped answering must
// not keep a drained provider from exiting or handing over.
func writeBeforeExit(writes func()) {
	done := make(chan struct{})
	exitWritesRunning.Add(1)
	go func() {
		defer exitWritesRunning.Done()
		defer close(done)
		writes()
	}()
	select {
	case <-done:
	case <-time.After(exitWriteBudget):
		tlog("⚠️ [exit] the last writes did not finish within %s, going on without them\n", exitWriteBudget)
	}
}

// shutdownExitCode is the code main exits with. The drain exits by itself, but
// main can get there first when the drain's last writes are slow. A supervisor
// that restarts on failure must then still see that the successor died.
func shutdownExitCode() int {
	if hotswapCandidateDied.Load() {
		return 1
	}
	return 0
}

// writeLastState writes what only this process holds. main calls it once all
// goroutines have finished, before it exits.
func writeLastState(closeDohCache func()) {
	writeBeforeExit(func() {
		tlog("[provider] exiting\n")
		// First, because the later steps can use up the whole budget and
		// nothing else keeps the totals since the last periodic flush.
		flushMetricsCountersOnExit()
		if globalEnforcementLog != nil {
			globalEnforcementLog.flush()
		}
		if shutdownExitCode() == 0 {
			critLogBounded(exitLogWait, "PROVIDER EXIT: normal shutdown (code=0)")
		} else {
			critLogBounded(exitLogWait, "PROVIDER EXIT: hotswap candidate died (code=1)")
		}
		// Explicitly close the DoH cache and flush retention events before
		// os.Exit(0) since defers do not run on os.Exit. Both are idempotent —
		// safe if already called by their defer (flushRetentionEvents guards on
		// retentionEventClosed; closeDohCache is safe to call twice).
		closeDohCache()
		flushRetentionEvents()
		FlushPersistentErrors()
		flushLifetimeAndClientsOnExit(5 * time.Second)
		// the recorder's own close runs on a goroutine that nothing waits for
		flushClientLimitLogOnExit(5 * time.Second)
		flushVitalsOnExit(5 * time.Second)
		forceAuditPersist()
		if !globalProxyUDPCheck.flushPersistWithin(2 * time.Second) {
			tlog("[proxy][udp] probe state flush timed out\n")
		}
	})
}
