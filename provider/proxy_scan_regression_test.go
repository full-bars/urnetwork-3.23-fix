package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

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
	<-entered
	stopped := make(chan struct{})
	go func() { runner.stopAndWait(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel discovery")
	}
	releaseDiscovery()
	if <-result {
		t.Fatal("cancelled discovery started a scan")
	}
}

func TestScanProbePanicReleasesReservations(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.10:1080"}
	t.Run("udp", func(t *testing.T) {
		store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult { panic("udp") })
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			store.Check(context.Background(), settings, time.Now())
		}()
		if recovered == nil {
			t.Fatal("expected UDP probe panic")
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
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			store.refreshIPv6(withForceCheck(context.Background()), settings, settings.Key(), time.Now())
		}()
		if recovered == nil {
			t.Fatal("expected IPv6 probe panic")
		}
		store.mu.Lock()
		entry := store.entries[settings.Key()]
		store.mu.Unlock()
		if len(store.slots) != 0 || entry.ipv6Running || entry.ipv6Done != nil {
			t.Fatal("IPv6 panic retained slot or running reservation")
		}
	})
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
	<-entered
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
	prevStore := globalProxyUDPCheck
	t.Cleanup(func() { globalProxyUDPCheck = prevStore })
	store := newProxyUDPCheckStore(nil)
	globalProxyUDPCheck = store

	directEntered := make(chan struct{})
	_, runner := setupProxyScanControlTest(t, nil, nil, func(ctx context.Context) (proxyUDPResult, proxyIPv6Result) {
		close(directEntered)
		<-ctx.Done()
		return proxyUDPResult{Status: proxyUDPUnknown, Err: ctx.Err()}, proxyIPv6Result{}
	})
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
