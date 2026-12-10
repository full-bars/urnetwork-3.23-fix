package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// A proxy whose exit mismatch the store already holds fresh starts the slot in
// tcp-only, so no flow sends a datagram through the known bad exit before the
// first check runs. A proxy with no fresh result keeps the optimistic start.
func TestProxySlotUdpStartsTcpOnlyOnAFreshRejection(t *testing.T) {
	rejected := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.7:1080"}
	unseen := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.8:1080"}
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPOK}
	})
	store.entries[rejected.Key()] = &proxyUDPCheckEntry{
		at:     time.Now(),
		result: proxyUDPResult{Status: proxyUDPExitMismatch},
	}

	// a long first-probe wait keeps the check from deciding the mode here
	settings := testProxySlotUdpSettings()
	settings.FirstProbeJitter = time.Hour
	settings.After = func(time.Duration) <-chan time.Time { return nil }

	slotUdp := newTestSlotUdpWithSettings(t, rejected, store, settings, nil)
	if mode, verdict := slotUdp.currentMode(); mode != proxySlotUdpTcpOnly || verdict != proxyUDPExitMismatch {
		t.Fatalf("a fresh rejection started the slot as mode %v verdict %v", mode, verdict)
	}
	other := newTestSlotUdpWithSettings(t, unseen, store, settings, nil)
	if mode, _ := other.currentMode(); mode != proxySlotUdpOptimistic {
		t.Fatalf("a proxy with no result started the slot as mode %v", mode)
	}
}

// A fresh rejection stays in effect while a recheck of the same proxy runs.
func TestProxySlotUdpStartsTcpOnlyWhileARecheckRuns(t *testing.T) {
	rejected := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.9:1080"}
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPOK}
	})
	store.entries[rejected.Key()] = &proxyUDPCheckEntry{
		at:     time.Now(),
		result: proxyUDPResult{Status: proxyUDPExitMismatch},
		done:   make(chan struct{}),
	}
	settings := testProxySlotUdpSettings()
	settings.FirstProbeJitter = time.Hour
	settings.After = func(time.Duration) <-chan time.Time { return nil }

	slotUdp := newTestSlotUdpWithSettings(t, rejected, store, settings, nil)
	if mode, verdict := slotUdp.currentMode(); mode != proxySlotUdpTcpOnly || verdict != proxyUDPExitMismatch {
		t.Fatalf("a rejection under a running recheck started the slot as mode %v verdict %v", mode, verdict)
	}
}

// A failure that lands while the first check waits is not undone by a cached
// pass: the first check asks the proxy again.
func TestProxySlotUdpFirstCheckProbesAfterAFailureDuringTheWait(t *testing.T) {
	clock := newUdpTestClock(t)
	settings := clockSlotUdpSettings(clock, testProxySlotUdpSettings())
	settings.FirstProbeJitter = 5 * time.Second
	var probes atomic.Int32
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		probes.Add(1)
		return proxyUDPResult{Status: proxyUDPOK}
	})
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: "198.51.100.10:1080"}
	// a pass the store still holds fresh
	store.entries[proxySettings.Key()] = &proxyUDPCheckEntry{
		at:     clock.Now(),
		result: proxyUDPResult{Status: proxyUDPOK},
	}
	sink, reports := recordingReport()
	slotUdp := newTestSlotUdpWithSettings(t, proxySettings, store, settings, sink)

	first := clock.nextWaitOf(t, 5*time.Second)
	slotUdp.endpointFailed(nil, errors.New("the proxy reaped the association"))
	clock.fire(first)
	if reported := nextSlotUdpReport(t, reports); reported.mode != proxySlotUdpEnabled {
		t.Fatalf("reported %s, want udp after a fresh probe", reported.mode)
	}
	if probes.Load() != 1 {
		t.Fatalf("the first check made %d probes after a failure, want 1", probes.Load())
	}
}
