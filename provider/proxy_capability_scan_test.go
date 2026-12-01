package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// noScanEntry is a lookup for a scan over identities that have no stored entry.
func noScanEntry(string) (scanEntryState, bool) { return scanEntryState{}, false }

func TestScanForceBypassesFreshResultAndUsesScanSlots(t *testing.T) {
	now := time.Now()
	calls := 0
	var onProbe func()
	store := newProxyUDPCheckStore(func(ctx context.Context, settings *connect.ProxySettings) proxyUDPResult {
		calls++
		if onProbe != nil {
			onProbe()
		}
		return proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.1", UDPExit: "198.51.100.1"}
	})
	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.1:1080"}

	store.Check(context.Background(), settings, now)
	if calls != 1 {
		t.Fatalf("first check calls=%d, want 1", calls)
	}
	store.Check(context.Background(), settings, now)
	if calls != 1 {
		t.Fatalf("non-forced fresh check calls=%d, want 1", calls)
	}

	scanSlots := make(chan struct{}, 1)
	scanSlots <- struct{}{}
	ctx, cancel := context.WithTimeout(withForceCheck(withScanSlots(context.Background(), scanSlots)), 20*time.Millisecond)
	defer cancel()
	result := store.Check(ctx, settings, now)
	if calls != 1 {
		t.Fatalf("forced check with occupied scan slots called the probe: calls=%d, want 1", calls)
	}
	if result.Status != proxyUDPUnknown {
		t.Fatalf("blocked forced check status=%v, want unknown", result.Status)
	}
	if cap(store.slots) != 1 && len(store.slots) != 0 {
		t.Fatalf("forced check used the global slot pool: len=%d", len(store.slots))
	}

	// Inverse case: fill the global slot pool completely while leaving a scan
	// slot free. A forced scan check must still run using the scan slot without
	// consuming any global slot.
	for len(store.slots) < cap(store.slots) {
		store.slots <- struct{}{}
	}
	defer func() {
		for len(store.slots) > 0 {
			<-store.slots
		}
	}()
	freeScanSlots := make(chan struct{}, 1)
	var globalLenDuringProbe, scanLenDuringProbe int
	onProbe = func() {
		globalLenDuringProbe = len(store.slots)
		scanLenDuringProbe = len(freeScanSlots)
	}
	ctx2, cancel2 := context.WithTimeout(withForceCheck(withScanSlots(context.Background(), freeScanSlots)), time.Second)
	defer cancel2()
	result2 := store.Check(ctx2, settings, now)
	if calls != 2 {
		t.Fatalf("forced check with full global pool and free scan slot: calls=%d, want 2", calls)
	}
	if result2.Status != proxyUDPOK {
		t.Fatalf("forced check status=%v, want ok", result2.Status)
	}
	if globalLenDuringProbe != cap(store.slots) || len(store.slots) != cap(store.slots) {
		t.Fatalf("global pool changed: during=%d after=%d cap=%d", globalLenDuringProbe, len(store.slots), cap(store.slots))
	}
	if scanLenDuringProbe != 1 || len(freeScanSlots) != 0 {
		t.Fatalf("scan slot pool not used cleanly: during=%d after=%d", scanLenDuringProbe, len(freeScanSlots))
	}
}

func TestScanGenerationResume(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy_udp_state.json")
	t0 := time.Now().Round(0)
	store := newProxyUDPCheckStore(nil)
	store.enablePersistence(path, t0)

	start, complete := store.scanGeneration(t0)
	if !start.Equal(t0) || complete {
		t.Fatalf("first generation start=%v complete=%v, want %v false", start, complete, t0)
	}
	again, complete := store.scanGeneration(t0.Add(time.Minute))
	if !again.Equal(t0) || complete {
		t.Fatalf("partial generation was restamped: start=%v complete=%v", again, complete)
	}
	if !store.flushPersistWithin(3 * time.Second) {
		t.Fatal("generation marker was not written")
	}

	reopened := newProxyUDPCheckStore(nil)
	reopened.enablePersistence(path, t0.Add(time.Minute))
	start, complete = reopened.scanGeneration(t0.Add(2 * time.Minute))
	if !start.Equal(t0) || complete {
		t.Fatalf("restart lost the partial generation: start=%v complete=%v", start, complete)
	}

	reopened.markScanComplete()
	if !reopened.flushPersistWithin(3 * time.Second) {
		t.Fatal("completion was not written")
	}
	fresh := newProxyUDPCheckStore(nil)
	fresh.enablePersistence(path, t0.Add(2*time.Minute))
	start, complete = fresh.scanGeneration(t0.Add(3 * time.Minute))
	if !start.Equal(t0.Add(3*time.Minute)) || complete {
		t.Fatalf("completed generation was reused: start=%v complete=%v", start, complete)
	}
}

func TestDirectPersistsWithoutCandidates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy_udp_state.json")
	now := time.Now().Round(0)
	store := newProxyUDPCheckStore(nil)
	store.enablePersistence(path, now)
	store.recordDirect(
		proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.9", UDPExit: "198.51.100.9"},
		proxyIPv6Result{Status: proxyIPv6Yes, Source: "measured", At: now, Interval: time.Hour},
		now,
	)
	if !store.flushPersistWithin(3 * time.Second) {
		t.Fatal("direct result was not written")
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var state udpPersistFile
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if state.Direct == nil || state.Direct.Status != proxyUDPOK {
		t.Fatalf("direct result missing from state: %+v", state.Direct)
	}
	for _, entry := range state.Entries {
		if entry.Key == udpPersistKey("direct") {
			t.Fatal("direct result was stored as an ordinary proxy entry")
		}
	}

	reopened := newProxyUDPCheckStore(nil)
	reopened.enablePersistence(path, now)
	_, _, ok := reopened.directResult()
	if !ok {
		t.Fatal("direct result was not restored")
	}
}

func TestScanCandidatesForceDueAndSkipFresh(t *testing.T) {
	now := time.Now().Round(0)
	start := now.Add(-time.Hour)
	settings := []*connect.ProxySettings{
		{Network: "tcp", Address: "198.51.100.1:1080"},
		{Network: "tcp", Address: "198.51.100.2:1080"},
		{Network: "tcp", Address: "198.51.100.3:1080"},
	}
	lookup := func(key string) (scanEntryState, bool) {
		switch key {
		case settings[0].Key():
			return scanEntryState{udpAt: start.Add(time.Minute), ipv6At: start.Add(time.Minute)}, true
		case settings[1].Key():
			return scanEntryState{udpAt: start.Add(-time.Minute), ipv6At: start.Add(-time.Minute)}, true
		case settings[2].Key():
			// Flow reply moved at inside the generation, and the UDP stage finished
			// there, but the IPv6 stage did not.
			return scanEntryState{udpAt: start.Add(time.Minute)}, true
		default:
			return scanEntryState{}, false
		}
	}
	got := scanCandidates(now, start, proxyScanStages{UDP: true, IPv6: true}, settings, lookup)
	if len(got) != 2 || got[0].key != settings[1].Key() || got[1].key != settings[2].Key() {
		t.Fatalf("candidates=%v, want %s and %s", got, settings[1].Key(), settings[2].Key())
	}
	if !got[0].stages.UDP || !got[0].stages.IPv6 {
		t.Fatalf("unfinished identity stages=%+v, want both", got[0].stages)
	}
	if got[1].stages.UDP || !got[1].stages.IPv6 {
		t.Fatalf("resumed identity stages=%+v, want ipv6 only", got[1].stages)
	}
}

func TestScanCheckGetsDispatchTime(t *testing.T) {
	settings := []*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.9:1080"}}
	candidates := scanCandidates(time.Now(), time.Time{}, proxyScanStages{UDP: true, IPv6: true}, settings, noScanEntry)
	// A scan start hours in the past stands for a candidate that waited a long
	// time for a worker.
	scanStart := time.Now().Add(-2 * time.Hour)
	before := time.Now()
	var got time.Time
	cfg := proxyScanConfig{
		Workers:     1,
		InitialWall: time.Minute,
		Check: func(_ context.Context, _ *connect.ProxySettings, now time.Time) proxyUDPResult {
			got = now
			return proxyUDPResult{Status: proxyUDPOK}
		},
	}
	status := runProxyScanWith(context.Background(), candidates, scanStart, cfg)
	if status.Checked != 1 {
		t.Fatalf("status=%+v, want one checked candidate", status)
	}
	if !got.After(scanStart) || got.Before(before) {
		t.Fatalf("check ran with %v, want the dispatch time (scan started at %v)", got, scanStart)
	}
}

