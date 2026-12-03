package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func setupLifetimeCollectorTest(t *testing.T) (dir, countersPath, lifetimePath string) {
	t.Helper()
	connect.ResetProxyHealthForTesting()
	connect.ResetMetricsPersistForTesting()
	t.Cleanup(func() {
		connect.ResetProxyHealthForTesting()
		connect.ResetMetricsPersistForTesting()
	})
	dir = t.TempDir()
	countersPath = filepath.Join(dir, "metrics_counters.json")
	lifetimePath = filepath.Join(dir, "lifetime.json")
	return dir, countersPath, lifetimePath
}

func startCollectorForTest(t *testing.T, lm *lifetimeMetrics, nowFn func() time.Time) (tick func(), stop func()) {
	t.Helper()
	old := lifetimeStore
	lifetimeStore = lm
	t.Cleanup(func() { lifetimeStore = old })

	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runLifetimeCollectorWithClock(ctx, ticks, nowFn)
	}()

	var stopOnce sync.Once
	stop = func() {
		stopOnce.Do(func() {
			cancel()
			<-done
		})
	}
	t.Cleanup(stop)

	tick = func() {
		ticks <- time.Now()
		// Sending a second value on an unbuffered channel is not needed; wait
		// until the collector acquires and releases trafficMu for the next wait
		// by doing a synchronization send when we want to observe after a tick.
	}
	return tick, stop
}

func TestLifetimeCollectorRestartDoesNotRecount(t *testing.T) {
	_, counters, lp := setupLifetimeCollectorTest(t)
	key := "10.9.9.9:1080"
	blob := fmt.Sprintf(`{"version":1,"saved_at":%q,"proxies":{%q:{"total_rx":2000,"total_tx":1000,"billable_rx":600,"billable_tx":400,"last_seen_unix":%d}}}`,
		time.Now().UTC().Format(time.RFC3339), key, time.Now().Unix())
	if err := os.WriteFile(counters, []byte(blob), 0o600); err != nil {
		t.Fatal(err)
	}
	seed := loadLifetimeMetrics(lp)
	seed.Add(0, 0, 0, 0, 0, 0, 1000)
	seed.AddMoved(3000)
	seed.Flush()

	if err := connect.RestoreMetricsCounters(counters); err != nil {
		t.Fatal(err)
	}
	connect.RegisterProxy(77001, key, key)
	bw := connect.RegisterProxyBandwidth(77001)
	defer connect.UnregisterProxy(77001)
	// The assertions below pass even when RestoreMetricsCounters rejected the
	// fixture: with no inherited bytes there is nothing to recount, and the
	// later increments still count. Pin the restored record first.
	if got := bw.BillableRx.Load() + bw.BillableTx.Load(); got != 1000 {
		t.Fatalf("restored billable bytes = %d, want 1000", got)
	}
	if got := bw.TotalRx.Load() + bw.TotalTx.Load(); got != 3000 {
		t.Fatalf("restored moved bytes = %d, want 3000", got)
	}

	_, stop := startCollectorForTest(t, loadLifetimeMetrics(lp), nil)
	stop()

	b, m := loadLifetimeMetrics(lp).TrafficTotals()
	if b != 1000 || m != 3000 {
		t.Fatalf("after restart with no new traffic: billed=%d moved=%d, want 1000/3000", b, m)
	}

	// Genuine new traffic after restart must still be counted.
	bw.BillableRx.Add(250)
	bw.TotalRx.Add(400)
	_, stop2 := startCollectorForTest(t, loadLifetimeMetrics(lp), nil)
	stop2()

	b, m = loadLifetimeMetrics(lp).TrafficTotals()
	if b != 1250 || m != 3400 {
		t.Fatalf("after restart + new traffic: billed=%d moved=%d, want 1250/3400", b, m)
	}
}

