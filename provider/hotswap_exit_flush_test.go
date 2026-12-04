package main

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// handoffDrainParent exits through os.Exit, so its own final flush is the only
// writer when no collector goroutine is running. The store must hold the last
// values, the client count included.
func TestHotswapDrainFlushesStoresWithoutCollectors(t *testing.T) {
	_, counters, lp := setupLifetimeCollectorTest(t)
	if err := connect.RestoreMetricsCounters(counters); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	useLifetimeStore(t, lp)
	lifetimeStore.Add(0, 0, 0, 0, 0, 0, 4321)
	lifetimeStore.AddMoved(8765)
	tracker := useClientIdentityTracker(t)
	oldExit := exitFunc
	exited := make(chan int, 1)
	exitFunc = func(code int) { exited <- code }
	lifetimeCollectorMu.Lock()
	oldCollDone := lifetimeCollectorDone
	oldCollCancel := lifetimeCollectorCancel
	lifetimeCollectorMu.Unlock()
	drainCtx, endDrain := context.WithCancel(context.Background())
	var drainDone <-chan struct{}
	t.Cleanup(func() {
		endDrain()
		if drainDone != nil {
			<-drainDone
		}
		ResetHotSwapStateForTest()
		exitFunc = oldExit
		connect.SetNATClientObserver(nil)
		lifetimeCollectorMu.Lock()
		lifetimeCollectorDone = oldCollDone
		lifetimeCollectorCancel = oldCollCancel
		lifetimeCollectorMu.Unlock()
	})

	// No collector: nothing else can write the store.
	lifetimeCollectorMu.Lock()
	lifetimeCollectorDone = nil
	lifetimeCollectorCancel = nil
	lifetimeCollectorMu.Unlock()
	tracker.Observe(connect.Id{3}, now)

	handoffDrainParent(drainCtx, func() {}, &HotswapParentSession{}, os.Getpid())
	hotswapDrainMu.Lock()
	drainDone = hotswapDrainDone
	hotswapDrainMu.Unlock()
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

	reloaded := loadLifetimeMetrics(lp)
	b, m := reloaded.TrafficTotals()
	if b != 4321 || m != 8765 {
		t.Fatalf("lifetime store after drain: billed=%d moved=%d, want 4321/8765", b, m)
	}
	if got := clientTotal(reloaded); got != 1 {
		t.Fatalf("clients after drain: %d, want 1", got)
	}
}