// A completing check publishes completedAt under the store lock while a scan may
// be selecting candidates. Selection reads the timestamp through the store, not
// through the live entry pointer, so the write and the read never share a field
// without a lock.
func TestScanCandidatesReadCompletionUnderTheStoreLock(t *testing.T) {
	store := newProxyUDPCheckStore(nil)
	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.9:1080"}
	entry := &proxyUDPCheckEntry{}
	store.entries[settings.Key()] = entry
	online := []*connect.ProxySettings{settings}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			// Mutate the stage stamps that scanEntryFor actually reads under the
			// store lock, alongside completedAt.
			now := time.Now()
			store.mu.Lock()
			entry.completedAt = now
			entry.scanUDPAt = now
			entry.scanIPv6At = now
			store.mu.Unlock()
		}
	}()
	for i := 0; i < 2000; i++ {
		scanCandidates(time.Now(), time.Time{}, proxyScanStages{UDP: true, IPv6: true}, online, store.scanEntryFor)
	}
	close(stop)
	wg.Wait()
}

// Each switch gates its own half of the scan: with the UDP probe off a scan
// measures IPv6 alone, and with the IPv6 probe off it measures UDP alone.
func TestScanStagesFollowTheirOwnSwitch(t *testing.T) {
	prevState := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() { globalControlState = prevState })

	now := time.Now().Round(0)
	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.80:1080"}

	t.Run("udp off, ipv6 on", func(t *testing.T) {
		if err := globalControlState.set("udp_probe", "off"); err != nil {
			t.Fatal(err)
		}
		if err := globalControlState.set("proxy_ipv6_probe", "on"); err != nil {
			t.Fatal(err)
		}
		var udpCalls, ipv6Calls atomic.Int32
		store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
			udpCalls.Add(1)
			return proxyUDPResult{Status: proxyUDPOK}
		})
		store.ipv6Probe = func(_ context.Context, _ *connect.ProxySettings, _ proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
			ipv6Calls.Add(1)
			return proxyIPv6Result{Status: proxyIPv6Yes, Source: "measured", UDP: "unknown", At: at, Interval: time.Hour}, true
		}
		ctx := withIPv6Sweep(withForceCheck(withScanStages(context.Background(), proxyScanStages{UDP: false, IPv6: true})))
		store.Check(ctx, settings, now)
		if udpCalls.Load() != 0 {
			t.Fatalf("the udp stage ran with its switch off: %d calls", udpCalls.Load())
		}
		if ipv6Calls.Load() != 1 {
			t.Fatalf("ipv6 stage calls=%d, want 1", ipv6Calls.Load())
		}
		store.mu.Lock()
		entry := store.entries[settings.Key()]
		ipv6At := entry.scanIPv6At
		store.mu.Unlock()
		if ipv6At.IsZero() {
			t.Fatal("the ipv6 stage did not record its completion")
		}
	})

	t.Run("udp on, ipv6 off", func(t *testing.T) {
		if err := globalControlState.set("udp_probe", "on"); err != nil {
			t.Fatal(err)
		}
		if err := globalControlState.set("proxy_ipv6_probe", "off"); err != nil {
			t.Fatal(err)
		}
		var udpCalls, ipv6Calls atomic.Int32
		store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
			udpCalls.Add(1)
			return proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.80", UDPExit: "198.51.100.80"}
		})
		store.ipv6Probe = func(context.Context, *connect.ProxySettings, proxyIPv6Result, time.Time, proxyIPv6Dials) (proxyIPv6Result, bool) {
			ipv6Calls.Add(1)
			return proxyIPv6Result{}, false
		}
		ctx := withIPv6Sweep(withForceCheck(withScanStages(context.Background(), proxyScanStages{UDP: true, IPv6: false})))
		store.Check(ctx, settings, now)
		if udpCalls.Load() != 1 {
			t.Fatalf("udp stage calls=%d, want 1", udpCalls.Load())
		}
		if ipv6Calls.Load() != 0 {
			t.Fatalf("the ipv6 stage ran with its switch off: %d calls", ipv6Calls.Load())
		}
	})
}

// startProxyScan takes the stages from the switches, so a scan with the UDP
// probe off asks its checks for the IPv6 stage only.
func TestStartProxyScanTakesStagesFromTheSwitches(t *testing.T) {
	withTempHome(t)
	prevState, prevRunner, prevSettings, prevCheck, prevDirect := globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn
	t.Cleanup(func() {
		globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn = prevState, prevRunner, prevSettings, prevCheck, prevDirect
	})
	state := newControlState()
	globalControlState = state
	if err := state.set("udp_probe", "off"); err != nil {
		t.Fatal(err)
	}
	if err := state.set("proxy_ipv6_probe", "on"); err != nil {
		t.Fatal(err)
	}
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	t.Cleanup(runner.stopAndWait)
	settings := []*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.81:1080"}}
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { return settings, nil }
	var got proxyScanStages
	var seen bool
	scanCheckFn = func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
		got, seen = scanStagesFromContext(ctx)
		return proxyUDPResult{Status: proxyUDPUnknown}
	}
	probeDirectFn = func(context.Context) (proxyUDPResult, proxyIPv6Result) {
		return proxyUDPResult{Status: proxyUDPUnknown}, proxyIPv6Result{}
	}

	started, reason := startProxyScan(context.Background())
	if !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q)", started, reason)
	}
	runner.wait()
	if !seen || got.UDP || !got.IPv6 {
		t.Fatalf("scan stages=%+v seen=%v, want ipv6 only", got, seen)
	}
}

// The IPv6 stage runs after the UDP result is published. A scan deadline that
// cuts it short leaves that stage unfinished, so the next invocation measures
// the IPv6 stage instead of skipping the identity as already measured.
func TestScanResumesTheStageTheDeadlineCut(t *testing.T) {
	prevState := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() { globalControlState = prevState })

	now := time.Now().Round(0)
	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.77:1080"}
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.77", UDPExit: "198.51.100.77"}
	})
	ctx, cancel := context.WithCancel(withIPv6Sweep(withForceCheck(withScanStages(context.Background(), proxyScanStages{UDP: true, IPv6: true}))))
	defer cancel()
	store.ipv6Probe = func(context.Context, *connect.ProxySettings, proxyIPv6Result, time.Time, proxyIPv6Dials) (proxyIPv6Result, bool) {
		// the scan deadline expires while the stage measures
		cancel()
		return proxyIPv6Result{}, false
	}
	store.Check(ctx, settings, now)

	store.mu.Lock()
	entry := store.entries[settings.Key()]
	udpAt, ipv6At := entry.scanUDPAt, entry.scanIPv6At
	store.mu.Unlock()
	if udpAt.IsZero() {
		t.Fatal("the finished udp stage was not recorded")
	}
	if !ipv6At.IsZero() {
		t.Fatal("an interrupted ipv6 stage was recorded as finished")
	}

	got := scanCandidates(now, now, proxyScanStages{UDP: true, IPv6: true}, []*connect.ProxySettings{settings}, store.scanEntryFor)
	if len(got) != 1 || got[0].stages.UDP || !got[0].stages.IPv6 {
		t.Fatalf("resumed candidates=%+v, want the ipv6 stage only", got)
	}
}

