package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func waitScanDiscoveryIdle() {
	scanDiscoveryMu.Lock()
	call := scanDiscoveryActive
	scanDiscoveryMu.Unlock()
	if call != nil {
		<-call.done
	}
}

func TestScanShutdownDuringDiscovery(t *testing.T) {
	_, runner := setupProxyScanControlTest(t, nil, nil, func(context.Context) (proxyUDPResult, proxyIPv6Result) { return proxyUDPResult{}, proxyIPv6Result{} })
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseDiscovery := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseDiscovery)
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) {
		close(entered)
		<-release
		return nil, nil
	}
	result := make(chan bool, 1)
	go func() { started, _ := startProxyScan(context.Background()); result <- started }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("discovery did not start")
	}
	stopped := make(chan struct{})
	go func() { runner.stopAndWait(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel discovery")
	}
	releaseDiscovery()
	waitScanDiscoveryIdle()
	if <-result {
		t.Fatal("cancelled discovery started a scan")
	}
}

func TestScanProbePanicReleasesReservations(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.10:1080"}
	t.Run("udp", func(t *testing.T) {
		store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult { panic("udp") })
		logs := capturePanicLog(t)
		incomplete := false
		ctx := context.WithValue(context.Background(), proxyScanIncompleteKey{}, &incomplete)
		result := store.Check(ctx, settings, time.Now())
		if result.Status != proxyUDPUnknown || !errors.Is(result.Err, errProbePanicked) {
			t.Fatalf("result = %+v, want unknown with errProbePanicked", result)
		}
		if !incomplete {
			t.Fatal("a panicking probe left the scan candidate complete")
		}
		if joined := strings.Join(*logs, ""); !strings.Contains(joined, "udp") || !strings.Contains(joined, "goroutine ") {
			t.Fatalf("panic not logged with its stack: %q", joined)
		}
		store.mu.Lock()
		entry := store.entries[settings.Key()]
		store.mu.Unlock()
		if len(store.slots) != 0 || (entry != nil && entry.done != nil) {
			t.Fatal("UDP panic retained slot or running reservation")
		}
	})
	t.Run("ipv6", func(t *testing.T) {
		store := newProxyUDPCheckStore(nil)
		store.entries[settings.Key()] = &proxyUDPCheckEntry{}
		store.ipv6Probe = func(context.Context, *connect.ProxySettings, proxyIPv6Result, time.Time, proxyIPv6Dials) (proxyIPv6Result, bool) {
			panic("ipv6")
		}
		logs := capturePanicLog(t)
		if store.refreshIPv6(withForceCheck(context.Background()), settings, settings.Key(), time.Now()) {
			t.Fatal("a panicking stage was reported finished")
		}
		if joined := strings.Join(*logs, ""); !strings.Contains(joined, "ipv6") || !strings.Contains(joined, "goroutine ") {
			t.Fatalf("panic not logged with its stack: %q", joined)
		}
		store.mu.Lock()
		entry := store.entries[settings.Key()]
		store.mu.Unlock()
		if len(store.slots) != 0 || entry.ipv6Running || entry.ipv6Done != nil {
			t.Fatal("IPv6 panic retained slot or running reservation")
		}
	})
}

// capturePanicLog collects the important log lines of one test.
func capturePanicLog(t *testing.T) *[]string {
	t.Helper()
	var lines []string
	original := importantLogHook
	importantLogHook = func(line string) { lines = append(lines, line) }
	t.Cleanup(func() { importantLogHook = original })
	return &lines
}

func TestScanIncompleteIPv6StageIsPartial(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.11:1080"}
	store := newProxyUDPCheckStore(nil)
	ctx := withForceCheck(withIPv6Sweep(context.Background()))
	store.ipv6Probe = func(ctx context.Context, _ *connect.ProxySettings, _ proxyIPv6Result, _ time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
		return proxyIPv6Result{}, false
	}
	check := func(ctx context.Context, settings *connect.ProxySettings, now time.Time) proxyUDPResult {
		child, cancel := context.WithCancel(ctx)
		store.ipv6Probe = func(context.Context, *connect.ProxySettings, proxyIPv6Result, time.Time, proxyIPv6Dials) (proxyIPv6Result, bool) {
			cancel()
			return proxyIPv6Result{}, false
		}
		defer cancel()
		return store.Check(child, settings, now)
	}
	candidates := []proxyScanCandidate{{settings: settings, stages: proxyScanStages{IPv6: true}}}
	status := runProxyScanWith(ctx, candidates, time.Now(), proxyScanConfig{Workers: 1, Check: check})
	if status.Reason != "partial" {
		t.Fatalf("reason=%q, want partial for unfinished IPv6 stage", status.Reason)
	}
}

func TestScanCoordinatorPanicStopsWorkers(t *testing.T) {
	started := make(chan struct{})
	exited := make(chan struct{})
	calls := 0
	candidate := proxyScanCandidate{settings: &connect.ProxySettings{Network: "tcp", Address: "198.51.100.1:1080"}}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("expected coordinator panic")
			}
		}()
		runProxyScanWith(context.Background(), []proxyScanCandidate{candidate, candidate}, time.Now(), proxyScanConfig{
			Workers: 16,
			Pressure: func() float64 {
				calls++
				if calls > 1 {
					<-started
					panic("pressure")
				}
				return 0
			},
			Check: func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
				close(started)
				<-ctx.Done()
				close(exited)
				return proxyUDPResult{}
			},
		})
	}()
	select {
	case <-exited:
	default:
		t.Fatal("worker remained active after coordinator panic")
	}
}

