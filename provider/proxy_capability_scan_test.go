package main

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestScanForceBypassesFreshResultAndUsesScanSlots(t *testing.T) {
	now := time.Now()
	calls := 0
	store := newProxyUDPCheckStore(func(ctx context.Context, settings *connect.ProxySettings) proxyUDPResult {
		calls++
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
}
