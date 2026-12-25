package main

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestHotswapDrainSamplesAfterProviderWorkersStop(t *testing.T) {
	_, _, lp := setupLifetimeCollectorTest(t)
	oldStore := lifetimeStore
	lifetimeStore = loadLifetimeMetrics(lp)
	oldExit := exitFunc
	exited := make(chan int, 1)
	exitFunc = func(code int) { exited <- code }
	t.Cleanup(func() {
		ResetHotSwapStateForTest()
		exitFunc = oldExit
		lifetimeStore = oldStore
	})
	connect.RegisterProxy(77001, "10.9.9.9:1080", "10.9.9.9:1080")
	bw := connect.RegisterProxyBandwidth(77001)
	defer connect.UnregisterProxy(77001)

	ctx, cancel := context.WithCancel(context.Background())
	startLifetimeCollector(ctx)
	workersStopped := trackProviderWorkers()
	drainFinishedEarly := make(chan bool, 1)
	go func() {
		defer workersStopped()
		<-ctx.Done()
		// A worker that is slow to stop. The timeout only bounds how long a
		// drain that does not wait gets to finish first.
		select {
		case code := <-exited:
			exited <- code
			drainFinishedEarly <- true
		case <-time.After(300 * time.Millisecond):
			drainFinishedEarly <- false
		}
		bw.TotalRx.Add(700)
	}()

	drainCtx, endDrain := context.WithCancel(context.Background())
	handoffDrainParent(drainCtx, cancel, &HotswapParentSession{}, os.Getpid(), true)
	endDrain()
	if <-drainFinishedEarly {
		t.Fatal("drain exited before the provider workers stopped")
	}
	if !waitForHotswapDrain(5 * time.Second) {
		t.Fatal("waitForHotswapDrain timed out")
	}
	if _, moved := loadLifetimeMetrics(lp).TrafficTotals(); moved != 700 {
		t.Fatalf("moved after drain = %d, want 700", moved)
	}
}

// A collector stuck holding trafficMu must not cost the exit path its final
// process-local bytes: the sample falls back to the store mutex alone, and the
// flush still gets a usable bound after the sample loop spent the deadline.
func TestFlushLifetimeOnExitSamplesWhileCollectorHoldsTrafficMu(t *testing.T) {
	_, _, lp := setupLifetimeCollectorTest(t)
	oldStore := lifetimeStore
	lifetimeStore = loadLifetimeMetrics(lp)
	t.Cleanup(func() { lifetimeStore = oldStore })
	lifetimeCollectorMu.Lock()
	oldCollDone := lifetimeCollectorDone
	lifetimeCollectorDone = make(chan struct{}) // never closed: the collector never stops
	lifetimeCollectorMu.Unlock()
	t.Cleanup(func() {
		lifetimeCollectorMu.Lock()
		lifetimeCollectorDone = oldCollDone
		lifetimeCollectorMu.Unlock()
	})

	connect.RegisterProxy(77002, "10.1.1.1:1080", "10.1.1.1:1080")
	bw := connect.RegisterProxyBandwidth(77002)
	defer connect.UnregisterProxy(77002)
	bw.BillableRx.Add(50)

	// The stalled collector holds the reset-ordering lock for the whole exit.
	lifetimeStore.trafficMu.Lock()

	start := time.Now()
	flushLifetimeAndClientsOnExit(100 * time.Millisecond)
	lifetimeStore.trafficMu.Unlock()
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("flushLifetimeAndClientsOnExit took %v, expected a bounded wait", elapsed)
	}
	if b, _ := loadLifetimeMetrics(lp).TrafficTotals(); b != 50 {
		t.Fatalf("billed = %d, want the 50 bytes preserved despite the busy collector", b)
	}
}
