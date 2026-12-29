package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// The TLS only count survives a restart and a traffic reset, and a record
// written without it does not roll it back.
func TestLifetimeTLSOnlyPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	first := loadLifetimeMetrics(path)
	first.AddTLSOnly(3)
	if err := first.writeMergedLocked(lifetimeResetNone); err != nil {
		t.Fatal(err)
	}
	second := loadLifetimeMetrics(path)
	if got := second.TLSOnlyTotal(); got != 3 {
		t.Fatal("after a restart", got)
	}
	second.AddTLSOnly(2)
	if err := second.writeMergedLocked(lifetimeResetTraffic); err != nil {
		t.Fatal(err)
	}
	if got := loadLifetimeMetrics(path).TLSOnlyTotal(); got != 5 {
		t.Fatal("after a traffic reset", got)
	}
	// a second writer with an older view adds only its own delta
	first.AddTLSOnly(1)
	if err := first.writeMergedLocked(lifetimeResetNone); err != nil {
		t.Fatal(err)
	}
	if got := loadLifetimeMetrics(path).TLSOnlyTotal(); got != 6 {
		t.Fatal("after an overlapping writer", got)
	}
}

// The snapshot's all-time block reads the persisted store; a provider without
// a lifetime store omits the block instead of reporting zeros.
func TestSnapshotSessionLifetimeReadsStore(t *testing.T) {
	useLifetimeStore(t, filepath.Join(t.TempDir(), "lifetime.json"))
	lifetimeStore.Add(5, 2, 0, 0, 0, 0, 0)
	lifetimeStore.AddTLSOnly(4)
	got := sessionLifetimeSnapshot()
	if got == nil || got.PQE != 5 || got.Classical != 2 || got.TLSOnly != 4 {
		t.Fatalf("lifetime snapshot = %+v", got)
	}
	prev := lifetimeStore
	lifetimeStore = nil
	if got := sessionLifetimeSnapshot(); got != nil {
		t.Fatalf("no store must omit the lifetime block, got %+v", got)
	}
	lifetimeStore = prev
}

func TestTLSOnlyInMetricsAndRetirement(t *testing.T) {
	var b strings.Builder
	writePQESessionMetrics(&b, connect.PQECounts{TLSOnlyLifetime: 7})
	if !strings.Contains(b.String(), "\nurnet_peers_tls_only_total 7\n") {
		t.Fatal(b.String())
	}
	before := pqeTotalCounts().TLSOnlyLifetime
	encryptionManagers.mu.Lock()
	retirePQE(connect.PQECounts{TLSOnlyLifetime: 4})
	encryptionManagers.mu.Unlock()
	if got := pqeTotalCounts().TLSOnlyLifetime; got != before+4 {
		t.Fatal("retired count lost", got)
	}
}

// A peer that leaves after the collector's final sample, while the exit path
// waits for workers, is still counted in the persisted total, and the
// collector and exit path share one delta baseline so nothing is counted
// twice.
func TestFlushLifetimeOnExitPersistsTLSOnlyGainedAfterCollectorStops(t *testing.T) {
	_, counters, lp := setupLifetimeCollectorTest(t)
	if err := connect.RestoreMetricsCounters(counters); err != nil {
		t.Fatal(err)
	}
	useLifetimeStore(t, lp)
	t.Cleanup(func() {
		connect.SetNATClientObserver(nil)
		lifetimeCollectorMu.Lock()
		lifetimeCollectorDone = nil
		lifetimeCollectorMu.Unlock()
	})
	// Keep the package-global retired total as this test found it.
	encryptionManagers.mu.Lock()
	pqeRetired.mu.Lock()
	origRetired := pqeRetired.counts.TLSOnlyLifetime
	pqeRetired.mu.Unlock()
	encryptionManagers.mu.Unlock()
	t.Cleanup(func() {
		encryptionManagers.mu.Lock()
		pqeRetired.mu.Lock()
		pqeRetired.counts.TLSOnlyLifetime = origRetired
		pqeRetired.mu.Unlock()
		encryptionManagers.mu.Unlock()
	})

	before := pqeTotalCounts().TLSOnlyLifetime
	encryptionManagers.mu.Lock()
	retirePQE(connect.PQECounts{TLSOnlyLifetime: 3})
	encryptionManagers.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	startLifetimeCollector(ctx)
	cancel()
	if !waitForLifetimeCollector(5 * time.Second) {
		t.Fatal("lifetime collector did not stop")
	}
	if got := loadLifetimeMetrics(lp).TLSOnlyTotal(); got != uint64(before)+3 {
		t.Fatalf("after the collector stopped: %d, want %d", got, uint64(before)+3)
	}

	// A served TLS-only peer leaves during the exit window, after the
	// collector's last sample and before the store flushes.
	encryptionManagers.mu.Lock()
	retirePQE(connect.PQECounts{TLSOnlyLifetime: 2})
	encryptionManagers.mu.Unlock()

	flushLifetimeAndClientsOnExit(5 * time.Second)
	if got := loadLifetimeMetrics(lp).TLSOnlyTotal(); got != uint64(before)+5 {
		t.Fatalf("TLS only peers after the exit flush: %d, want %d", got, uint64(before)+5)
	}
}
