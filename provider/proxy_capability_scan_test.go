package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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

func TestScanGenerationResume(t *testing.T) {
	prevDelay := udpPersistDelay
	udpPersistDelay = time.Millisecond
	t.Cleanup(func() { udpPersistDelay = prevDelay })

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
	prevDelay := udpPersistDelay
	udpPersistDelay = time.Millisecond
	t.Cleanup(func() { udpPersistDelay = prevDelay })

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