func TestScanDiscoveryPanicAndCooldown(t *testing.T) {
	state, _ := setupProxyScanControlTest(t, nil, nil, nil)
	clock := withScanControlClock(t, time.Now())
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { panic("discovery") }
	if started, reason := startProxyScanFromControl(state); started || !strings.Contains(reason, "panicked") {
		t.Fatalf("discovery: %v %q", started, reason)
	}
	*clock = clock.Add(time.Minute - 100*time.Millisecond)
	if started, reason := startProxyScanFromControl(state); started || reason != "proxy scan cooldown, retry in 1s" {
		t.Fatalf("cooldown: %v %q", started, reason)
	}
}

func TestScanPersistGenerationExpiry(t *testing.T) {
	now := time.Now()
	entry := udpPersistEntry{Status: proxyUDPUnknown, ScanUDPAt: now.Add(-time.Minute)}
	for _, tc := range []struct {
		name  string
		start time.Time
		want  bool
	}{
		{"active", now.Add(-time.Hour), true}, {"expired", now.Add(-proxyScanMaxWall), false}, {"future", now.Add(time.Hour), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := retainPersistEntry(entry, now, tc.start, false); got != tc.want {
				t.Fatalf("retain=%v want %v", got, tc.want)
			}
		})
	}
}

func TestScanDiscoveryNilAuthLeavesProxyStateUnlocked(t *testing.T) {
	withTempHome(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home: %v", err)
	}
	stateDir := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "proxy"), []byte(`{"servers":{"198.51.100.1:1080":"k"},"auths":{"k":null}}`), 0o600); err != nil {
		t.Fatalf("write proxy config: %v", err)
	}
	if _, err := scanOnlineSettingsWithin(context.Background(), time.Now(), time.Now(), time.Second); err != nil {
		t.Fatalf("scanOnlineSettingsWithin with nil auth returned error: %v", err)
	}
	if !proxyStateMu.TryLock() {
		t.Fatal("proxyStateMu remained locked after discovery")
	}
	proxyStateMu.Unlock()
}

func TestNativeUDPExitCancelsPendingRead(t *testing.T) {
	prevDial, prevServers := nativeUDPDialFn, udpCheckStunServers
	t.Cleanup(func() { nativeUDPDialFn, udpCheckStunServers = prevDial, prevServers })
	udpCheckStunServers = []string{"198.51.100.20:3478"}
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	nativeUDPDialFn = func(context.Context, string, string) (net.Conn, error) {
		return client, nil
	}
	wrote := make(chan struct{})
	go func() {
		buf := make([]byte, 256)
		_, _ = server.Read(buf)
		close(wrote)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := nativeUDPExit(ctx)
		done <- err
	}()
	<-wrote
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("nativeUDPExit err=%v, want context.Canceled", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("nativeUDPExit did not unblock promptly on cancel")
	}
}

func TestNativeTCPExitCancelsEstablishedConn(t *testing.T) {
	prevDial, prevLimit := nativeTCPExitDialFn, directProbeDialLimit
	t.Cleanup(func() { nativeTCPExitDialFn, directProbeDialLimit = prevDial, prevLimit })
	directProbeDialLimit = 10 * time.Second
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	nativeTCPExitDialFn = func(context.Context, string, string) (net.Conn, error) {
		return client, nil
	}
	gotReq := make(chan struct{})
	go func() {
		buf := make([]byte, 256)
		_, _ = server.Read(buf)
		close(gotReq)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := nativeTCPExit(ctx, "tcp4", udpCheckTcpExitServer{address: "198.51.100.21:80", host: "example.invalid"})
		done <- err
	}()
	<-gotReq
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("nativeTCPExit err=%v, want context.Canceled", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("nativeTCPExit did not unblock promptly on cancel")
	}
}

func TestScanClaimResetsPriorStatusDuringDiscovery(t *testing.T) {
	_, runner := setupProxyScanControlTest(t, nil, nil, func(context.Context) (proxyUDPResult, proxyIPv6Result) {
		return proxyUDPResult{Status: proxyUDPOK}, proxyIPv6Result{}
	})
	runner.finish(SnapshotProxyScan{Started: time.Now().Add(-time.Hour), Checked: 7, Total: 7, Reason: "complete"})

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseDiscovery := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseDiscovery)

	settings := []*connect.ProxySettings{
		{Network: "tcp", Address: "198.51.100.31:1080"},
		{Network: "tcp", Address: "198.51.100.32:1080"},
	}
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) {
		close(entered)
		<-release
		return settings, nil
	}
	checkEntered := make(chan struct{}, 2)
	checkRelease := make(chan struct{})
	var checkOnce sync.Once
	releaseChecks := func() { checkOnce.Do(func() { close(checkRelease) }) }
	t.Cleanup(releaseChecks)
	scanCheckFn = func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
		select {
		case checkEntered <- struct{}{}:
		default:
		}
		select {
		case <-checkRelease:
		case <-ctx.Done():
		}
		return proxyUDPResult{Status: proxyUDPOK}
	}

	startedCh := make(chan bool, 1)
	go func() {
		started, _ := startProxyScan(context.Background())
		startedCh <- started
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("discovery did not start")
	}
	during := proxyScanState()
	if !during.Running || during.Checked != 0 || during.Total != 0 || during.Reason != "" || !during.Started.IsZero() {
		t.Fatalf("status during discovery leaked prior scan: %+v", during)
	}
	releaseDiscovery()
	if !<-startedCh {
		t.Fatal("startProxyScan did not start")
	}
	<-checkEntered
	after := proxyScanState()
	if !after.Running || after.Total != len(settings) {
		t.Fatalf("status after discovery=%+v, want running with total=%d", after, len(settings))
	}
	releaseChecks()
	runner.wait()
}

