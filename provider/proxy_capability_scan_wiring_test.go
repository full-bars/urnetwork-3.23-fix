package main

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// setupProxyScanControlTest isolates the process-wide scan seams so the
// control-socket wiring can be exercised without real proxies or network.
func setupProxyScanControlTest(
	t *testing.T,
	settings []*connect.ProxySettings,
	check func(context.Context, *connect.ProxySettings, time.Time) proxyUDPResult,
	direct func(context.Context) (proxyUDPResult, proxyIPv6Result),
) (*controlState, *proxyScanRunner) {
	t.Helper()
	withTempHome(t)
	prevState, prevRunner, prevSettings, prevCheck, prevDirect, prevStore :=
		globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn, globalProxyUDPCheck
	t.Cleanup(func() {
		globalControlState, globalProxyScanRunner, scanOnlineSettingsFn, scanCheckFn, probeDirectFn, globalProxyUDPCheck =
			prevState, prevRunner, prevSettings, prevCheck, prevDirect, prevStore
	})
	state := newControlState()
	globalControlState = state
	runner := &proxyScanRunner{}
	globalProxyScanRunner = runner
	globalProxyUDPCheck = newProxyUDPCheckStore(nil)
	t.Cleanup(func() { stopAndWaitForScan(t, runner) })
	scanOnlineSettingsFn = func(time.Time, time.Time) ([]*connect.ProxySettings, error) { return settings, nil }
	scanCheckFn = check
	probeDirectFn = direct
	return state, runner
}

func withScanAuditRing(t *testing.T) *AuditRing {
	t.Helper()
	prev := globalAuditRing
	ring := &AuditRing{path: filepath.Join(t.TempDir(), "audit.json")}
	globalAuditRing = ring
	t.Cleanup(func() { globalAuditRing = prev })
	return ring
}

func withScanControlClock(t *testing.T, start time.Time) *time.Time {
	t.Helper()
	prevNow, prevCooldown, prevLast := proxyScanControlNow, proxyScanControlCooldown, lastProxyScanControlAt
	fake := start
	proxyScanControlNow = func() time.Time { return fake }
	proxyScanControlCooldown = time.Minute
	lastProxyScanControlAt = time.Time{}
	t.Cleanup(func() {
		proxyScanControlNow, proxyScanControlCooldown, lastProxyScanControlAt = prevNow, prevCooldown, prevLast
	})
	return &fake
}

func waitForScan(t *testing.T, runner *proxyScanRunner) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		runner.wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("scan runner did not finish")
	}
}

func stopAndWaitForScan(t *testing.T, runner *proxyScanRunner) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		runner.stopAndWait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Error("scan runner did not stop during cleanup")
	}
}

func scanAuditEntries(ring *AuditRing) []CommandAudit {
	entries, _ := ring.Entries(100, "")
	var scans []CommandAudit
	for _, entry := range entries {
		if entry.Cmd == "proxy_scan" {
			scans = append(scans, entry)
		}
	}
	return scans
}

// The control socket records operator scan requests like it records shutdown,
// and refuses a second request inside the cooldown window.
func TestProxyScanControlAuditAndCooldown(t *testing.T) {
	state, runner := setupProxyScanControlTest(t,
		[]*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.51:1080"}},
		func(context.Context, *connect.ProxySettings, time.Time) proxyUDPResult {
			return proxyUDPResult{Status: proxyUDPUnknown}
		},
		func(context.Context) (proxyUDPResult, proxyIPv6Result) {
			return proxyUDPResult{Status: proxyUDPUnknown}, proxyIPv6Result{}
		},
	)
	ring := withScanAuditRing(t)
	clock := withScanControlClock(t, time.Now())
	state.setLifetimeContext(context.Background())

	resp := handleControlRequest(state, controlRequest{Cmd: "proxy_scan"})
	if !resp.OK || resp.Value != "started" {
		t.Fatalf("first proxy_scan=%+v, want started", resp)
	}
	waitForScan(t, runner)
	scans := scanAuditEntries(ring)
	if len(scans) != 1 || scans[0].Source != "control-socket" || !scans[0].OK {
		t.Fatalf("audit entries after first scan=%+v, want one successful control-socket entry", scans)
	}

	resp = handleControlRequest(state, controlRequest{Cmd: "proxy_scan"})
	if resp.OK || !strings.Contains(resp.Error, "cooldown") {
		t.Fatalf("second proxy_scan=%+v, want cooldown error", resp)
	}
	if scans = scanAuditEntries(ring); len(scans) != 2 || scans[0].OK || scans[0].Error == "" {
		t.Fatalf("audit entries after rejection=%+v, want a failed entry with an error", scans)
	}

	*clock = clock.Add(proxyScanControlCooldown + time.Second)
	resp = handleControlRequest(state, controlRequest{Cmd: "proxy_scan"})
	if !resp.OK || resp.Value != "started" {
		t.Fatalf("proxy_scan after cooldown=%+v, want started", resp)
	}
	waitForScan(t, runner)
	if scans = scanAuditEntries(ring); len(scans) != 3 {
		t.Fatalf("audit entries=%d, want 3", len(scans))
	}
}