// A scan interrupted by a restart resumes the stage it did not finish, so the
// finished stage is not measured again.
func TestScanStageStampsSurviveARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy_udp_state.json")
	now := time.Now().Round(0)
	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.78:1080"}
	store := newProxyUDPCheckStore(nil)
	store.enablePersistence(path, now)
	store.mu.Lock()
	entry := &proxyUDPCheckEntry{result: proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.78", UDPExit: "198.51.100.78"}, at: now, completedAt: now, scanUDPAt: now}
	store.entries[settings.Key()] = entry
	err := store.persistLocked(settings.Key(), entry, now)
	store.mu.Unlock()
	if err != nil {
		t.Fatalf("persist: %v", err)
	}
	if !store.flushPersistWithin(3 * time.Second) {
		t.Fatal("stage stamp was not written")
	}

	reopened := newProxyUDPCheckStore(nil)
	reopened.enablePersistence(path, now)
	state, ok := reopened.scanEntryFor(settings.Key())
	if !ok || !state.udpAt.Equal(now) || !state.ipv6At.IsZero() {
		t.Fatalf("restored stamps=%+v ok=%v, want the udp stage only", state, ok)
	}
	got := scanCandidates(now, now, proxyScanStages{UDP: true, IPv6: true}, []*connect.ProxySettings{settings}, reopened.scanEntryFor)
	if len(got) != 1 || got[0].stages.UDP || !got[0].stages.IPv6 {
		t.Fatalf("resumed candidates=%+v, want the ipv6 stage only", got)
	}
	// the completion time the dual stack gate reads stays out of the restored
	// entry, so a restart never counts the record as this process's measurement
	reopened.mu.Lock()
	restored := reopened.cachedEntryLocked(settings.Key())
	reopened.mu.Unlock()
	if !restored.completedAt.IsZero() {
		t.Fatalf("restore invented completedAt=%v", restored.completedAt)
	}
}

func TestScanDeadlineStopsWithPartialResults(t *testing.T) {
	settings := []*connect.ProxySettings{
		{Network: "tcp", Address: "198.51.100.1:1080"},
		{Network: "tcp", Address: "198.51.100.2:1080"},
		{Network: "tcp", Address: "198.51.100.3:1080"},
	}
	candidates := scanCandidates(time.Now(), time.Time{}, proxyScanStages{UDP: true, IPv6: true}, settings, noScanEntry)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var completed atomic.Int32
	var published atomic.Int32
	firstRecorded := make(chan struct{})
	secondEntered := make(chan struct{})
	var secondOnce sync.Once
	var callNum atomic.Int32

	cfg := proxyScanConfig{
		Workers: 1,
		MaxWall: 5 * time.Second,
		OnProgress: func(checked int) {
			published.Store(int32(checked))
			if checked == 1 {
				close(firstRecorded)
			}
		},
		Check: func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
			if callNum.Add(1) == 1 {
				completed.Add(1)
				return proxyUDPResult{Status: proxyUDPOK}
			}
			secondOnce.Do(func() { close(secondEntered) })
			<-ctx.Done()
			return proxyUDPResult{Status: proxyUDPUnknown}
		},
	}

	done := make(chan SnapshotProxyScan, 1)
	go func() {
		done <- runProxyScanWith(ctx, candidates, time.Now(), cfg)
	}()

	select {
	case <-firstRecorded:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first completion")
	}
	select {
	case <-secondEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second check to enter")
	}
	cancel()

	status := <-done
	if status.Running {
		t.Fatal("scan still reports running after cancellation")
	}
	if status.Reason != "cancelled" {
		t.Fatalf("reason=%q, want cancelled", status.Reason)
	}
	if status.Checked != 1 || published.Load() != 1 {
		t.Fatalf("checked=%d published=%d total=%d, want 1", status.Checked, published.Load(), status.Total)
	}
	if int(completed.Load()) != status.Checked {
		t.Fatalf("completed=%d checked=%d", completed.Load(), status.Checked)
	}
}

func TestScanPressurePauseDispatchesNothing(t *testing.T) {
	settings := []*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.1:1080"}}
	candidates := scanCandidates(time.Now(), time.Time{}, proxyScanStages{UDP: true, IPv6: true}, settings, noScanEntry)
	calls := 0
	cfg := proxyScanConfig{
		Workers:    1,
		MaxWall:    time.Second,
		Pressure:   func() float64 { return 1.0 },
		PauseStep:  time.Millisecond,
		PauseLimit: 2 * time.Millisecond,
		Wait: func(ctx context.Context, d time.Duration) error {
			select {
			case <-time.After(d):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		Check: func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
			calls++
			return proxyUDPResult{Status: proxyUDPOK}
		},
	}
	status := runProxyScanWith(context.Background(), candidates, time.Now(), cfg)
	if status.Reason != "deferred" {
		t.Fatalf("reason=%q, want deferred", status.Reason)
	}
	if calls != 0 {
		t.Fatalf("probe called %d times while under pressure", calls)
	}
}

func TestStartProxyScanReportsAlreadyRunning(t *testing.T) {
	withTempHome(t)
	prevRunner, prevSettings, prevCheck, prevDirect := globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn
	t.Cleanup(func() {
		globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn = prevRunner, prevSettings, prevCheck, prevDirect
	})
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	settings := []*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.1:1080"}}
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { return settings, nil }
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		closeRelease()
		runner.stopAndWait()
	})
	scanCheckFn = func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return proxyUDPResult{Status: proxyUDPOK}
	}
	probeDirectFn = func(context.Context) (proxyUDPResult, proxyIPv6Result) {
		return proxyUDPResult{Status: proxyUDPOK}, proxyIPv6Result{Status: proxyIPv6Unknown}
	}

	started, reason := startProxyScan(context.Background())
	if !started || reason != "started" {
		t.Fatalf("first start started=%v reason=%q", started, reason)
	}
	started, reason = startProxyScan(context.Background())
	if started || reason != "running" {
		t.Fatalf("second start started=%v reason=%q, want false running", started, reason)
	}
	state := proxyScanState()
	if !state.Running || state.Total != 1 {
		t.Fatalf("state=%+v, want running with one candidate", state)
	}
	closeRelease()
	runner.wait()
	if proxyScanState().Running {
		t.Fatal("scan did not finish after the check was released")
	}
}

func TestDirectCapabilityUsesNativeSockets(t *testing.T) {
	prevStun, prevExit, prevTargets, prevExitHost, prevV6Dial := udpCheckStunServers, udpCheckTcpExitServers, proxyIPv6Targets, proxyIPv6ExitHost, nativeIPv6DialFn
	t.Cleanup(func() {
		udpCheckStunServers, udpCheckTcpExitServers = prevStun, prevExit
		proxyIPv6Targets, proxyIPv6ExitHost = prevTargets, prevExitHost
		nativeIPv6DialFn = prevV6Dial
	})

	stun, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("listen stun: %v", err)
	}
	t.Cleanup(func() { stun.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := stun.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < 20 {
				continue
			}
			request := append([]byte(nil), buf[:n]...)
			response := []byte{0x01, 0x01, 0x00, 0x0c, 0x21, 0x12, 0xa4, 0x42}
			response = append(response, request[8:20]...)
			response = binary.BigEndian.AppendUint16(response, stunAttrXorMapped)
			response = binary.BigEndian.AppendUint16(response, 8)
			response = append(response, 0, stunFamilyIpv4)
			port := uint16(12345) ^ uint16(0x2112)
			response = binary.BigEndian.AppendUint16(response, port)
			for i, b := range []byte{127, 0, 0, 1} {
				response = append(response, b^[]byte{0x21, 0x12, 0xa4, 0x42}[i])
			}
			stun.WriteToUDP(response, addr)
		}
	}()
	udpCheckStunServers = []string{stun.LocalAddr().String()}

	exitServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "127.0.0.1")
	}))
	t.Cleanup(exitServer.Close)
	exitAddr := strings.TrimPrefix(exitServer.URL, "http://")
	udpCheckTcpExitServers = []udpCheckTcpExitServer{{address: exitAddr, host: "127.0.0.1"}}
	proxyIPv6Targets = []string{"2001:db8::1"}
	proxyIPv6ExitHost = "127.0.0.1"
	var dialedTarget string
	nativeIPv6DialFn = func(ctx context.Context, addr string) (net.Conn, error) {
		dialedTarget = addr
		return nil, errors.New("connection refused")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, ipv6 := probeDirectCapability(ctx)
	if result.Status != proxyUDPOK {
		t.Fatalf("direct UDP status=%v, want ok", result.Status)
	}
	if dialedTarget != "[2001:db8::1]:443" {
		t.Fatalf("dialedTarget=%q, want [2001:db8::1]:443", dialedTarget)
	}
	if ipv6.Status != proxyIPv6Unknown {
		t.Fatalf("direct IPv6 status=%v, want unknown without an IPv6 listener", ipv6.Status)
	}
}