func TestScanCancelledDirectOnlyNotMarkedComplete(t *testing.T) {
	directEntered := make(chan struct{})
	_, runner := setupProxyScanControlTest(t, nil, nil, func(ctx context.Context) (proxyUDPResult, proxyIPv6Result) {
		close(directEntered)
		<-ctx.Done()
		return proxyUDPResult{Status: proxyUDPUnknown, Err: ctx.Err()}, proxyIPv6Result{}
	})
	store := globalProxyUDPCheck
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started, reason := startProxyScan(ctx)
	if !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q), want (true, started)", started, reason)
	}
	<-directEntered
	cancel()
	runner.wait()

	got := proxyScanState()
	if got.Reason != "cancelled" {
		t.Fatalf("reason=%q, want cancelled", got.Reason)
	}
	store.mu.Lock()
	complete := store.scanComplete
	store.mu.Unlock()
	if complete {
		t.Fatal("cancelled direct-only scan was marked complete")
	}
}

func TestScanDirectDeadlineWithCandidatesStaysResumable(t *testing.T) {
	prevDirectLimit := proxyDirectLimit
	t.Cleanup(func() { proxyDirectLimit = prevDirectLimit })
	proxyDirectLimit = 20 * time.Millisecond

	settings := []*connect.ProxySettings{
		{Network: "tcp", Address: "198.51.100.41:1080"},
	}
	_, runner := setupProxyScanControlTest(t, settings, func(context.Context, *connect.ProxySettings, time.Time) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.41", UDPExit: "198.51.100.41"}
	}, func(ctx context.Context) (proxyUDPResult, proxyIPv6Result) {
		<-ctx.Done()
		return proxyUDPResult{Status: proxyUDPUnknown, Err: ctx.Err()}, proxyIPv6Result{}
	})
	store := globalProxyUDPCheck

	started, reason := startProxyScan(context.Background())
	if !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q), want (true, started)", started, reason)
	}
	runner.wait()

	got := proxyScanState()
	if got.Reason != "deadline" {
		t.Fatalf("reason=%q, want deadline when direct probe times out", got.Reason)
	}
	store.mu.Lock()
	complete := store.scanComplete
	store.mu.Unlock()
	if complete {
		t.Fatal("scan with timed-out direct probe was marked complete")
	}
}

func TestScanResumedGenerationPreservesStartedTimestamp(t *testing.T) {
	settings := []*connect.ProxySettings{
		{Network: "tcp", Address: "198.51.100.42:1080"},
	}
	checkEntered := make(chan struct{})
	releaseCheck := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(releaseCheck) }) }
	t.Cleanup(closeRelease)

	_, runner := setupProxyScanControlTest(t, settings, func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
		close(checkEntered)
		select {
		case <-releaseCheck:
		case <-ctx.Done():
		}
		return proxyUDPResult{Status: proxyUDPOK}
	}, func(context.Context) (proxyUDPResult, proxyIPv6Result) {
		return proxyUDPResult{Status: proxyUDPOK}, proxyIPv6Result{Status: proxyIPv6Yes, Source: "measured", At: time.Now(), Interval: time.Hour}
	})
	genStart := time.Now().Add(-30 * time.Minute).Round(0)
	globalProxyUDPCheck.scanGeneration(genStart)

	started, reason := startProxyScan(context.Background())
	if !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q), want (true, started)", started, reason)
	}
	<-checkEntered
	running := proxyScanState()
	if !running.Running || !running.Started.Equal(genStart) {
		t.Fatalf("running state=%+v, want Started=%v", running, genStart)
	}
	closeRelease()
	runner.wait()
	finished := proxyScanState()
	if finished.Running || !finished.Started.Equal(genStart) {
		t.Fatalf("finished state=%+v, want Started=%v", finished, genStart)
	}
}

func TestForcedCheckTCPExitReuseCountsWaitOnInFlightEntry(t *testing.T) {
	prevReuseNow := proxyTCPExitReuseNow
	t.Cleanup(func() { proxyTCPExitReuseNow = prevReuseNow })

	var clockMu sync.Mutex
	fakeNow := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	reuseStartCaptured := make(chan struct{})
	var captureOnce sync.Once
	proxyTCPExitReuseNow = func() time.Time {
		clockMu.Lock()
		nowVal := fakeNow
		clockMu.Unlock()
		captureOnce.Do(func() { close(reuseStartCaptured) })
		return nowVal
	}

	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.43:1080"}
	now := fakeNow

	t.Run("expired while waiting on entry.done", func(t *testing.T) {
		var gotReusable string
		store := newProxyUDPCheckStore(func(ctx context.Context, _ *connect.ProxySettings) proxyUDPResult {
			gotReusable = reusableCachedTCPExit(ctx)
			return proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.43", UDPExit: "198.51.100.43", TCPExitObserved: true}
		})
		inFlightDone := make(chan struct{})
		store.entries[settings.Key()] = &proxyUDPCheckEntry{
			result:    proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.43", UDPExit: "198.51.100.43"},
			tcpExit:   "198.51.100.43",
			tcpExitAt: now.Add(-(proxyTCPExitMaxAge - time.Minute)),
			at:        now.Add(-time.Hour),
			done:      inFlightDone,
		}

		checkDone := make(chan struct{})
		go func() {
			defer close(checkDone)
			store.Check(withForceCheck(context.Background()), settings, now)
		}()
		<-reuseStartCaptured

		// Advance clock past the remaining 1-minute reuse budget while entry.done is held.
		clockMu.Lock()
		fakeNow = fakeNow.Add(2 * time.Minute)
		clockMu.Unlock()
		store.mu.Lock()
		store.entries[settings.Key()].done = nil
		close(inFlightDone)
		store.mu.Unlock()
		<-checkDone

		if gotReusable != "" {
			t.Fatalf("reusableCachedTCPExit=%q, want empty after wait exceeded reuse budget", gotReusable)
		}
	})

	t.Run("still fresh after short wait", func(t *testing.T) {
		clockMu.Lock()
		fakeNow = now
		clockMu.Unlock()
		reuseStartCaptured = make(chan struct{})
		captureOnce = sync.Once{}

		var gotReusable string
		store := newProxyUDPCheckStore(func(ctx context.Context, _ *connect.ProxySettings) proxyUDPResult {
			gotReusable = reusableCachedTCPExit(ctx)
			return proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.43", UDPExit: "198.51.100.43"}
		})
		inFlightDone := make(chan struct{})
		store.entries[settings.Key()] = &proxyUDPCheckEntry{
			result:    proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.43", UDPExit: "198.51.100.43"},
			tcpExit:   "198.51.100.43",
			tcpExitAt: now.Add(-(proxyTCPExitMaxAge - time.Minute)),
			at:        now.Add(-time.Hour),
			done:      inFlightDone,
		}

		checkDone := make(chan struct{})
		go func() {
			defer close(checkDone)
			store.Check(withForceCheck(context.Background()), settings, now)
		}()
		<-reuseStartCaptured

		clockMu.Lock()
		fakeNow = fakeNow.Add(30 * time.Second)
		clockMu.Unlock()
		store.mu.Lock()
		store.entries[settings.Key()].done = nil
		close(inFlightDone)
		store.mu.Unlock()
		<-checkDone

		if gotReusable != "198.51.100.43" {
			t.Fatalf("reusableCachedTCPExit=%q, want 198.51.100.43 within budget", gotReusable)
		}
	})
}

