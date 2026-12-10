package main

import (
	"context"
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