func TestLifetimeCollectorSlotRotationDoesNotRecount(t *testing.T) {
	_, counters, lp := setupLifetimeCollectorTest(t)
	if err := connect.RestoreMetricsCounters(counters); err != nil {
		t.Fatal(err)
	}
	key := "10.9.9.9:1080"
	connect.RegisterProxy(77001, key, key)
	bw := connect.RegisterProxyBandwidth(77001)
	defer connect.UnregisterProxy(77001)
	bw.BillableRx.Add(1000)
	bw.TotalRx.Add(1000)

	tick, stop := startCollectorForTest(t, loadLifetimeMetrics(lp), nil)
	// First sample counts the 1000 bytes; second tick ensures the first finished.
	tick()
	tick()

	// Slot rotates to a new address on the same index (same ProxyBandwidth record).
	connect.RegisterProxy(77001, "10.8.8.8:1080", "10.8.8.8:1080")
	// Add 200 new bytes after rotation to verify counting continues.
	bw.BillableTx.Add(200)
	bw.TotalTx.Add(300)
	stop()

	b, m := loadLifetimeMetrics(lp).TrafficTotals()
	if b != 1200 || m != 1300 {
		t.Fatalf("after slot rotation: billed=%d moved=%d, want 1200/1300", b, m)
	}
}

func TestLifetimeCollectorHotswapCatchUpDoesNotRecount(t *testing.T) {
	_, counters, lp := setupLifetimeCollectorTest(t)
	if err := connect.RestoreMetricsCounters(counters); err != nil {
		t.Fatal(err)
	}
	key := "10.9.9.9:1080"
	connect.RegisterProxy(77001, key, key)
	bw := connect.RegisterProxyBandwidth(77001)
	defer connect.UnregisterProxy(77001)

	tick, stop := startCollectorForTest(t, loadLifetimeMetrics(lp), nil)
	tick()
	tick()

	// Parent drains 1000 bytes into lifetime.json and metrics_counters.json.
	parent := loadLifetimeMetrics(lp)
	parent.Add(0, 0, 0, 0, 0, 0, 1000)
	parent.AddMoved(1000)
	parent.Flush()
	blob := fmt.Sprintf(`{"version":1,"proxies":{%q:{"total_rx":1000,"billable_rx":1000,"last_seen_unix":%d}}}`, key, time.Now().Unix())
	if err := os.WriteFile(counters, []byte(blob), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := connect.CatchUpMetricsCounters(); err != nil {
		t.Fatal(err)
	}

	// Successor also moves 150 genuine local bytes after catch-up.
	bw.BillableTx.Add(150)
	bw.TotalTx.Add(250)
	stop()

	b, m := loadLifetimeMetrics(lp).TrafficTotals()
	if b != 1150 || m != 1250 {
		t.Fatalf("after hotswap catch-up: billed=%d moved=%d, want 1150/1250", b, m)
	}
}

func TestLifetimeCollectorReturningProxyAfterTombstoneTTLDoesNotRecount(t *testing.T) {
	_, counters, lp := setupLifetimeCollectorTest(t)
	if err := connect.RestoreMetricsCounters(counters); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	fakeNow := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return fakeNow
	}
	advance := func(d time.Duration) {
		mu.Lock()
		fakeNow = fakeNow.Add(d)
		mu.Unlock()
	}

	key := "10.9.9.9:1080"
	connect.RegisterProxy(77001, key, key)
	bw := connect.RegisterProxyBandwidth(77001)
	bw.BillableRx.Add(1000)
	bw.TotalRx.Add(3000)

	tick, stop := startCollectorForTest(t, loadLifetimeMetrics(lp), nowFn)
	tick()
	tick()

	// Proxy departs (folds 1000/3000 into metricsProxyBase).
	connect.UnregisterProxy(77001)
	tick()
	tick()

	// Advance well past the old 24h tombstone TTL so any tombstone expires.
	advance(25 * time.Hour)
	tick()
	tick()

	// Proxy returns; seedProxyBandwidthLocked seeds it back with 1000/3000.
	connect.RegisterProxy(77001, key, key)
	bw2 := connect.RegisterProxyBandwidth(77001)
	defer connect.UnregisterProxy(77001)
	if bw2.BillableRx.Load() != 1000 || bw2.TotalRx.Load() != 3000 {
		t.Fatalf("returning proxy not seeded from folded base: billable=%d total=%d", bw2.BillableRx.Load(), bw2.TotalRx.Load())
	}

	// Add 50 genuine new bytes after returning.
	bw2.BillableTx.Add(50)
	bw2.TotalTx.Add(100)
	stop()

	b, m := loadLifetimeMetrics(lp).TrafficTotals()
	if b != 1050 || m != 3100 {
		t.Fatalf("after proxy returned past tombstone TTL: billed=%d moved=%d, want 1050/3100", b, m)
	}
}