func TestRefreshIPv6SwitchOffWhileWaitingDoesNotStampScanComplete(t *testing.T) {
	prevState := globalControlState
	state := newControlState()
	globalControlState = state
	t.Cleanup(func() { globalControlState = prevState })
	if err := state.set("proxy_ipv6_probe", "on"); err != nil {
		t.Fatal(err)
	}

	now := time.Now().Round(0)
	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.44:1080"}
	var probeCalls atomic.Int32
	store := newProxyUDPCheckStore(nil)
	store.entries[settings.Key()] = &proxyUDPCheckEntry{
		result: proxyUDPResult{Status: proxyUDPOK},
		at:     now,
	}
	store.ipv6Probe = func(_ context.Context, _ *connect.ProxySettings, _ proxyIPv6Result, at time.Time, _ proxyIPv6Dials) (proxyIPv6Result, bool) {
		probeCalls.Add(1)
		return proxyIPv6Result{}.measured(at, proxyIPv6Yes, "yes", "2001:db8::44", "2001:db8::44"), true
	}

	// Hold the single scan slot so refreshIPv6 blocks waiting for it.
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	ctx := withScanSlots(withIPv6Sweep(withForceCheck(withScanStages(context.Background(), proxyScanStages{UDP: false, IPv6: true}))), slots)

	done := make(chan bool, 1)
	go func() {
		done <- store.refreshIPv6(ctx, settings, settings.Key(), now)
	}()

	// Wait until refreshIPv6 has taken the entry reservation and is blocked on slots.
	deadline := time.Now().Add(2 * time.Second)
	for {
		store.mu.Lock()
		running := store.entries[settings.Key()].ipv6Running
		store.mu.Unlock()
		if running {
			break
		}
		if time.Now().After(deadline) {
			<-slots
			t.Fatal("refreshIPv6 did not take reservation")
		}
		time.Sleep(time.Millisecond)
	}

	// Switch IPv6 probe off while refreshIPv6 is waiting for the slot, then release.
	if err := state.set("proxy_ipv6_probe", "off"); err != nil {
		t.Fatal(err)
	}
	<-slots

	if ok := <-done; ok {
		t.Fatal("refreshIPv6 returned true when skipped due to switch-off while waiting")
	}
	if probeCalls.Load() != 0 {
		t.Fatalf("ipv6Probe calls=%d, want 0", probeCalls.Load())
	}
	store.mu.Lock()
	ipv6At := store.entries[settings.Key()].scanIPv6At
	store.mu.Unlock()
	if !ipv6At.IsZero() {
		t.Fatalf("scanIPv6At=%v, want zero when stage was skipped", ipv6At)
	}

	// Turning the switch back on and resuming the generation must still select IPv6.
	if err := state.set("proxy_ipv6_probe", "on"); err != nil {
		t.Fatal(err)
	}
	resumed := scanCandidates(now.Add(time.Minute), now, proxyScanStages{UDP: false, IPv6: true}, []*connect.ProxySettings{settings}, store.scanEntryFor)
	if len(resumed) != 1 || !resumed[0].stages.IPv6 {
		t.Fatalf("resumed candidates=%+v, want ipv6 stage selected", resumed)
	}
}

