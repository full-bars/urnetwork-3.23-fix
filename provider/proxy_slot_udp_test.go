package main

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// testProxySlotUdpSettings is a slot's pacing with no jitter and short waits, so
// a test never sleeps on the production schedule.
func testProxySlotUdpSettings() *proxySlotUdpSettings {
	return &proxySlotUdpSettings{
		ReprobeTimeout:                10 * time.Millisecond,
		ReprobeMaxTimeout:             40 * time.Millisecond,
		NotSupportedReprobeTimeout:    10 * time.Millisecond,
		NotSupportedReprobeMaxTimeout: 40 * time.Millisecond,
		FirstProbeJitter:              0,
		OptimisticFlowCap:             proxySlotUdpOptimisticFlowCap,
		OptimisticSetupTimeout:        proxySlotUdpOptimisticSetupTimeout,
	}
}

// testSlotUdp is a slot udp manager for a test, with its verdict settled before
// it is returned: the check starts at slot start, so the helper waits for the
// optimistic window to end.
func testSlotUdp(t *testing.T, proxySettings *connect.ProxySettings, store *proxyUDPCheckStore) *proxySlotUdp {
	t.Helper()
	slotUdp := newTestSlotUdp(t, proxySettings, store)
	if slotUdp != nil {
		waitSlotUdpChecked(t, slotUdp)
	}
	return slotUdp
}

// newTestSlotUdp is a slot udp manager whose first check has not answered yet.
func newTestSlotUdp(t *testing.T, proxySettings *connect.ProxySettings, store *proxyUDPCheckStore) *proxySlotUdp {
	t.Helper()
	if proxySettings == nil {
		return nil
	}
	slotUdp := newProxySlotUdp(context.Background(), proxySettings, testProxySlotUdpSettings(), store, nil)
	t.Cleanup(slotUdp.close)
	return slotUdp
}

// waitSlotUdpChecked waits for the slot's first check to end.
func waitSlotUdpChecked(t *testing.T, slotUdp *proxySlotUdp) (proxySlotUdpMode, proxyUDPStatus) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mode, verdict := slotUdp.currentMode()
		if mode != proxySlotUdpOptimistic {
			return mode, verdict
		}
		if time.Now().After(deadline) {
			t.Fatalf("the slot's udp check never finished")
		}
		time.Sleep(time.Millisecond)
	}
}

// The backoff schedule is pure: transient failures wait 10 s doubling to
// 30 minutes, a refusal that names the command waits 30 minutes doubling to
// three hours, and both ladders reset when the slot carries udp again.
func TestProxySlotUdpBackoffSchedule(t *testing.T) {
	previous := proxySlotUdpJitter
	proxySlotUdpJitter = func(d time.Duration) time.Duration { return d }
	t.Cleanup(func() { proxySlotUdpJitter = previous })

	settings := defaultProxySlotUdpSettings()
	backoff := newProxySlotUdpBackoff(settings)

	var transient []time.Duration
	for i := 0; i < 10; i += 1 {
		transient = append(transient, backoff.next(false))
	}
	wantTransient := []time.Duration{
		10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second,
		160 * time.Second, 320 * time.Second, 640 * time.Second, 1280 * time.Second,
		30 * time.Minute, 30 * time.Minute,
	}
	for i := range wantTransient {
		if transient[i] != wantTransient[i] {
			t.Fatalf("transient step %d = %s, want %s", i, transient[i], wantTransient[i])
		}
	}

	var notSupported []time.Duration
	for i := 0; i < 5; i += 1 {
		notSupported = append(notSupported, backoff.next(true))
	}
	wantNotSupported := []time.Duration{
		30 * time.Minute, time.Hour, 2 * time.Hour, 3 * time.Hour, 3 * time.Hour,
	}
	for i := range wantNotSupported {
		if notSupported[i] != wantNotSupported[i] {
			t.Fatalf("not-supported step %d = %s, want %s", i, notSupported[i], wantNotSupported[i])
		}
	}

	backoff.reset()
	if got := backoff.next(false); got != 10*time.Second {
		t.Fatalf("after a reset the transient wait = %s, want 10s", got)
	}
	if got := backoff.next(true); got != 30*time.Minute {
		t.Fatalf("after a reset the not-supported wait = %s, want 30m", got)
	}
}

// The jitter keeps a wait within a tenth of its value.
func TestProxySlotUdpJitterIsBounded(t *testing.T) {
	for i := 0; i < 200; i += 1 {
		base := 30 * time.Minute
		got := proxySlotUdpJitter(base)
		if got < base-base/10 || base+base/10 < got {
			t.Fatalf("jitter(%s) = %s, want within a tenth", base, got)
		}
	}
	if got := proxySlotUdpJitter(0); got != 0 {
		t.Fatalf("jitter(0) = %s, want 0", got)
	}
}