func TestLifetimeCollectorUnregisterRetiresUntakenBytes(t *testing.T) {
	_, counters, lp := setupLifetimeCollectorTest(t)
	if err := connect.RestoreMetricsCounters(counters); err != nil {
		t.Fatal(err)
	}
	key := "10.9.9.9:1080"
	connect.RegisterProxy(77001, key, key)
	bw := connect.RegisterProxyBandwidth(77001)
	bw.BillableRx.Add(400)
	bw.TotalRx.Add(900)
	// Unregister before the collector ever ticks: its untaken local bytes
	// must be retired and still reach the lifetime store.
	connect.UnregisterProxy(77001)

	_, stop := startCollectorForTest(t, loadLifetimeMetrics(lp), nil)
	stop()

	b, m := loadLifetimeMetrics(lp).TrafficTotals()
	if b != 400 || m != 900 {
		t.Fatalf("after unregister before tick: billed=%d moved=%d, want 400/900", b, m)
	}
}

func TestLifetimeCollectorResetDiscardsUntakenDeltas(t *testing.T) {
	_, counters, lp := setupLifetimeCollectorTest(t)
	if err := connect.RestoreMetricsCounters(counters); err != nil {
		t.Fatal(err)
	}
	key := "10.9.9.9:1080"
	connect.RegisterProxy(77001, key, key)
	bw := connect.RegisterProxyBandwidth(77001)
	defer connect.UnregisterProxy(77001)
	bw.BillableRx.Add(1000)
	bw.TotalRx.Add(2000)

	lm := loadLifetimeMetrics(lp)
	tick, stop := startCollectorForTest(t, lm, nil)
	tick()
	tick()

	// Add untaken pre-reset bytes, then reset before the next tick.
	bw.BillableRx.Add(500)
	bw.TotalRx.Add(700)
	if err := lm.ResetTraffic(); err != nil {
		t.Fatal(err)
	}

	// Only post-reset bytes should appear after reset.
	bw.BillableTx.Add(75)
	bw.TotalTx.Add(125)
	stop()

	b, m := loadLifetimeMetrics(lp).TrafficTotals()
	if b != 75 || m != 125 {
		t.Fatalf("after reset + post-reset traffic: billed=%d moved=%d, want 75/125", b, m)
	}
}