func TestScanDirectResultPreservesInterruptedStageSeparately(t *testing.T) {
	t.Run("production partial UDP timeout preserves saved result while IPv6 completes", func(t *testing.T) {
		_, runner := setupProxyScanControlTest(t, nil, nil, nil)
		prevDirectLimit, prevDialLimit := proxyDirectLimit, directProbeDialLimit
		prevUDPDial, prevTCPDial, prevIPv6Dial := nativeUDPDialFn, nativeTCPExitDialFn, nativeIPv6DialFn
		prevStun, prevTCPServers, prevIPv6Targets := udpCheckStunServers, udpCheckTcpExitServers, proxyIPv6Targets
		t.Cleanup(func() {
			proxyDirectLimit, directProbeDialLimit = prevDirectLimit, prevDialLimit
			nativeUDPDialFn, nativeTCPExitDialFn, nativeIPv6DialFn = prevUDPDial, prevTCPDial, prevIPv6Dial
			udpCheckStunServers, udpCheckTcpExitServers, proxyIPv6Targets = prevStun, prevTCPServers, prevIPv6Targets
		})
		proxyDirectLimit = 600 * time.Millisecond
		directProbeDialLimit = time.Second
		udpCheckStunServers = []string{startFakeStun(t)}
		udpCheckTcpExitServers = []udpCheckTcpExitServer{{address: "198.51.100.54:80", host: "example.invalid"}}
		proxyIPv6Targets = []string{"2001:db8::54"}
		probeDirectFn = probeDirectCapability

		client, peer := net.Pipe()
		t.Cleanup(func() { _ = peer.Close() })
		nativeTCPExitDialFn = func(ctx context.Context, network, _ string) (net.Conn, error) {
			if network == "tcp6" {
				return nil, errors.New("IPv6 exit lookup unavailable")
			}
			go func() {
				buf := make([]byte, 512)
				_, _ = peer.Read(buf)
				<-ctx.Done()
			}()
			return client, nil
		}
		nativeIPv6DialFn = func(context.Context, string) (net.Conn, error) {
			conn, other := net.Pipe()
			other.Close()
			return conn, nil
		}

		store := globalProxyUDPCheck
		savedAt := time.Now().Add(-time.Hour).Round(0)
		savedUDP := proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.54", UDPExit: "198.51.100.54"}
		store.recordDirect(savedUDP, proxyIPv6Result{}, savedAt)

		started, reason := startProxyScan(context.Background())
		if !started || reason != "started" {
			t.Fatalf("startProxyScan=(%v, %q)", started, reason)
		}
		runner.wait()
		udpRes, ipv6Res, ok := store.directResult()
		if !ok {
			t.Fatal("directResult missing")
		}
		if udpRes.Status != savedUDP.Status || udpRes.TCPExit != savedUDP.TCPExit || udpRes.UDPExit != savedUDP.UDPExit {
			t.Fatalf("interrupted partial UDP overwrote saved result: got %+v, want %+v", udpRes, savedUDP)
		}
		if !udpRes.CheckedAt.Equal(savedAt) {
			t.Fatalf("interrupted UDP overwrote saved measurement time: got %v, want %v", udpRes.CheckedAt, savedAt)
		}
		if ipv6Res.Status != proxyIPv6Yes {
			t.Fatalf("completed IPv6 result=%+v, want yes", ipv6Res)
		}
	})

	t.Run("udp completed and ipv6 interrupted preserves saved ipv6", func(t *testing.T) {
		prevDirectLimit := proxyDirectLimit
		t.Cleanup(func() { proxyDirectLimit = prevDirectLimit })
		proxyDirectLimit = 20 * time.Millisecond

		_, runner := setupProxyScanControlTest(t, nil, nil, func(ctx context.Context) (proxyUDPResult, proxyIPv6Result) {
			<-ctx.Done()
			return proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.51", UDPExit: "198.51.100.51"}, proxyIPv6Result{}
		})
		store := globalProxyUDPCheck
		savedAt := time.Now().Add(-time.Hour).Round(0)
		store.recordDirect(
			proxyUDPResult{Status: proxyUDPNoRelay},
			proxyIPv6Result{}.measured(savedAt, proxyIPv6Yes, "unknown", "2001:db8::51", ""),
			savedAt,
		)

		started, reason := startProxyScan(context.Background())
		if !started || reason != "started" {
			t.Fatalf("startProxyScan=(%v, %q)", started, reason)
		}
		runner.wait()

		udpRes, ipv6Res, ok := store.directResult()
		if !ok {
			t.Fatal("directResult missing")
		}
		if udpRes.Status != proxyUDPOK || udpRes.UDPExit != "198.51.100.51" {
			t.Fatalf("direct UDP=%+v, want newly measured ok", udpRes)
		}
		if ipv6Res.Status != proxyIPv6Yes || ipv6Res.TCPExit != "2001:db8::51" {
			t.Fatalf("direct IPv6=%+v, want preserved yes", ipv6Res)
		}
	})

	t.Run("ipv6 completed and udp interrupted preserves saved udp", func(t *testing.T) {
		prevDirectLimit := proxyDirectLimit
		t.Cleanup(func() { proxyDirectLimit = prevDirectLimit })
		proxyDirectLimit = 20 * time.Millisecond

		_, runner := setupProxyScanControlTest(t, nil, nil, func(ctx context.Context) (proxyUDPResult, proxyIPv6Result) {
			<-ctx.Done()
			return proxyUDPResult{Status: proxyUDPUnknown, Err: ctx.Err()},
				proxyIPv6Result{}.measured(time.Now().Round(0), proxyIPv6Yes, "unknown", "2001:db8::52", "")
		})
		store := globalProxyUDPCheck
		savedAt := time.Now().Add(-time.Hour).Round(0)
		store.recordDirect(
			proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.52", UDPExit: "198.51.100.52"},
			proxyIPv6Result{},
			savedAt,
		)

		started, reason := startProxyScan(context.Background())
		if !started || reason != "started" {
			t.Fatalf("startProxyScan=(%v, %q)", started, reason)
		}
		runner.wait()

		udpRes, ipv6Res, ok := store.directResult()
		if !ok {
			t.Fatal("directResult missing")
		}
		if udpRes.Status != proxyUDPOK || udpRes.UDPExit != "198.51.100.52" {
			t.Fatalf("direct UDP=%+v, want preserved ok", udpRes)
		}
		if !udpRes.CheckedAt.Equal(savedAt) {
			t.Fatalf("direct UDP CheckedAt=%v, want preserved %v", udpRes.CheckedAt, savedAt)
		}
		if ipv6Res.Status != proxyIPv6Yes || ipv6Res.TCPExit != "2001:db8::52" {
			t.Fatalf("direct IPv6=%+v, want newly measured yes", ipv6Res)
		}
	})

	t.Run("completed probe with unknown answer still saves", func(t *testing.T) {
		_, runner := setupProxyScanControlTest(t, nil, nil, func(context.Context) (proxyUDPResult, proxyIPv6Result) {
			return proxyUDPResult{Status: proxyUDPUnknown}, proxyIPv6Result{}.measured(time.Now().Round(0), proxyIPv6Unknown, "", "", "")
		})
		store := globalProxyUDPCheck
		savedAt := time.Now().Add(-time.Hour).Round(0)
		store.recordDirect(
			proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.53", UDPExit: "198.51.100.53"},
			proxyIPv6Result{}.measured(savedAt, proxyIPv6Yes, "unknown", "2001:db8::53", ""),
			savedAt,
		)

		started, reason := startProxyScan(context.Background())
		if !started || reason != "started" {
			t.Fatalf("startProxyScan=(%v, %q)", started, reason)
		}
		runner.wait()

		udpRes, ipv6Res, ok := store.directResult()
		if !ok {
			t.Fatal("directResult missing")
		}
		if udpRes.Status != proxyUDPUnknown || ipv6Res.Status != proxyIPv6Unknown {
			t.Fatalf("completed unknown probe did not save: udp=%+v ipv6=%+v", udpRes, ipv6Res)
		}
	})
}