func TestProxyScanCommandDispatch(t *testing.T) {
	proxyScanControlMu.Lock()
	previous := lastProxyScanControlAt
	lastProxyScanControlAt = time.Time{}
	proxyScanControlMu.Unlock()
	t.Cleanup(func() {
		proxyScanControlMu.Lock()
		lastProxyScanControlAt = previous
		proxyScanControlMu.Unlock()
	})
	withTempHome(t)
	prevState := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() { globalControlState = prevState })
	prevRunner, prevSettings, prevCheck, prevDirect := globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn
	t.Cleanup(func() {
		globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn = prevRunner, prevSettings, prevCheck, prevDirect
	})
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	settings := []*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.1:1080"}}
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { return settings, nil }
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		closeRelease()
		runner.stopAndWait()
	})
	scanCheckFn = func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return proxyUDPResult{Status: proxyUDPOK}
	}
	probeDirectFn = func(context.Context) (proxyUDPResult, proxyIPv6Result) {
		return proxyUDPResult{Status: proxyUDPOK}, proxyIPv6Result{Status: proxyIPv6Unknown}
	}

	resp := handleControlRequest(globalControlState, controlRequest{Cmd: "proxy_scan"})
	if !resp.OK || resp.Value != "started" {
		t.Fatalf("first dispatch response=%+v, want started", resp)
	}
	resp = handleControlRequest(globalControlState, controlRequest{Cmd: "proxy_scan"})
	if resp.OK || resp.Error != "running" {
		t.Fatalf("second dispatch response=%+v, want running", resp)
	}
}

func TestSnapshotCarriesScanAndDirect(t *testing.T) {
	prevRunner := globalProxyScanRunner
	t.Cleanup(func() { globalProxyScanRunner = prevRunner })
	now := time.Now().Round(0)
	globalProxyScanRunner = &proxyScanRunner{}
	globalProxyScanRunner.running = true
	globalProxyScanRunner.status = SnapshotProxyScan{Running: true, Started: now, Checked: 2, Total: 5}
	globalProxyUDPCheck.mu.Lock()
	prevDirect := globalProxyUDPCheck.direct
	globalProxyUDPCheck.direct = &udpPersistEntry{Key: "direct", Status: proxyUDPOK, At: now, TCPExit: "198.51.100.2", UDPExit: "198.51.100.2"}
	globalProxyUDPCheck.mu.Unlock()
	t.Cleanup(func() {
		globalProxyUDPCheck.mu.Lock()
		globalProxyUDPCheck.direct = prevDirect
		globalProxyUDPCheck.mu.Unlock()
	})

	proxies, _ := productionSnapshotSources().pool()
	if proxies.Scan == nil || !proxies.Scan.Running || proxies.Scan.Checked != 2 {
		t.Fatalf("snapshot scan=%+v", proxies.Scan)
	}
	if proxies.Direct == nil || proxies.Direct.UDP != "ok" {
		t.Fatalf("snapshot direct=%+v", proxies.Direct)
	}
}

// A scan cancelled before the native probe measures anything preserves the
// direct record from an earlier run.
func TestStartProxyScanKeepsTheDirectRecordWhenItIsCutShort(t *testing.T) {
	withTempHome(t)
	prevRunner, prevSettings, prevDirect, prevStore := globalProxyScanRunner, scanOnlineSettingsFn, probeDirectFn, globalProxyUDPCheck
	t.Cleanup(func() {
		globalProxyScanRunner, scanOnlineSettingsFn, probeDirectFn, globalProxyUDPCheck = prevRunner, prevSettings, prevDirect, prevStore
	})
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	t.Cleanup(runner.stopAndWait)
	store := newProxyUDPCheckStore(nil)
	now := time.Now().Round(0)
	store.recordDirect(
		proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.9", UDPExit: "198.51.100.9"},
		proxyIPv6Result{Status: proxyIPv6Yes, Source: "measured", At: now, Interval: time.Hour},
		now,
	)
	globalProxyUDPCheck = store
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { return nil, nil }
	entered := make(chan struct{})
	probeDirectFn = func(ctx context.Context) (proxyUDPResult, proxyIPv6Result) {
		close(entered)
		<-ctx.Done()
		return proxyUDPResult{Status: proxyUDPUnknown, Err: ctx.Err()}, proxyIPv6Result{}
	}

	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	if started, reason := startProxyScan(parent); !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q)", started, reason)
	}
	<-entered
	cancel()
	runner.wait()
	udp, ipv6, ok := store.directResult()
	if !ok || udp.Status != proxyUDPOK || ipv6.Status != proxyIPv6Yes {
		t.Fatalf("direct result=(%+v, %+v, %v), want the earlier measurement", udp, ipv6, ok)
	}
}

// A proxy read that stalls must end the request instead of letting the scan
// start after the client was told it failed.
func TestStartProxyScanBoundsDiscovery(t *testing.T) {
	withTempHome(t)
	prevRunner, prevSettings, prevDirect, prevLimit := globalProxyScanRunner, scanOnlineSettingsFn, probeDirectFn, proxyScanDiscoveryLimit
	t.Cleanup(func() {
		globalProxyScanRunner, scanOnlineSettingsFn, probeDirectFn, proxyScanDiscoveryLimit = prevRunner, prevSettings, prevDirect, prevLimit
	})
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseDiscovery := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		releaseDiscovery()
		waitScanDiscoveryIdle()
		runner.stopAndWait()
	})
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) {
		<-release
		return nil, nil
	}
	proxyScanDiscoveryLimit = 20 * time.Millisecond
	var probed atomic.Bool
	probeDirectFn = func(context.Context) (proxyUDPResult, proxyIPv6Result) {
		probed.Store(true)
		return proxyUDPResult{Status: proxyUDPOK}, proxyIPv6Result{Status: proxyIPv6Unknown}
	}

	answered := make(chan struct{})
	var started bool
	var reason string
	go func() {
		started, reason = startProxyScan(context.Background())
		close(answered)
	}()
	select {
	case <-answered:
	case <-time.After(2 * time.Second):
		t.Fatal("startProxyScan did not answer within the discovery bound")
	}
	if started {
		t.Fatalf("startProxyScan started a scan after the discovery bound (%q)", reason)
	}
	if reason != "proxy discovery timed out" {
		t.Fatalf("reason=%q, want the discovery timeout", reason)
	}
	if proxyScanState().Running {
		t.Fatal("the runner stayed claimed after the discovery timeout")
	}
	if probed.Load() {
		t.Fatal("the direct probe ran after the discovery was abandoned")
	}
}

func TestStartProxyScanZeroCandidatesRunsDirectProbe(t *testing.T) {
	withTempHome(t)
	prevRunner, prevSettings, prevDirect, prevStore := globalProxyScanRunner, scanOnlineSettingsFn, probeDirectFn, globalProxyUDPCheck
	t.Cleanup(func() {
		globalProxyScanRunner, scanOnlineSettingsFn, probeDirectFn, globalProxyUDPCheck = prevRunner, prevSettings, prevDirect, prevStore
	})
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	globalProxyUDPCheck = newProxyUDPCheckStore(nil)
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) {
		return nil, nil
	}
	var probed atomic.Bool
	probeDirectFn = func(ctx context.Context) (proxyUDPResult, proxyIPv6Result) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("direct probe context has no deadline")
		}
		probed.Store(true)
		return proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.7", UDPExit: "198.51.100.7"},
			proxyIPv6Result{Status: proxyIPv6Yes, Source: "measured", At: time.Now(), Interval: time.Hour}
	}
	t.Cleanup(runner.stopAndWait)

	started, reason := startProxyScan(context.Background())
	if !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q), want (true, started)", started, reason)
	}
	runner.wait()
	if !probed.Load() {
		t.Fatal("probeDirectFn was not called for zero candidates")
	}
	udpRes, ipv6Res, ok := globalProxyUDPCheck.directResult()
	if !ok || udpRes.Status != proxyUDPOK || ipv6Res.Status != proxyIPv6Yes {
		t.Fatalf("directResult=(%+v, %+v, %v), want ok/yes/true", udpRes, ipv6Res, ok)
	}
	globalProxyUDPCheck.mu.Lock()
	complete := globalProxyUDPCheck.scanComplete
	globalProxyUDPCheck.mu.Unlock()
	if !complete {
		t.Fatal("zero-candidate scan was not marked complete")
	}
}

