package main

import (
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestHTTPProxyParkRule_TriggersAndRelease(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	tracker := newHTTPProxyTracker(func() time.Time { return now })
	tracker.SetTotalProxies(5)

	// 1. Scheme line parks at load time.
	tracker.ParkScheme("scheme-key")
	if !tracker.IsParked("scheme-key") {
		t.Fatal("scheme line must be parked at load time")
	}

	// 2. HTTP reply parks immediately and closes ParkedChan.
	chHTTP := tracker.ParkedChan("http-reply-key")
	tracker.RecordOutcome(2, "http-reply-key", "198.51.100.2:8080", connect.ProxyDialStageGreetingHTTP)
	if !tracker.IsParked("http-reply-key") {
		t.Fatal("HTTP reply must park the proxy")
	}
	select {
	case <-chHTTP:
	default:
		t.Fatal("ParkedChan must be closed once proxy is parked by HTTP reply")
	}

	// 3. Active CONNECT confirmation parks immediately and closes ParkedChan.
	chConfirm := tracker.ParkedChan("confirm-key")
	tracker.RecordOutcome(3, "confirm-key", "198.51.100.3:8080", connect.ProxyDialStageGreetingSilent)
	if tracker.IsParked("confirm-key") {
		t.Fatal("unconfirmed silent proxy must not be parked yet")
	}
	tracker.RecordConfirmedHTTP(3, "confirm-key", "198.51.100.3:8080")
	if !tracker.IsParked("confirm-key") {
		t.Fatal("confirmed HTTP proxy must be parked")
	}
	select {
	case <-chConfirm:
	default:
		t.Fatal("ParkedChan must be closed once proxy is parked by confirmation")
	}

	// 4. Unconfirmed silent and plain unreachable proxies stay unparked across cycles.
	for cycle := 0; cycle < 4; cycle++ {
		now = now.Add(5 * time.Minute)
		tracker.RecordOutcome(4, "silent-only-key", "198.51.100.4:8080", connect.ProxyDialStageGreetingSilent)
		tracker.RecordOutcome(5, "tcp-refused-key", "198.51.100.5:8080", connect.ProxyDialStageTCPConnect)
	}
	if tracker.IsParked("silent-only-key") {
		t.Fatal("unconfirmed silent proxy must stay unparked for normal retry")
	}
	if tracker.IsParked("tcp-refused-key") {
		t.Fatal("plain unreachable proxy must stay unparked for normal retry")
	}
	if got := tracker.ParkedCount(); got != 3 {
		t.Fatalf("ParkedCount = %d, want 3", got)
	}

	// 5. Simulate retry loop: a confirmed proxy is attempted once, never retried.
	attempts := 0
	for cycle := 0; cycle < 5; cycle++ {
		if tracker.IsParked("confirm-key") {
			break
		}
		attempts++
		now = now.Add(5 * time.Minute)
	}
	if attempts != 0 {
		t.Fatalf("parked proxy was retried %d times, want 0", attempts)
	}

	// 6. List reload releases the parked proxy.
	tracker.Release("confirm-key")
	if tracker.IsParked("confirm-key") {
		t.Fatal("Release must unpark the proxy on list reload")
	}
	if got := tracker.ParkedCount(); got != 2 {
		t.Fatalf("ParkedCount after Release = %d, want 2", got)
	}
}

func TestHTTPProxyParkRule_HealthSnapshotAndWarmupCounters(t *testing.T) {
	const (
		idxGood   = 90101
		idxParked = 90102
	)
	connect.RegisterProxy(idxGood, "198.51.100.11:1080", "198.51.100.11:1080|good")
	connect.RegisterProxy(idxParked, "198.51.100.12:8080", "198.51.100.12:8080|bad")
	defer connect.UnregisterProxy(idxGood)
	defer connect.UnregisterProxy(idxParked)

	connect.MarkProxyHTTPParked(idxParked, true)

	if got := connect.ProxyHTTPParkedCount(); got < 1 {
		t.Fatalf("ProxyHTTPParkedCount = %d, want >= 1", got)
	}

	_, _, _, _, connecting := connect.ProxyHealthSnapshot()
	for _, entry := range connecting {
		if entry == "proxy[90102] (198.51.100.12:8080)" {
			t.Fatalf("parked HTTP proxy must not appear in connecting: %v", connecting)
		}
	}

	if eff := paceMonitorEffectiveTotal(10, 4); eff != 6 {
		t.Fatalf("paceMonitorEffectiveTotal(10, 4) = %d, want 6", eff)
	}
	if eff := paceMonitorEffectiveTotal(3, 5); eff != 0 {
		t.Fatalf("paceMonitorEffectiveTotal(3, 5) = %d, want 0", eff)
	}
}