func TestScanDiscoveryTimeoutIsSingleFlight(t *testing.T) {
	prevFn := scanOnlineSettingsFn
	t.Cleanup(func() {
		scanOnlineSettingsFn = prevFn
		waitScanDiscoveryIdle()
	})

	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(closeRelease)

	want := []*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.60:1080"}}
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
		return want, nil
	}

	now := time.Now()
	for i := range 3 {
		if _, err := scanOnlineSettingsWithin(context.Background(), now, now, 10*time.Millisecond); err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("attempt %d err=%v, want timeout", i, err)
		}
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("discovery did not start")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("discovery calls during repeated timeouts=%d, want 1 (single-flight)", got)
	}

	// Releasing the single in-flight read lets a retry complete and clears the flight.
	closeRelease()
	waitScanDiscoveryIdle()

	got, err := scanOnlineSettingsWithin(context.Background(), now, now, time.Second)
	if err != nil {
		t.Fatalf("post-release discovery err=%v", err)
	}
	if len(got) != 1 || got[0].Key() != want[0].Key() {
		t.Fatalf("post-release discovery=%+v, want %+v", got, want)
	}
	if gotCalls := calls.Load(); gotCalls != 2 {
		t.Fatalf("discovery calls after release=%d, want 2", gotCalls)
	}
}

func TestScanCandidatesIgnoresFutureStageStampsAfterClockRollback(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	future := now.Add(2 * time.Hour)
	store := newProxyUDPCheckStore(nil)
	// Seed a future generation marker and roll the clock back via scanGeneration.
	store.mu.Lock()
	store.scanStart = future
	store.mu.Unlock()
	start, complete := store.scanGeneration(now)
	if complete || !start.Equal(now) {
		t.Fatalf("scanGeneration after rollback=(%v, %v), want (%v, false)", start, complete, now)
	}

	udpFuture := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.71:1080"}
	ipv6Future := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.72:1080"}
	bothFuture := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.73:1080"}
	validNow := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.74:1080"}

	store.mu.Lock()
	store.entries[udpFuture.Key()] = &proxyUDPCheckEntry{scanUDPAt: future, scanIPv6At: now}
	store.entries[ipv6Future.Key()] = &proxyUDPCheckEntry{scanUDPAt: now, scanIPv6At: future}
	store.entries[bothFuture.Key()] = &proxyUDPCheckEntry{scanUDPAt: future, scanIPv6At: future}
	store.entries[validNow.Key()] = &proxyUDPCheckEntry{scanUDPAt: now, scanIPv6At: now}
	store.mu.Unlock()

	got := scanCandidates(now, start, proxyScanStages{UDP: true, IPv6: true}, []*connect.ProxySettings{
		udpFuture, ipv6Future, bothFuture, validNow,
	}, store.scanEntryFor)
	byKey := make(map[string]proxyScanStages, len(got))
	for _, c := range got {
		byKey[c.key] = c.stages
	}
	if stages, ok := byKey[udpFuture.Key()]; !ok || !stages.UDP || stages.IPv6 {
		t.Fatalf("udpFuture stages=(%+v, ok=%v), want UDP=true IPv6=false", stages, ok)
	}
	if stages, ok := byKey[ipv6Future.Key()]; !ok || stages.UDP || !stages.IPv6 {
		t.Fatalf("ipv6Future stages=(%+v, ok=%v), want UDP=false IPv6=true", stages, ok)
	}
	if stages, ok := byKey[bothFuture.Key()]; !ok || !stages.UDP || !stages.IPv6 {
		t.Fatalf("bothFuture stages=(%+v, ok=%v), want UDP=true IPv6=true", stages, ok)
	}
	if _, ok := byKey[validNow.Key()]; ok {
		t.Fatalf("validNow should have been skipped when both stamps equal start/now")
	}
}

