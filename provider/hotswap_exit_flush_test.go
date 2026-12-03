package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// handoffDrainParent exits through os.Exit, so its own final flush is the only
// writer when no collector or client service goroutine is running. Both stores
// must hold the last values.
func TestHotswapDrainFlushesStoresWithoutCollectors(t *testing.T) {
	dir, counters, lp := setupLifetimeCollectorTest(t)
	if err := connect.RestoreMetricsCounters(counters); err != nil {
		t.Fatal(err)
	}
	clientPath := filepath.Join(dir, "client_identities.json")
	now := time.Now()
	tracker, err := loadClientIdentityTracker(clientPath, now)
	if err != nil {
		t.Fatal(err)
	}
	oldStore := lifetimeStore
	lifetimeStore = loadLifetimeMetrics(lp)
	lifetimeStore.Add(0, 0, 0, 0, 0, 0, 4321)
	lifetimeStore.AddMoved(8765)
	oldExit := exitFunc
	exited := make(chan int, 1)
	exitFunc = func(code int) { exited <- code }
	clientIdentityService.Lock()
	oldTracker := clientIdentityService.tracker
	oldClientDone := clientIdentityService.done
	oldClientCancel := clientIdentityService.cancel
	clientIdentityService.Unlock()
	lifetimeCollectorMu.Lock()
	oldCollDone := lifetimeCollectorDone
	oldCollCancel := lifetimeCollectorCancel
	lifetimeCollectorMu.Unlock()
	t.Cleanup(func() {
		ResetHotSwapStateForTest()
		exitFunc = oldExit
		lifetimeStore = oldStore
		connect.SetNATClientObserver(nil)
		clientIdentityService.Lock()
		clientIdentityService.tracker = oldTracker
		clientIdentityService.done = oldClientDone
		clientIdentityService.cancel = oldClientCancel
		clientIdentityService.Unlock()
		lifetimeCollectorMu.Lock()
		lifetimeCollectorDone = oldCollDone
		lifetimeCollectorCancel = oldCollCancel
		lifetimeCollectorMu.Unlock()
	})

	// No service goroutine and no collector: nothing else can write these.
	clientIdentityService.Lock()
	clientIdentityService.tracker = tracker
	clientIdentityService.done = nil
	clientIdentityService.cancel = nil
	clientIdentityService.Unlock()
	lifetimeCollectorMu.Lock()
	lifetimeCollectorDone = nil
	lifetimeCollectorCancel = nil
	lifetimeCollectorMu.Unlock()
	tracker.Observe(connect.Id{3}, now)

	drainCtx, endDrain := context.WithCancel(context.Background())
	handoffDrainParent(drainCtx, func() {}, &HotswapParentSession{}, os.Getpid())
	endDrain()
	if !waitForHotswapDrain(5 * time.Second) {
		t.Fatal("waitForHotswapDrain timed out")
	}
	select {
	case code := <-exited:
		if code != 0 {
			t.Fatalf("handoffDrainParent exit code = %d, want 0", code)
		}
	case <-time.After(time.Second):
		t.Fatal("exitFunc was not called")
	}

	b, m := loadLifetimeMetrics(lp).TrafficTotals()
	if b != 4321 || m != 8765 {
		t.Fatalf("lifetime store after drain: billed=%d moved=%d, want 4321/8765", b, m)
	}
	reloaded, err := loadClientIdentityTracker(clientPath, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot(now).Lifetime; got != 1 {
		t.Fatalf("client store after drain: lifetime=%d, want 1", got)
	}
}