func TestLifetimeCollectorLogsAtMostOncePerMinute(t *testing.T) {
	_, counters, lp := setupLifetimeCollectorTest(t)
	if err := connect.RestoreMetricsCounters(counters); err != nil {
		t.Fatal(err)
	}
	key := "10.9.9.9:1080"
	connect.RegisterProxy(77001, key, key)
	bw := connect.RegisterProxyBandwidth(77001)
	defer connect.UnregisterProxy(77001)
	bw.Clients.Add(1)

	lm := loadLifetimeMetrics(lp)
	old := lifetimeStore
	lifetimeStore = lm
	t.Cleanup(func() { lifetimeStore = old })

	base := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	now := base
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	var sampleErr error
	out := captureOutput(t, func() {
		go runLifetimeCollectorWithDone(ctx, ticks, nowFn, done)
		// Two minutes of ten-second samples, with fresh bytes before each one
		// so every tick changes the lifetime totals. Each tick is waited for
		// before the next timestamp is set, so the collector cannot read a
		// later time for an earlier sample.
		for i := 0; i <= 12; i++ {
			mu.Lock()
			now = base.Add(time.Duration(i) * 10 * time.Second)
			mu.Unlock()
			bw.BillableRx.Add(100)
			bw.TotalRx.Add(100)
			want := uint64(i+1) * 100
			ticks <- base
			deadline := time.Now().Add(2 * time.Second)
			for {
				if b, _ := lm.TrafficTotals(); b == want {
					break
				}
				if time.Now().After(deadline) {
					sampleErr = fmt.Errorf("tick %d was not sampled", i)
					break
				}
				time.Sleep(time.Millisecond)
			}
			if sampleErr != nil {
				break
			}
		}
		cancel()
		<-done
	})
	if sampleErr != nil {
		t.Fatal(sampleErr)
	}

	// Both lines were one-minute lines before the sampling got faster. Over
	// two minutes: [relay] at 10s and 70s, [lifetime] at 0s, 60s and 120s.
	if got := strings.Count(out, "[relay]"); got != 2 {
		t.Fatalf("[relay] lines = %d, want 2 over two minutes:\n%s", got, out)
	}
	if got := strings.Count(out, "[lifetime]"); got != 3 {
		t.Fatalf("[lifetime] lines = %d, want 3 over two minutes:\n%s", got, out)
	}
}