func TestScanOnlineSettingsSnapshotsOnlineAfterBlockingReads(t *testing.T) {
	withTempHome(t)
	connect.ResetProxyHealthForTesting()
	t.Cleanup(connect.ResetProxyHealthForTesting)

	proxyA, reasonA := classifyProxySourceLine("198.51.100.81:1080:u1:p1")
	proxyB, reasonB := classifyProxySourceLine("198.51.100.82:1080:u2:p2")
	if proxyA == nil || proxyB == nil {
		t.Fatalf("classifyProxySourceLine failed: %q %q", reasonA, reasonB)
	}
	proxyFile := filepath.Join(t.TempDir(), "proxies.txt")
	if err := os.WriteFile(proxyFile, []byte("198.51.100.81:1080:u1:p1\n198.51.100.82:1080:u2:p2\n"), 0600); err != nil {
		t.Fatalf("write proxy file: %v", err)
	}
	state := &ProxyState{
		Source: proxyFile,
		Proxies: map[string]ProxyEntry{
			proxyA.Key(): {ID: 1},
			proxyB.Key(): {ID: 2},
		},
	}
	if err := writeProxyState(state); err != nil {
		t.Fatalf("writeProxyState: %v", err)
	}
	// Only proxyA is online before discovery starts.
	connect.NoteLiveProxyHealth(proxyA.Key(), "up", time.Time{})

	// Hold proxyStateMu so scanOnlineSettings blocks on the state read.
	proxyStateMu.Lock()
	type discoveryResult struct {
		settings []*connect.ProxySettings
		err      error
	}
	resCh := make(chan discoveryResult, 1)
	go func() {
		now := time.Now()
		s, err := scanOnlineSettings(now, now)
		resCh <- discoveryResult{settings: s, err: err}
	}()

	// Give scanOnlineSettings a moment to reach proxyStateMu, then flip the
	// online set while the read is still blocked.
	time.Sleep(20 * time.Millisecond)
	connect.NoteLiveProxyHealth(proxyA.Key(), "dead", time.Time{})
	connect.NoteLiveProxyHealth(proxyB.Key(), "up", time.Time{})
	proxyStateMu.Unlock()

	res := <-resCh
	if res.err != nil {
		t.Fatalf("scanOnlineSettings err=%v", res.err)
	}
	if len(res.settings) != 1 || res.settings[0].Key() != proxyB.Key() {
		t.Fatalf("scanOnlineSettings returned %+v, want only fresh online proxy %s", res.settings, proxyB.Key())
	}
}

func TestDirectProbeStalledUDPDoesNotStarveIPv6(t *testing.T) {
	withTempHome(t)
	prevState, prevRunner, prevSettings, prevCheck, prevDirect, prevStore, prevDirectLimit, prevDialLimit, prevUDPDial, prevTCPDial, prevV6Dial, prevStun, prevV6Targets :=
		globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn, globalProxyUDPCheck, proxyDirectLimit, directProbeDialLimit, nativeUDPDialFn, nativeTCPExitDialFn, nativeIPv6DialFn, udpCheckStunServers, proxyIPv6Targets
	t.Cleanup(func() {
		globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn, globalProxyUDPCheck, proxyDirectLimit, directProbeDialLimit, nativeUDPDialFn, nativeTCPExitDialFn, nativeIPv6DialFn, udpCheckStunServers, proxyIPv6Targets =
			prevState, prevRunner, prevSettings, prevCheck, prevDirect, prevStore, prevDirectLimit, prevDialLimit, prevUDPDial, prevTCPDial, prevV6Dial, prevStun, prevV6Targets
	})

	state := newControlState()
	globalControlState = state
	if err := state.set("udp_probe", "on"); err != nil {
		t.Fatal(err)
	}
	if err := state.set("proxy_ipv6_probe", "on"); err != nil {
		t.Fatal(err)
	}

	store := newProxyUDPCheckStore(nil)
	savedUDP := proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.1", UDPExit: "198.51.100.1"}
	savedV6 := proxyIPv6Result{Status: proxyIPv6No, Source: "measured"}
	store.recordDirect(savedUDP, savedV6, time.Now().Add(-time.Hour))
	globalProxyUDPCheck = store

	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { return nil, nil }
	probeDirectFn = probeDirectCapability
	proxyDirectLimit = 120 * time.Millisecond
	directProbeDialLimit = 120 * time.Millisecond
	udpCheckStunServers = []string{"stun.invalid:3478"}
	proxyIPv6Targets = []string{"2001:db8::1"}

	// UDP stalls until its own stage context expires.
	nativeUDPDialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	// Stub the IPv6 exit lookup so the test never dials the network.
	nativeTCPExitDialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, errors.New("stubbed ipv6 exit lookup")
	}
	// IPv6 succeeds quickly if it still receives a live context with remaining budget.
	var ipv6SawLiveCtx atomic.Bool
	nativeIPv6DialFn = func(ctx context.Context, addr string) (net.Conn, error) {
		if ctx.Err() == nil {
			ipv6SawLiveCtx.Store(true)
			c1, c2 := net.Pipe()
			c2.Close()
			return c1, nil
		}
		return nil, ctx.Err()
	}

	ok, reason := startProxyScan(context.Background())
	if !ok {
		t.Fatalf("startProxyScan=(%v, %q)", ok, reason)
	}
	runner.wait()

	if !ipv6SawLiveCtx.Load() {
		t.Fatal("stalled UDP direct stage starved enabled IPv6 direct stage")
	}
	udpRes, v6Res, hasDirect := store.directResult()
	if !hasDirect {
		t.Fatal("directResult missing after partial direct probe")
	}
	if udpRes.Status != proxyUDPOK || udpRes.UDPExit != "198.51.100.1" {
		t.Fatalf("interrupted UDP overwrote saved result: got %+v, want %+v", udpRes, savedUDP)
	}
	if v6Res.Status != proxyIPv6Yes {
		t.Fatalf("completed IPv6 result not stored: got %+v, want yes", v6Res)
	}
	if st := proxyScanState(); st.Reason != "deadline" {
		t.Fatalf("scan status=%+v, want reason=deadline when UDP direct stage timed out", st)
	}

	// Lone enabled stage gets the full remaining budget (not halved).
	t.Run("lone enabled stage gets full remaining budget", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(withScanStages(context.Background(), proxyScanStages{UDP: false, IPv6: true}), 200*time.Millisecond)
		defer cancel()
		var v6Remaining time.Duration
		nativeIPv6DialFn = func(ctx context.Context, addr string) (net.Conn, error) {
			if dl, ok := ctx.Deadline(); ok {
				v6Remaining = time.Until(dl)
			}
			return nil, errors.New("fail")
		}
		directProbeDialLimit = time.Second
		probeDirectCapability(ctx)
		if v6Remaining < 130*time.Millisecond {
			t.Fatalf("lone IPv6 stage got reduced deadline=%v, want full ~200ms budget", v6Remaining)
		}
	})
}

