package main

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// The drain takes the final bandwidth sample before the proxy workers are
// joined, so bytes a worker moves on its way out reach the raw counters (which
// flush later) but never the lifetime totals. The exit flush must wait for the
// workers whose slice this drain owns, the way the normal shutdown path does.
func TestHotswapDrainWaitsForProxyWorkersBeforeFinalSample(t *testing.T) {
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
	oldExit := exitFunc
	exited := make(chan int, 1)
	exitFunc = func(code int) { exited <- code }
	clientIdentityService.Lock()
	oldTracker := clientIdentityService.tracker
	oldClientDone := clientIdentityService.done
	clientIdentityService.Unlock()
	// The drain's exit flush flushes whatever tracker the service holds, and
	// the store is replaced above: keep both at their own values.
	clientIdentityService.Lock()
	clientIdentityService.tracker = tracker
	clientIdentityService.done = nil
	clientIdentityService.Unlock()

	connect.RegisterProxy(77001, "10.9.9.9:1080", "10.9.9.9:1080")
	bw := connect.RegisterProxyBandwidth(77001)
	defer connect.UnregisterProxy(77001)
	bw.BillableRx.Add(600)
	bw.TotalRx.Add(1200)

	// A proxy worker that moves its last bytes after cancellation, exactly as
	// the real workers do on their way out.
	workerCtx, cancelWorker := context.WithCancel(context.Background())
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseWorker := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseWorker)
	proxyWorkerWG.Add(1)
	go func() {
		defer proxyWorkerWG.Done()
		<-workerCtx.Done()
		<-release
		bw.BillableTx.Add(111)
		bw.TotalTx.Add(222)
	}()

	// Teardown releases the worker and joins the drain before restoring
	// anything. A drain that outlived the test's bounded waits must never be
	// handed the real os.Exit, and it must not observe restored globals: if it
	// cannot be joined, its exit hook stays installed.
	t.Cleanup(func() {
		releaseWorker()
		if !waitForHotswapDrain(10 * time.Second) {
			t.Log("hotswap drain did not finish; leaving the test exit hook installed")
			return
		}
		ResetHotSwapStateForTest()
		exitFunc = oldExit
		lifetimeStore = oldStore
		connect.SetNATClientObserver(nil)
		clientIdentityService.Lock()
		clientIdentityService.tracker = oldTracker
		clientIdentityService.done = oldClientDone
		clientIdentityService.Unlock()
		lifetimeCollectorMu.Lock()
		lifetimeCollectorDone = nil
		lifetimeCollectorMu.Unlock()
	})

	drainCtx, endDrain := context.WithCancel(context.Background())
	handoffDrainParent(drainCtx, cancelWorker, &HotswapParentSession{}, os.Getpid())
	endDrain()

	if waitForHotswapDrain(250 * time.Millisecond) {
		releaseWorker()
		t.Fatal("the final bandwidth sample was taken while a proxy worker was still running")
	}
	releaseWorker()
	if !waitForHotswapDrain(5 * time.Second) {
		t.Fatal("hotswap drain did not finish after the worker stopped")
	}
	select {
	case code := <-exited:
		if code != 0 {
			t.Fatalf("handoffDrainParent exit code = %d, want 0", code)
		}
	case <-time.After(time.Second):
		t.Fatal("exitFunc was not called")
	}

	billable, moved := loadLifetimeMetrics(lp).TrafficTotals()
	if billable != 711 || moved != 1422 {
		t.Fatalf("lifetime store after the drain: billable=%d moved=%d, want 711/1422 including the worker's last bytes", billable, moved)
	}
}
