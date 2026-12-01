package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestScanShutdownDuringDiscovery(t *testing.T) {
	_, runner := setupProxyScanControlTest(t, nil, nil, func(context.Context) (proxyUDPResult, proxyIPv6Result) { return proxyUDPResult{}, proxyIPv6Result{} })
	entered := make(chan struct{})
	release := make(chan struct{})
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
	close(release)
	if <-result {
		t.Fatal("cancelled discovery started a scan")
	}
}

func TestScanProbePanicReleasesReservations(t *testing.T) {
	settings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.10:1080"}
	t.Run("udp", func(t *testing.T) {
		store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult { panic("udp") })
		func() { defer func() { recover() }(); store.Check(context.Background(), settings, time.Now()) }()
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
		func() {
			defer func() { recover() }()
			store.refreshIPv6(withForceCheck(context.Background()), settings, settings.Key(), time.Now())
		}()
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