func TestStartProxyScanDiscoveryErrorsStayResumable(t *testing.T) {
	withTempHome(t)
	prevState, prevRunner, prevSettings, prevStore := globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, globalProxyUDPCheck
	t.Cleanup(func() {
		globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, globalProxyUDPCheck = prevState, prevRunner, prevSettings, prevStore
	})
	state := newControlState()
	state.set("udp_probe", "on")
	globalControlState = state

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home: %v", err)
	}
	stateDir := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	assertDiscoveryFailsResumable := func(t *testing.T, wantSubstr string) {
		t.Helper()
		runner := &proxyScanRunner{}
		globalProxyScanRunner = runner
		store := newProxyUDPCheckStore(nil)
		t0 := time.Now().Round(0)
		store.scanGeneration(t0)
		globalProxyUDPCheck = store
		scanOnlineSettingsFn = scanOnlineSettings

		started, reason := startProxyScan(context.Background())
		if started {
			runner.stopAndWait()
			t.Fatalf("startProxyScan succeeded (%q), want failure", reason)
		}
		if reason == "" || reason == "running" || reason == "disabled" {
			t.Fatalf("unexpected reason=%q", reason)
		}
		if !strings.Contains(reason, wantSubstr) {
			t.Fatalf("reason=%q, want substring %q", reason, wantSubstr)
		}
		if proxyScanState().Running {
			t.Fatal("runner remained running after discovery failure")
		}
		store.mu.Lock()
		complete := store.scanComplete
		genStart := store.scanStart
		store.mu.Unlock()
		if complete || !genStart.Equal(t0) {
			t.Fatalf("generation modified on error: start=%v complete=%v, want %v false", genStart, complete, t0)
		}
	}

	t.Run("proxy state read error", func(t *testing.T) {
		statePath := filepath.Join(stateDir, "proxy.state")
		if err := os.WriteFile(statePath, []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Remove(statePath) })
		assertDiscoveryFailsResumable(t, "invalid character")
	})

	t.Run("proxy lock held error", func(t *testing.T) {
		lockPath, err := proxyLockPath()
		if err != nil {
			t.Fatal(err)
		}
		release, err := acquireProxyLockAt(lockPath)
		if err != nil {
			t.Fatalf("acquire lock: %v", err)
		}
		defer release()
		assertDiscoveryFailsResumable(t, "reload already in progress")
	})

	t.Run("proxy url read error", func(t *testing.T) {
		urlPath := filepath.Join(stateDir, "proxy_url.json")
		if err := os.WriteFile(urlPath, []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Remove(urlPath) })
		assertDiscoveryFailsResumable(t, "parse proxy_url.json")
	})
}

func TestStartProxyScanPublishesLiveProgress(t *testing.T) {
	withTempHome(t)
	prevRunner, prevSettings, prevCheck, prevDirect := globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn
	t.Cleanup(func() {
		globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn = prevRunner, prevSettings, prevCheck, prevDirect
	})
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	settings := []*connect.ProxySettings{
		{Network: "tcp", Address: "198.51.100.1:1080"},
		{Network: "tcp", Address: "198.51.100.2:1080"},
	}
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { return settings, nil }

	firstDone := make(chan struct{})
	secondRelease := make(chan struct{})
	var releaseOnce sync.Once
	closeSecond := func() { releaseOnce.Do(func() { close(secondRelease) }) }
	t.Cleanup(func() {
		closeSecond()
		runner.stopAndWait()
	})

	var calls atomic.Int32
	scanCheckFn = func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
		if calls.Add(1) == 1 {
			close(firstDone)
			return proxyUDPResult{Status: proxyUDPOK}
		}
		select {
		case <-secondRelease:
		case <-ctx.Done():
		}
		return proxyUDPResult{Status: proxyUDPOK}
	}
	probeDirectFn = func(context.Context) (proxyUDPResult, proxyIPv6Result) {
		return proxyUDPResult{Status: proxyUDPOK}, proxyIPv6Result{Status: proxyIPv6Unknown}
	}

	started, reason := startProxyScan(context.Background())
	if !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q)", started, reason)
	}
	// Bounded, so a scan that defers the first probe reports the failure here
	// instead of hanging until the package timeout.
	select {
	case <-firstDone:
	case <-time.After(3 * time.Second):
		t.Fatal("no worker started the first probe")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := proxyScanState()
		if st.Running && st.Checked == 1 && st.Total == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	st := proxyScanState()
	if !st.Running || st.Checked != 1 || st.Total != 2 {
		t.Fatalf("mid-scan state=%+v, want Running=true Checked=1 Total=2", st)
	}
	closeSecond()
	runner.wait()
	if st := proxyScanState(); st.Running || st.Checked != 2 || st.Reason != "complete" {
		t.Fatalf("final state=%+v, want complete 2/2", st)
	}
}

type fakeScanTimer struct {
	mu      sync.Mutex
	now     time.Time
	fireAt  time.Time
	active  bool
	fn      func()
	resets  int
	resetCh chan time.Duration
}

func newFakeScanTimer(start time.Time) *fakeScanTimer {
	return &fakeScanTimer{
		now:     start,
		resetCh: make(chan time.Duration, 4),
	}
}

func (f *fakeScanTimer) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeScanTimer) AfterFunc(d time.Duration, fn func()) scanDeadlineTimer {
	f.mu.Lock()
	f.fireAt = f.now.Add(d)
	f.active = true
	f.fn = fn
	f.mu.Unlock()
	return f
}

func (f *fakeScanTimer) Stop() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	was := f.active
	f.active = false
	return was
}

func (f *fakeScanTimer) Reset(d time.Duration) bool {
	f.mu.Lock()
	was := f.active
	f.fireAt = f.now.Add(d)
	f.active = true
	f.resets++
	f.mu.Unlock()
	select {
	case f.resetCh <- d:
	default:
	}
	return was
}

func (f *fakeScanTimer) Advance(d time.Duration) bool {
	f.mu.Lock()
	f.now = f.now.Add(d)
	shouldFire := f.active && !f.now.Before(f.fireAt)
	fn := f.fn
	if shouldFire {
		f.active = false
	}
	f.mu.Unlock()
	if shouldFire && fn != nil {
		fn()
		return true
	}
	return false
}

