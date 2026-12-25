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

	handoffDrainParent(drainCtx, func() {}, &HotswapParentSession{}, os.Getpid(), true)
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

// The drain parent exits through os.Exit without waiting for the recorder's
// clean-shutdown close, so the drain itself must push pending vitals to the
// segment files before exitFunc fires - here with no persistence goroutine
// running at all, which is the worst case for the flush.
func TestHotswapDrainFlushesVitalsBeforeExit(t *testing.T) {
	_, _, lp := setupLifetimeCollectorTest(t)
	useLifetimeStore(t, lp)
	useClientIdentityTracker(t)

	dir := t.TempDir()
	recorder := newVitalsRecorder(filepath.Join(dir, "vitals"))
	for i := int64(0); i < vitalsCoarsePerBucket; i++ {
		recorder.record(vitalsSample{Unix: i * 10, Goroutines: 7})
	}
	recorder.record(vitalsSample{Unix: 60, Goroutines: 9}) // partial bucket: only the exit flush folds it
	activeVitals.Store(recorder)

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
		activeVitals.CompareAndSwap(recorder, nil)
		_ = recorder.close()
		lifetimeCollectorMu.Lock()
		lifetimeCollectorDone = oldCollDone
		lifetimeCollectorCancel = oldCollCancel
		lifetimeCollectorMu.Unlock()
	})

	// No collector and no persistence goroutine: nothing else can write.
	lifetimeCollectorMu.Lock()
	lifetimeCollectorDone = nil
	lifetimeCollectorCancel = nil
	lifetimeCollectorMu.Unlock()

	handoffDrainParent(drainCtx, func() {}, &HotswapParentSession{}, os.Getpid(), true)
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

	restored := newVitalsRecorder(filepath.Join(dir, "vitals"))
	if err := restored.load(); err != nil {
		t.Fatalf("vitals segment after drain: %v", err)
	}
	defer func() { _ = restored.close() }()
	_, coarse := restored.history()
	if len(coarse) != 2 || coarse[0].Unix != 0 || coarse[0].Count != 6 || coarse[1].Unix != 60 || coarse[1].Count != 1 {
		t.Fatalf("vitals after drain exit: %+v, want buckets at 0 (6 samples) and 60 (partial)", coarse)
	}
}