type immediateTimeoutConn struct {
	net.Conn
}

func (c *immediateTimeoutConn) Read([]byte) (int, error) {
	return 0, os.ErrDeadlineExceeded
}

func TestDirectProbeUDPSocketTimeoutBeforeStageContextDoesNotOverwriteSaved(t *testing.T) {
	_, runner := setupProxyScanControlTest(t, nil, nil, nil)
	prevDirectLimit, prevDialLimit := proxyDirectLimit, directProbeDialLimit
	prevUDPDial, prevTCPDial, prevIPv6Dial := nativeUDPDialFn, nativeTCPExitDialFn, nativeIPv6DialFn
	prevStun, prevTCPServers, prevIPv6Targets := udpCheckStunServers, udpCheckTcpExitServers, proxyIPv6Targets
	t.Cleanup(func() {
		proxyDirectLimit, directProbeDialLimit = prevDirectLimit, prevDialLimit
		nativeUDPDialFn, nativeTCPExitDialFn, nativeIPv6DialFn = prevUDPDial, prevTCPDial, prevIPv6Dial
		udpCheckStunServers, udpCheckTcpExitServers, proxyIPv6Targets = prevStun, prevTCPServers, prevIPv6Targets
	})

	// Stage budget is shorter than directProbeDialLimit so the stage context is
	// the binding deadline on the TCP exit socket. Simulate the socket timing out
	// microseconds before the stage context timer fires.
	proxyDirectLimit = 2 * time.Second
	directProbeDialLimit = 10 * time.Second
	udpCheckStunServers = []string{startFakeStun(t)}
	udpCheckTcpExitServers = []udpCheckTcpExitServer{{address: "198.51.100.58:80", host: "example.invalid"}}
	proxyIPv6Targets = []string{"2001:db8::58"}
	probeDirectFn = probeDirectCapability

	nativeTCPExitDialFn = func(ctx context.Context, network, _ string) (net.Conn, error) {
		if network == "tcp6" {
			return nil, errors.New("stubbed ipv6 exit lookup")
		}
		client, peer := net.Pipe()
		go func() {
			buf := make([]byte, 512)
			_, _ = peer.Read(buf)
			_ = peer.Close()
		}()
		return &immediateTimeoutConn{Conn: client}, nil
	}
	nativeIPv6DialFn = func(context.Context, string) (net.Conn, error) {
		conn, other := net.Pipe()
		other.Close()
		return conn, nil
	}

	store := globalProxyUDPCheck
	savedAt := time.Now().Add(-time.Hour).Round(0)
	savedUDP := proxyUDPResult{Status: proxyUDPOK, TCPExit: "198.51.100.58", UDPExit: "198.51.100.58"}
	store.recordDirect(savedUDP, proxyIPv6Result{}, savedAt)

	started, reason := startProxyScan(context.Background())
	if !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q)", started, reason)
	}
	runner.wait()

	udpRes, ipv6Res, ok := store.directResult()
	if !ok {
		t.Fatal("directResult missing")
	}
	if udpRes.Status != savedUDP.Status || udpRes.TCPExit != savedUDP.TCPExit || udpRes.UDPExit != savedUDP.UDPExit {
		t.Fatalf("socket timeout before stageCtx overwrote saved UDP: got %+v, want %+v", udpRes, savedUDP)
	}
	if !udpRes.CheckedAt.Equal(savedAt) {
		t.Fatalf("saved UDP CheckedAt=%v, want preserved %v", udpRes.CheckedAt, savedAt)
	}
	if ipv6Res.Status != proxyIPv6Yes {
		t.Fatalf("completed IPv6=%+v, want yes", ipv6Res)
	}
	if st := proxyScanState(); st.Reason != "deadline" {
		t.Fatalf("scan status=%+v, want reason=deadline", st)
	}
}

func TestScanFinalProgressCountsCompletedBeforeCancel(t *testing.T) {
	settings := []*connect.ProxySettings{
		{Network: "tcp", Address: "198.51.100.95:1080"},
		{Network: "tcp", Address: "198.51.100.96:1080"},
	}
	candidates := scanCandidates(time.Now(), time.Time{}, proxyScanStages{UDP: true, IPv6: true}, settings, noScanEntry)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var progress atomic.Int32
	firstDone := make(chan struct{})
	secondEntered := make(chan struct{})
	var callNum atomic.Int32

	cfg := proxyScanConfig{
		Workers: 1,
		MaxWall: 5 * time.Second,
		OnProgress: func(checked int) {
			progress.Store(int32(checked))
			if checked == 1 {
				close(firstDone)
			}
		},
		Check: func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
			if callNum.Add(1) == 1 {
				return proxyUDPResult{Status: proxyUDPOK}
			}
			close(secondEntered)
			<-ctx.Done()
			return proxyUDPResult{Status: proxyUDPUnknown, Err: ctx.Err()}
		},
	}

	done := make(chan SnapshotProxyScan, 1)
	go func() { done <- runProxyScanWith(ctx, candidates, time.Now(), cfg) }()

	select {
	case <-firstDone:
	case <-time.After(3 * time.Second):
		t.Fatal("first check did not finish")
	}
	select {
	case <-secondEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("second check did not start")
	}
	cancel()

	status := <-done
	if status.Running || status.Reason != "cancelled" || status.Checked != 1 || progress.Load() != 1 {
		t.Fatalf("status=%+v progress=%d, want Running=false Reason=cancelled Checked=1", status, progress.Load())
	}

	// Pre-cancelled context also returns Running=false.
	pre := runProxyScanWith(ctx, candidates, time.Now(), cfg)
	if pre.Running || pre.Reason != "cancelled" || pre.Checked != 0 {
		t.Fatalf("pre-cancelled status=%+v, want Running=false Reason=cancelled Checked=0", pre)
	}
}