func TestScanDeadlineExtensionKeepsContextAlive(t *testing.T) {
	settings := make([]*connect.ProxySettings, 101)
	for i := range settings {
		settings[i] = &connect.ProxySettings{Network: "tcp", Address: fmt.Sprintf("198.51.100.%d:1080", i+1)}
	}
	t0 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	t.Run("original deadline fires without extension", func(t *testing.T) {
		candidates := scanCandidates(t0, time.Time{}, proxyScanStages{UDP: true, IPv6: true}, settings[:1], noScanEntry)
		clock := newFakeScanTimer(t0)
		blocked := make(chan struct{})
		done := make(chan SnapshotProxyScan, 1)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		cfg := proxyScanConfig{
			Workers:     1,
			InitialWall: 40 * time.Millisecond,
			MaxWall:     40 * time.Millisecond,
			Now:         clock.Now,
			AfterFunc:   clock.AfterFunc,
			Check: func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
				close(blocked)
				<-ctx.Done()
				return proxyUDPResult{Status: proxyUDPUnknown}
			},
		}
		go func() { done <- runProxyScanWith(ctx, candidates, t0, cfg) }()

		select {
		case <-blocked:
		case <-time.After(time.Second):
			t.Fatal("check did not start")
		}
		if !clock.Advance(80 * time.Millisecond) {
			t.Fatal("original 40ms deadline did not fire after advancing 80ms")
		}
		select {
		case status := <-done:
			if status.Reason != "deadline" {
				t.Fatalf("status=%+v, want reason=deadline", status)
			}
		case <-time.After(time.Second):
			t.Fatal("scan did not stop after original deadline fired")
		}
	})

	t.Run("extension after 100 completions keeps final check alive past original deadline", func(t *testing.T) {
		candidates := scanCandidates(t0, time.Time{}, proxyScanStages{UDP: true, IPv6: true}, settings, noScanEntry)
		clock := newFakeScanTimer(t0)
		var calls atomic.Int32
		finalStarted := make(chan struct{})
		releaseFinal := make(chan struct{})
		var releaseOnce sync.Once
		closeRelease := func() { releaseOnce.Do(func() { close(releaseFinal) }) }
		finalCtxErr := make(chan error, 1)
		done := make(chan SnapshotProxyScan, 1)
		doneClosed := make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(func() {
			cancel()
			closeRelease()
			<-doneClosed
		})

		cfg := proxyScanConfig{
			Workers:     1,
			InitialWall: 40 * time.Millisecond,
			MaxWall:     5 * time.Second,
			Now:         clock.Now,
			AfterFunc:   clock.AfterFunc,
			Check: func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
				if calls.Add(1) == 101 {
					close(finalStarted)
					select {
					case <-releaseFinal:
						finalCtxErr <- ctx.Err()
					case <-ctx.Done():
						finalCtxErr <- ctx.Err()
					}
				}
				return proxyUDPResult{Status: proxyUDPOK}
			},
		}
		go func() {
			defer close(doneClosed)
			done <- runProxyScanWith(ctx, candidates, t0, cfg)
		}()

		select {
		case extended := <-clock.resetCh:
			if extended <= 40*time.Millisecond {
				t.Fatalf("extended delay=%v, want > 40ms", extended)
			}
		case <-time.After(time.Second):
			t.Fatal("deadline timer was not extended after 100 completions")
		}
		select {
		case <-finalStarted:
		case <-time.After(time.Second):
			t.Fatal("final check did not start")
		}
		// Advance past the original 40ms deadline; the extended 5s deadline must keep ctx alive.
		if clock.Advance(80 * time.Millisecond) {
			t.Fatal("extended deadline fired at 80ms")
		}
		closeRelease()
		if err := <-finalCtxErr; err != nil {
			t.Fatalf("final check ctx.Err()=%v, want nil past original deadline", err)
		}
		select {
		case status := <-done:
			if status.Reason != "complete" || status.Checked != 101 {
				t.Fatalf("status=%+v, want complete 101/101 after deadline extension", status)
			}
		case <-time.After(time.Second):
			t.Fatal("scan did not finish after releasing final check")
		}
	})
}

// A stalled name lookup for a STUN server must end with the probe: the lookup
// runs under the probe context, not on a background one.
func TestNativeUDPExitResolvesUnderTheProbeContext(t *testing.T) {
	prevDial, prevServers := nativeUDPDialFn, udpCheckStunServers
	t.Cleanup(func() { nativeUDPDialFn, udpCheckStunServers = prevDial, prevServers })
	udpCheckStunServers = []string{"stun.invalid:3478"}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	dialStarted := make(chan struct{})
	nativeUDPDialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if network != "udp4" {
			t.Errorf("native UDP dial network=%q, want udp4", network)
		}
		close(dialStarted)
		// the resolver stall: the dial returns only when the probe context ends
		<-ctx.Done()
		return nil, ctx.Err()
	}
	go func() {
		<-dialStarted
		cancel()
	}()

	type result struct {
		exit string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		exit, err := nativeUDPExit(ctx)
		done <- result{exit: exit, err: err}
	}()
	select {
	case got := <-done:
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("nativeUDPExit err=%v, want the probe context error", got.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("nativeUDPExit did not return after the probe context ended")
	}
}

// A scan that leaves a stage out must not measure the other stage's socket.
func TestNativeDirectProbeRunsOnlyTheStagesItIsGiven(t *testing.T) {
	prevDial, prevV6Dial, prevTargets, prevServers := nativeUDPDialFn, nativeIPv6DialFn, proxyIPv6Targets, udpCheckStunServers
	t.Cleanup(func() {
		nativeUDPDialFn, nativeIPv6DialFn, proxyIPv6Targets, udpCheckStunServers = prevDial, prevV6Dial, prevTargets, prevServers
	})
	udpCheckStunServers = []string{"127.0.0.1:1"}
	proxyIPv6Targets = []string{"2001:db8::1"}
	var udpDials, v6Dials atomic.Int32
	nativeUDPDialFn = func(context.Context, string, string) (net.Conn, error) {
		udpDials.Add(1)
		return nil, errors.New("no dial")
	}
	nativeIPv6DialFn = func(context.Context, string) (net.Conn, error) {
		v6Dials.Add(1)
		return nil, errors.New("no dial")
	}

	probeDirectCapability(withScanStages(context.Background(), proxyScanStages{UDP: false, IPv6: true}))
	if udpDials.Load() != 0 {
		t.Fatalf("the udp stage ran with its switch off: %d dials", udpDials.Load())
	}
	if v6Dials.Load() == 0 {
		t.Fatal("the ipv6 stage did not run")
	}

	udpDials.Store(0)
	v6Dials.Store(0)
	probeDirectCapability(withScanStages(context.Background(), proxyScanStages{UDP: true, IPv6: false}))
	if udpDials.Load() == 0 {
		t.Fatal("the udp stage did not run")
	}
	if v6Dials.Load() != 0 {
		t.Fatalf("the ipv6 stage ran with its switch off: %d dials", v6Dials.Load())
	}
}

// pipeExitDial serves one plain-HTTP request from the dial it hands back and
// answers with body, so the native exit lookup runs without a network.
func pipeExitDial(t *testing.T, body string) func(context.Context, string, string) (net.Conn, error) {
	t.Helper()
	return func(_ context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp6" {
			t.Errorf("native IPv6 exit network=%q, want tcp6", network)
		}
		if host, _, err := net.SplitHostPort(addr); err != nil || host != proxyIPv6ExitHost {
			t.Errorf("native IPv6 exit address=%q, want the IPv6 exit host", addr)
		}
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			buf := make([]byte, 512)
			if _, err := server.Read(buf); err != nil {
				return
			}
			server.Write([]byte("HTTP/1.0 200 OK\r\n\r\n" + body))
		}()
		return client, nil
	}
}

// reachableIPv6Target stubs the IPv6 reachability dial so the exit lookup is
// what the test measures.
func reachableIPv6Target(t *testing.T) func(context.Context, string) (net.Conn, error) {
	t.Helper()
	return func(context.Context, string) (net.Conn, error) {
		client, server := net.Pipe()
		server.Close()
		return client, nil
	}
}