func TestFlushLifetimeAndClientsOnExitPersistsBothStores(t *testing.T) {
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
	clientIdentityService.Lock()
	oldTracker := clientIdentityService.tracker
	oldClientDone := clientIdentityService.done
	clientIdentityService.Unlock()
	t.Cleanup(func() {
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

	ctx, cancel := context.WithCancel(context.Background())
	startClientIdentityServiceWithTracker(ctx, tracker, make(chan time.Time))
	startLifetimeCollector(ctx)

	connect.RegisterProxy(77001, "10.9.9.9:1080", "10.9.9.9:1080")
	bw := connect.RegisterProxyBandwidth(77001)
	bw.BillableRx.Add(333)
	bw.TotalRx.Add(777)
	tracker.Observe(connect.Id{42}, now.Add(2*time.Second))

	// Cancel, then simulate late proxy traffic retiring during wg.Wait().
	cancel()
	bw.BillableTx.Add(111)
	bw.TotalTx.Add(222)
	connect.UnregisterProxy(77001)

	flushLifetimeAndClientsOnExit(5 * time.Second)

	b, m := loadLifetimeMetrics(lp).TrafficTotals()
	if b != 444 || m != 999 {
		t.Fatalf("lifetime store after exit flush: billed=%d moved=%d, want 444/999", b, m)
	}
	reloadedClients, err := loadClientIdentityTracker(clientPath, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloadedClients.Snapshot(now.Add(5 * time.Second)).Lifetime; got != 1 {
		t.Fatalf("client identities after exit flush: lifetime=%d, want 1", got)
	}
}

func TestFlushLifetimeAndClientsOnExitIsBoundedWhenCollectorStuck(t *testing.T) {
	dir, _, lp := setupLifetimeCollectorTest(t)
	oldStore := lifetimeStore
	lifetimeStore = loadLifetimeMetrics(lp)
	lifetimeStore.Add(1, 0, 0, 0, 0, 0, 50)
	clientPath := filepath.Join(dir, "client_identities.json")
	tracker, err := loadClientIdentityTracker(clientPath, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tracker.Observe(connect.Id{5}, time.Now().Add(2*time.Second))

	lifetimeCollectorMu.Lock()
	oldCollDone := lifetimeCollectorDone
	lifetimeCollectorDone = make(chan struct{}) // never closed: simulates hung collector
	lifetimeCollectorMu.Unlock()
	clientIdentityService.Lock()
	oldTracker := clientIdentityService.tracker
	oldClientDone := clientIdentityService.done
	clientIdentityService.tracker = tracker
	clientIdentityService.done = make(chan struct{}) // never closed: simulates hung service
	clientIdentityService.Unlock()
	t.Cleanup(func() {
		lifetimeStore = oldStore
		lifetimeCollectorMu.Lock()
		lifetimeCollectorDone = oldCollDone
		lifetimeCollectorMu.Unlock()
		clientIdentityService.Lock()
		clientIdentityService.tracker = oldTracker
		clientIdentityService.done = oldClientDone
		clientIdentityService.Unlock()
	})

	start := time.Now()
	flushLifetimeAndClientsOnExit(50 * time.Millisecond)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("flushLifetimeAndClientsOnExit took %v, expected bounded wait", elapsed)
	}
	b, _ := loadLifetimeMetrics(lp).TrafficTotals()
	if b != 50 {
		t.Fatalf("lifetime store not flushed after bounded wait: billed=%d, want 50", b)
	}
	reloaded, err := loadClientIdentityTracker(clientPath, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot(time.Now().Add(5 * time.Second)).Lifetime; got != 1 {
		t.Fatalf("client store not flushed after bounded wait: lifetime=%d, want 1", got)
	}
}

func TestHotswapDrainFlushesLifetimeAndClients(t *testing.T) {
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
	var cancel, endDrain context.CancelFunc
	var clientDone, collectorDone, drainDone <-chan struct{}
	t.Cleanup(func() {
		// The drain calls exitFunc and flushes the stores this test swapped in,
		// so it must finish before any of that is restored; endDrain lets it
		// proceed instead of waiting out its window. The two samplers read the
		// same state, so they are joined here too.
		stopLifetimeTestWorkers(endDrain)
		stopLifetimeTestWorkers(cancel, collectorDone, clientDone, drainDone)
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
		lifetimeCollectorCancel = nil
		lifetimeCollectorMu.Unlock()
	})

	ctx, cancel := context.WithCancel(context.Background())
	clientDone = startClientIdentityServiceWithTracker(ctx, tracker, make(chan time.Time))
	startLifetimeCollector(ctx)
	lifetimeCollectorMu.Lock()
	collectorDone = lifetimeCollectorDone
	lifetimeCollectorMu.Unlock()

	connect.RegisterProxy(77001, "10.9.9.9:1080", "10.9.9.9:1080")
	bw := connect.RegisterProxyBandwidth(77001)
	defer connect.UnregisterProxy(77001)
	bw.BillableRx.Add(600)
	bw.TotalRx.Add(1200)
	tracker.Observe(connect.Id{77}, now.Add(2*time.Second))

	drainCtx, endDrain := context.WithCancel(context.Background())
	handoffDrainParent(drainCtx, cancel, &HotswapParentSession{}, os.Getpid())
	endDrain()
	hotswapDrainMu.Lock()
	drainDone = hotswapDrainDone
	hotswapDrainMu.Unlock()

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
	if b != 600 || m != 1200 {
		t.Fatalf("lifetime store after hotswap drain: billed=%d moved=%d, want 600/1200", b, m)
	}
	reloaded, err := loadClientIdentityTracker(clientPath, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot(now.Add(5 * time.Second)).Lifetime; got != 1 {
		t.Fatalf("client store after hotswap drain: lifetime=%d, want 1", got)
	}
}

func TestLifetimeCollectorPeerResetKeepsUntakenDeltas(t *testing.T) {
	_, counters, lp := setupLifetimeCollectorTest(t)
	if err := connect.RestoreMetricsCounters(counters); err != nil {
		t.Fatal(err)
	}
	key := "10.9.9.9:1080"
	connect.RegisterProxy(77001, key, key)
	bw := connect.RegisterProxyBandwidth(77001)
	defer connect.UnregisterProxy(77001)
	peer, stale := loadLifetimeMetrics(lp), loadLifetimeMetrics(lp)
	_, stop := startCollectorForTest(t, stale, nil)
	bw.BillableRx.Add(500)
	bw.TotalRx.Add(700)
	if err := peer.ResetTraffic(); err != nil {
		t.Fatal(err)
	}
	stop()
	bill, moved := loadLifetimeMetrics(lp).TrafficTotals()
	if bill != 500 || moved != 700 {
		t.Fatalf("traffic = %d/%d, want 500/700", bill, moved)
	}
}
