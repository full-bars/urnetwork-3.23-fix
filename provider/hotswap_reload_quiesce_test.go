package main

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// A proxy reload stalled inside its held section cannot be cancelled, and the
// drain's quiesce used to wait on it with no bound: the parent never reached
// its final flush or its exit branches. The drain now gives the reload a
// bounded wait and still exits cleanly, and must say that the quiesce did not
// complete.
func TestHotswapDrainBoundedReloadQuiesce(t *testing.T) {
	_, counters, lp := setupLifetimeCollectorTest(t)
	if err := connect.RestoreMetricsCounters(counters); err != nil {
		t.Fatal(err)
	}

	oldStore := lifetimeStore
	lifetimeStore = loadLifetimeMetrics(lp)
	oldExit := exitFunc
	exited := make(chan int, 1)
	exitFunc = func(code int) { exited <- code }
	oldQuiesce := hotswapReloadQuiesceTimeout
	hotswapReloadQuiesceTimeout = 100 * time.Millisecond
	clientIdentityService.Lock()
	oldTracker := clientIdentityService.tracker
	clientIdentityService.tracker = &clientIdentityTracker{}
	clientIdentityService.Unlock()

	// Hold the reload slot for the whole drain, as a stalled reload does.
	reloader := &ProxyReloader{}
	reloader.mu.Lock()
	activeProxyReloader.Store(reloader)

	t.Cleanup(func() {
		reloader.mu.Unlock()
		activeProxyReloader.Store(nil)
		// Never restore shared state under a live drain: a late drain would
		// reach the real os.Exit. Join first, and leave the test hook in
		// place if it cannot be joined.
		if !waitForHotswapDrain(10 * time.Second) {
			t.Log("hotswap drain did not finish; leaving the test exit hook installed")
			return
		}
		ResetHotSwapStateForTest()
		exitFunc = oldExit
		lifetimeStore = oldStore
		hotswapReloadQuiesceTimeout = oldQuiesce
		connect.SetNATClientObserver(nil)
		clientIdentityService.Lock()
		clientIdentityService.tracker = oldTracker
		clientIdentityService.Unlock()
		lifetimeCollectorMu.Lock()
		lifetimeCollectorDone = nil
		lifetimeCollectorMu.Unlock()
	})

	drainCtx, endDrain := context.WithCancel(context.Background())
	handoffDrainParent(drainCtx, func() {}, &HotswapParentSession{}, os.Getpid(), true)
	endDrain()

	if !waitForHotswapDrain(5 * time.Second) {
		t.Fatal("drain did not reach its exit while a proxy reload held the slot")
	}
	select {
	case code := <-exited:
		if code != 0 {
			t.Fatalf("handoffDrainParent exit code = %d, want 0", code)
		}
	case <-time.After(time.Second):
		t.Fatal("exitFunc was not called")
	}
}