// The native IPv6 record must be one the loader accepts: a supported UDP status
// and an exit that is an IPv6 address, measured over IPv6.
func TestNativeIPv6RecordSurvivesARestart(t *testing.T) {
	prevTargets, prevHost, prevV6Dial, prevExitDial := proxyIPv6Targets, proxyIPv6ExitHost, nativeIPv6DialFn, nativeTCPExitDialFn
	t.Cleanup(func() {
		proxyIPv6Targets, proxyIPv6ExitHost, nativeIPv6DialFn, nativeTCPExitDialFn = prevTargets, prevHost, prevV6Dial, prevExitDial
	})
	proxyIPv6Targets = []string{"2001:db8::1"}
	proxyIPv6ExitHost = "exit.invalid"
	nativeIPv6DialFn = reachableIPv6Target(t)

	t.Run("ipv6 exit", func(t *testing.T) {
		nativeTCPExitDialFn = pipeExitDial(t, "2001:db8::9")
		now := time.Now().Round(0)
		ipv6 := nativeIPv6Capability(context.Background())
		if ipv6.Status != proxyIPv6Yes || ipv6.UDP != "unknown" || ipv6.TCPExit != "2001:db8::9" {
			t.Fatalf("ipv6 result=%+v, want yes/unknown with the ipv6 exit", ipv6)
		}
		if !ipv6.valid(now.Add(time.Second)) {
			t.Fatalf("the loader would drop the record: %+v", ipv6)
		}
		path := filepath.Join(t.TempDir(), "proxy_udp_state.json")
		store := newProxyUDPCheckStore(nil)
		store.enablePersistence(path, now)
		store.recordDirect(proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.9", UDPExit: "198.51.100.9"}, ipv6, now)
		if !store.flushPersistWithin(3 * time.Second) {
			t.Fatal("direct result was not written")
		}
		reopened := newProxyUDPCheckStore(nil)
		reopened.enablePersistence(path, now.Add(time.Minute))
		_, restored, ok := reopened.directResult()
		if !ok || restored.Status != proxyIPv6Yes || restored.TCPExit != "2001:db8::9" {
			t.Fatalf("restored direct ipv6=%+v ok=%v, want the measured record", restored, ok)
		}
	})

	t.Run("ipv4 answer", func(t *testing.T) {
		nativeTCPExitDialFn = pipeExitDial(t, "198.51.100.4")
		now := time.Now().Round(0)
		ipv6 := nativeIPv6Capability(context.Background())
		if ipv6.Status != proxyIPv6Yes || ipv6.TCPExit != "" {
			t.Fatalf("ipv6 result=%+v, want reachability without an exit", ipv6)
		}
		if !ipv6.valid(now.Add(time.Second)) {
			t.Fatalf("the loader would drop the record: %+v", ipv6)
		}
	})
}

func TestNativeDirectDialsAreBoundedAndIPv4Pinned(t *testing.T) {
	prevExit, prevTargets, prevLimit, prevTCPDial, prevV6Dial := udpCheckTcpExitServers, proxyIPv6Targets, directProbeDialLimit, nativeTCPExitDialFn, nativeIPv6DialFn
	t.Cleanup(func() {
		udpCheckTcpExitServers = prevExit
		proxyIPv6Targets = prevTargets
		directProbeDialLimit = prevLimit
		nativeTCPExitDialFn = prevTCPDial
		nativeIPv6DialFn = prevV6Dial
	})
	directProbeDialLimit = 100 * time.Millisecond

	var tcpNetwork string
	var tcpDeadline time.Time
	nativeTCPExitDialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
		tcpNetwork = network
		var ok bool
		tcpDeadline, ok = ctx.Deadline()
		if !ok {
			t.Fatal("nativeTCPExit dial context has no deadline")
		}
		return nil, errors.New("dial failed")
	}

	stun, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("listen stun: %v", err)
	}
	t.Cleanup(func() { stun.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := stun.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < 20 {
				continue
			}
			req := append([]byte(nil), buf[:n]...)
			resp := []byte{0x01, 0x01, 0x00, 0x0c, 0x21, 0x12, 0xa4, 0x42}
			resp = append(resp, req[8:20]...)
			resp = binary.BigEndian.AppendUint16(resp, stunAttrXorMapped)
			resp = binary.BigEndian.AppendUint16(resp, 8)
			resp = append(resp, 0, stunFamilyIpv4)
			resp = binary.BigEndian.AppendUint16(resp, uint16(12345)^0x2112)
			for i, b := range []byte{127, 0, 0, 1} {
				resp = append(resp, b^[]byte{0x21, 0x12, 0xa4, 0x42}[i])
			}
			stun.WriteToUDP(resp, addr)
		}
	}()
	prevStun := udpCheckStunServers
	t.Cleanup(func() { udpCheckStunServers = prevStun })
	udpCheckStunServers = []string{stun.LocalAddr().String()}
	udpCheckTcpExitServers = []udpCheckTcpExitServer{{address: "127.0.0.1:1", host: "127.0.0.1"}}
	proxyIPv6Targets = []string{"2001:db8::1"}

	var v6Deadline time.Time
	nativeIPv6DialFn = func(ctx context.Context, addr string) (net.Conn, error) {
		var ok bool
		v6Deadline, ok = ctx.Deadline()
		if !ok {
			t.Fatal("nativeIPv6Capability dial context has no deadline")
		}
		return nil, errors.New("dial failed")
	}

	probeDirectCapability(context.Background())
	if tcpNetwork != "tcp4" {
		t.Fatalf("probeDirectCapability TCP exit network=%q, want tcp4", tcpNetwork)
	}
	if time.Until(tcpDeadline) > 200*time.Millisecond || time.Until(v6Deadline) > 200*time.Millisecond {
		t.Fatalf("deadlines exceeded limit: tcp=%v v6=%v", time.Until(tcpDeadline), time.Until(v6Deadline))
	}

	shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, _ = nativeTCPExit(shortCtx, "tcp4", udpCheckTcpExitServers[0])
	if time.Until(tcpDeadline) > 30*time.Millisecond {
		t.Fatalf("nativeTCPExit ignored earlier parent deadline: remaining=%v", time.Until(tcpDeadline))
	}
}

func TestForcedIPv6CheckWaitsForActiveRefresh(t *testing.T) {
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.1", UDPExit: "198.51.100.1"}
	})
	now := time.Now().Round(0)
	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.55:1080"}
	key := settings.Key()
	store.entries[key] = &proxyUDPCheckEntry{
		result:      proxyUDPResult{Status: proxyUDPOK},
		at:          now,
		completedAt: now,
	}

	activeEntered := make(chan struct{})
	releaseActive := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(releaseActive) }) }
	var probeCalls atomic.Int32
	store.ipv6Probe = func(ctx context.Context, _ *connect.ProxySettings, _ proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
		n := probeCalls.Add(1)
		if n == 1 {
			close(activeEntered)
			<-releaseActive
			return proxyIPv6Result{Status: proxyIPv6Yes, Source: "measured", UDP: "yes", TCPExit: "2001:db8::1", UDPExit: "2001:db8::1", At: at, Interval: time.Hour}, true
		}
		return proxyIPv6Result{Status: proxyIPv6No, Source: "measured", At: at, Interval: time.Hour}, true
	}

	activeDone := make(chan struct{})
	go func() {
		defer close(activeDone)
		store.refreshIPv6(context.Background(), settings, key, now)
	}()
	t.Cleanup(func() {
		closeRelease()
		<-activeDone
	})
	select {
	case <-activeEntered:
	case <-activeDone:
		t.Fatal("active IPv6 refresh returned before entering probe")
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for active IPv6 refresh to enter probe")
	}

	forcedDone := make(chan struct{})
	go func() {
		defer close(forcedDone)
		store.refreshIPv6(withForceCheck(context.Background()), settings, key, now)
	}()
	t.Cleanup(func() {
		closeRelease()
		<-forcedDone
	})

	// Give the forced call a brief window to reach the lock and block on ipv6Done.
	select {
	case <-forcedDone:
		t.Fatal("forced refresh returned before active refresh completed")
	case <-time.After(20 * time.Millisecond):
	}
	if probeCalls.Load() != 1 {
		t.Fatalf("forced refresh started concurrently: calls=%d, want 1", probeCalls.Load())
	}

	closeRelease()
	<-activeDone
	<-forcedDone

	if probeCalls.Load() != 2 {
		t.Fatalf("probeCalls=%d, want 2 (active then forced replacement)", probeCalls.Load())
	}
	store.mu.Lock()
	entry := store.entries[key]
	gotStatus := entry.ipv6.Status
	running := entry.ipv6Running
	store.mu.Unlock()
	if gotStatus != proxyIPv6No || running {
		t.Fatalf("final ipv6=(%v, running=%v), want (no, false)", gotStatus, running)
	}
}