// A panic in a probe check must not take down the provider: the scan finishes,
// the runner reports it, and the generation stays incomplete.
func TestProxyScanCheckPanicFinishesRunner(t *testing.T) {
	_, runner := setupProxyScanControlTest(t,
		[]*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.52:1080"}},
		func(context.Context, *connect.ProxySettings, time.Time) proxyUDPResult {
			panic("probe exploded")
		},
		func(context.Context) (proxyUDPResult, proxyIPv6Result) {
			return proxyUDPResult{Status: proxyUDPUnknown}, proxyIPv6Result{}
		},
	)

	if started, reason := startProxyScan(context.Background()); !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q)", started, reason)
	}
	waitForScan(t, runner)
	status := proxyScanState()
	if status.Running || status.Reason != "panic" {
		t.Fatalf("status=%+v, want finished with panic reason", status)
	}
	globalProxyUDPCheck.mu.Lock()
	complete := globalProxyUDPCheck.scanComplete
	globalProxyUDPCheck.mu.Unlock()
	if complete {
		t.Fatal("a panicking scan marked its generation complete")
	}
}

// A panic outside the check workers, in the direct probe, is contained too.
func TestProxyScanDirectProbePanicFinishesRunner(t *testing.T) {
	_, runner := setupProxyScanControlTest(t, nil,
		func(context.Context, *connect.ProxySettings, time.Time) proxyUDPResult {
			return proxyUDPResult{Status: proxyUDPUnknown}
		},
		func(context.Context) (proxyUDPResult, proxyIPv6Result) {
			panic("direct probe exploded")
		},
	)

	if started, reason := startProxyScan(context.Background()); !started || reason != "started" {
		t.Fatalf("startProxyScan=(%v, %q)", started, reason)
	}
	waitForScan(t, runner)
	status := proxyScanState()
	if status.Running || status.Reason != "panic" {
		t.Fatalf("status=%+v, want finished with panic reason", status)
	}
}

// The scan started from the control socket follows the provider's lifetime, so
// shutdown cancels a running scan instead of leaving it to the process exit.
func TestProxyScanControlLifetimeCancel(t *testing.T) {
	dispatched := make(chan struct{})
	var dispatchedOnce sync.Once
	state, runner := setupProxyScanControlTest(t,
		[]*connect.ProxySettings{{Network: "tcp", Address: "198.51.100.53:1080"}},
		func(ctx context.Context, _ *connect.ProxySettings, _ time.Time) proxyUDPResult {
			dispatchedOnce.Do(func() { close(dispatched) })
			<-ctx.Done()
			return proxyUDPResult{Status: proxyUDPUnknown}
		},
		func(context.Context) (proxyUDPResult, proxyIPv6Result) {
			return proxyUDPResult{Status: proxyUDPUnknown}, proxyIPv6Result{}
		},
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	state.setLifetimeContext(ctx)
	withScanControlClock(t, time.Now())

	resp := handleControlRequest(state, controlRequest{Cmd: "proxy_scan"})
	if !resp.OK || resp.Value != "started" {
		t.Fatalf("proxy_scan=%+v, want started", resp)
	}
	select {
	case <-dispatched:
	case <-time.After(3 * time.Second):
		t.Fatal("probe was not dispatched")
	}
	cancel()
	waitForScan(t, runner)
	status := proxyScanState()
	if status.Running || status.Reason != "cancelled" {
		t.Fatalf("status=%+v, want cancelled scan finished with cancelled reason", status)
	}
}