func TestScanPublishesCompletionsDuringPressurePause(t *testing.T) {
	settings := []*connect.ProxySettings{
		{Network: "tcp", Address: "198.51.100.11:1080"},
		{Network: "tcp", Address: "198.51.100.12:1080"},
	}
	candidates := scanCandidates(time.Now(), time.Time{}, proxyScanStages{UDP: true, IPv6: true}, settings, noScanEntry)

	var pressureCalls int
	checkStarted := make(chan struct{}, 1)
	finishCheck := make(chan struct{})
	var finishOnce sync.Once
	closeFinish := func() { finishOnce.Do(func() { close(finishCheck) }) }
	waitEntered := make(chan struct{}, 1)
	releaseWait := make(chan struct{})
	var releaseWaitOnce sync.Once
	closeReleaseWait := func() { releaseWaitOnce.Do(func() { close(releaseWait) }) }
	progressCh := make(chan int, 4)

	cfg := proxyScanConfig{
		Workers: 1,
		MaxWall: 2 * time.Second,
		Pressure: func() float64 {
			pressureCalls++
			if pressureCalls == 1 {
				return 0
			}
			return 1.0
		},
		PauseStep:  5 * time.Millisecond,
		PauseLimit: 20 * time.Millisecond,
		Wait: func(ctx context.Context, d time.Duration) error {
			select {
			case waitEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseWait:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		Check: func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
			select {
			case checkStarted <- struct{}{}:
			default:
			}
			select {
			case <-finishCheck:
			case <-ctx.Done():
				return proxyUDPResult{Status: proxyUDPUnknown}
			}
			return proxyUDPResult{Status: proxyUDPOK}
		},
		OnProgress: func(checked int) {
			progressCh <- checked
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan SnapshotProxyScan, 1)
	doneClosed := make(chan struct{})
	go func() {
		defer close(doneClosed)
		done <- runProxyScanWith(ctx, candidates, time.Now(), cfg)
	}()
	t.Cleanup(func() {
		cancel()
		closeFinish()
		closeReleaseWait()
		<-doneClosed
	})

	select {
	case <-checkStarted:
	case <-time.After(time.Second):
		t.Fatal("first check did not start")
	}
	// Wait until the loop has entered the pressure pause wait.
	select {
	case <-waitEntered:
	case <-time.After(time.Second):
		t.Fatal("scan did not enter pressure pause")
	}
	// Complete the in-flight check while dispatch is paused and Wait is still blocked.
	closeFinish()
	select {
	case got := <-progressCh:
		if got != 1 {
			t.Fatalf("progress=%d, want 1", got)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("completion was not published while dispatch was paused under pressure")
	}
	closeReleaseWait()
	status := <-done
	if status.Reason != "deferred" || status.Checked != 1 {
		t.Fatalf("status=%+v, want reason=deferred checked=1", status)
	}
}

func TestStartProxyScanPassesStagesToNativeProbe(t *testing.T) {
	withTempHome(t)
	prevState, prevRunner, prevSettings, prevCheck, prevDirect := globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn
	t.Cleanup(func() {
		globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn = prevState, prevRunner, prevSettings, prevCheck, prevDirect
	})
	state := newControlState()
	globalControlState = state
	if err := state.set("udp_probe", "off"); err != nil {
		t.Fatal(err)
	}
	if err := state.set("proxy_ipv6_probe", "on"); err != nil {
		t.Fatal(err)
	}
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	t.Cleanup(runner.stopAndWait)
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { return nil, nil }
	var got proxyScanStages
	var seen bool
	probeDirectFn = func(ctx context.Context) (proxyUDPResult, proxyIPv6Result) {
		got, seen = scanStagesFromContext(ctx)
		return proxyUDPResult{Status: proxyUDPUnknown}, proxyIPv6Result{}
	}

	started, reason := startProxyScan(context.Background())
	if !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q)", started, reason)
	}
	runner.wait()
	if !seen || got.UDP || !got.IPv6 {
		t.Fatalf("direct probe stages=%+v seen=%v, want ipv6 only", got, seen)
	}
}

func TestIPv6OnlyScanEntrySurvivesRestart(t *testing.T) {
	prevState := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() { globalControlState = prevState })
	if err := globalControlState.set("udp_probe", "off"); err != nil {
		t.Fatal(err)
	}
	if err := globalControlState.set("proxy_ipv6_probe", "on"); err != nil {
		t.Fatal(err)
	}

	now := time.Now().Round(0)
	path := filepath.Join(t.TempDir(), "udp-state.json")
	store := newProxyUDPCheckStore(nil)
	store.ipv6Probe = func(_ context.Context, _ *connect.ProxySettings, _ proxyIPv6Result, checkNow time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
		return proxyIPv6Result{}.measured(checkNow, proxyIPv6Yes, "yes", "2001:db8::1", "2001:db8::1"), true
	}
	store.enablePersistence(path, now)
	start, _ := store.scanGeneration(now)

	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.91:1080"}
	scanCtx := withScanStages(withForceCheck(withIPv6Sweep(context.Background())), proxyScanStages{UDP: false, IPv6: true})
	store.Check(scanCtx, settings, now)
	store.flushPersist()

	reloadAt := time.Now().Round(0).Add(time.Second)
	if reloadAt.Before(now.Add(time.Second)) {
		reloadAt = now.Add(time.Second)
	}
	reloaded := newProxyUDPCheckStore(nil)
	reloaded.enablePersistence(path, reloadAt)
	state, ok := reloaded.scanEntryFor(settings.Key())
	if !ok {
		t.Fatal("IPv6-only entry was dropped on restart")
	}
	if state.ipv6At.IsZero() || state.ipv6At.Before(start) {
		t.Fatalf("restored ipv6At=%v, want >= %v", state.ipv6At, start)
	}
	reloaded.mu.Lock()
	entry := reloaded.cachedEntryLocked(settings.Key())
	reloaded.mu.Unlock()
	if entry == nil || entry.ipv6.Status != proxyIPv6Yes || !entry.at.IsZero() {
		t.Fatalf("restored entry=%+v, want ipv6=yes and zero udp at", entry)
	}
}

func TestIPv6StoppedStageStampSurvivesRestart(t *testing.T) {
	prevState := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() { globalControlState = prevState })
	if err := globalControlState.set("udp_probe", "off"); err != nil {
		t.Fatal(err)
	}
	if err := globalControlState.set("proxy_ipv6_probe", "on"); err != nil {
		t.Fatal(err)
	}

	now := time.Now().Round(0)
	path := filepath.Join(t.TempDir(), "udp-state.json")
	store := newProxyUDPCheckStore(nil)
	store.ipv6Probe = func(_ context.Context, _ *connect.ProxySettings, _ proxyIPv6Result, _ time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
		// Stage stopped on its own without producing a measurement.
		return proxyIPv6Result{}, false
	}
	store.enablePersistence(path, now)
	start, _ := store.scanGeneration(now)

	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.92:1080"}
	scanCtx := withScanStages(withForceCheck(withIPv6Sweep(context.Background())), proxyScanStages{UDP: false, IPv6: true})
	store.Check(scanCtx, settings, now)
	store.flushPersist()

	reloadAt := time.Now().Round(0).Add(time.Second)
	if reloadAt.Before(now.Add(time.Second)) {
		reloadAt = now.Add(time.Second)
	}
	reloaded := newProxyUDPCheckStore(nil)
	reloaded.enablePersistence(path, reloadAt)
	candidates := scanCandidates(reloadAt, start, proxyScanStages{UDP: false, IPv6: true}, []*connect.ProxySettings{settings}, reloaded.scanEntryFor)
	if len(candidates) != 0 {
		t.Fatalf("resumed scan re-selected identity whose IPv6 stage stopped on its own: %+v", candidates)
	}
}

func TestStartProxyScanIncludesNativeProbeInWallBudget(t *testing.T) {
	withTempHome(t)
	prevState, prevRunner, prevSettings, prevCheck, prevDirect, prevBudget, prevDirectLimit := globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn, proxyScanBudget, proxyDirectLimit
	t.Cleanup(func() {
		globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn, proxyScanBudget, proxyDirectLimit = prevState, prevRunner, prevSettings, prevCheck, prevDirect, prevBudget, prevDirectLimit
	})
	globalControlState = newControlState()
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	t.Cleanup(runner.stopAndWait)

	proxyScanBudget = 60 * time.Millisecond
	proxyDirectLimit = 20 * time.Millisecond
	settings := []*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.93:1080"}}
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { return settings, nil }
	scanCheckFn = func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
		<-ctx.Done()
		return proxyUDPResult{Status: proxyUDPUnknown, Err: ctx.Err()}
	}
	var directDeadline time.Time
	var hasDeadline bool
	probeDirectFn = func(ctx context.Context) (proxyUDPResult, proxyIPv6Result) {
		directDeadline, hasDeadline = ctx.Deadline()
		return proxyUDPResult{Status: proxyUDPUnknown}, proxyIPv6Result{}
	}

	startedAt := time.Now()
	started, reason := startProxyScan(context.Background())
	if !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q)", started, reason)
	}
	runner.wait()
	if !hasDeadline {
		t.Fatal("direct probe context has no deadline")
	}
	// The native probe deadline must fall within the single scan wall-clock budget.
	if over := directDeadline.Sub(startedAt.Add(proxyScanBudget)); over > 15*time.Millisecond {
		t.Fatalf("direct probe deadline exceeded scan wall budget by %s", over)
	}
}
