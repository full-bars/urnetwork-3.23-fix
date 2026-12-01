package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setScanGenerationForTest(t *testing.T, store *proxyUDPCheckStore, start time.Time, complete bool) {
	t.Helper()
	store.mu.Lock()
	defer store.mu.Unlock()
	store.scanStart = start.Round(0)
	store.scanComplete = complete
}

// A partial generation left by a run that ended by deadline, deferral,
// cancellation or restart must not be resumed once it reaches the scan
// ceiling or is future-dated. Its stage stamps would make the next scan skip
// identities measured earlier and report completion on those stale results.
func TestScanGenerationExpiresPartialPastMaxWall(t *testing.T) {
	now := time.Now().Round(0)
	for _, tc := range []struct {
		name  string
		start time.Time
	}{
		{"past ceiling", now.Add(-proxyScanMaxWall - time.Minute)},
		{"at ceiling", now.Add(-proxyScanMaxWall)},
		{"future", now.Add(time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			store := newProxyUDPCheckStore(nil)
			store.enablePersistence(path, tc.start)
			setScanGenerationForTest(t, store, tc.start, false)

			start, complete := store.scanGeneration(now)
			if !start.Equal(now) || complete {
				t.Fatalf("stale partial generation was resumed: start=%v complete=%v, want %v false", start, complete, now)
			}
			if !store.flushPersistWithin(3 * time.Second) {
				t.Fatal("fresh generation was not written")
			}
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var state udpPersistFile
			if err := json.Unmarshal(b, &state); err != nil {
				t.Fatal(err)
			}
			if !state.ScanStart.Equal(now) || state.ScanComplete {
				t.Fatalf("persisted generation start=%v complete=%v, want %v false", state.ScanStart, state.ScanComplete, now)
			}
		})
	}
}

// enablePersistence discards expired or future-dated scan generations on load.
func TestEnablePersistenceDiscardsExpiredScanGeneration(t *testing.T) {
	now := time.Now().Round(0)
	for _, tc := range []struct {
		name  string
		start time.Time
	}{
		{"at ceiling", now.Add(-proxyScanMaxWall)},
		{"past ceiling", now.Add(-proxyScanMaxWall - time.Minute)},
		{"future", now.Add(time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			b, err := json.Marshal(udpPersistFile{
				Version:      2,
				Entries:      []udpPersistEntry{},
				ScanStart:    tc.start,
				ScanComplete: false,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, b, 0o600); err != nil {
				t.Fatal(err)
			}
			store := newProxyUDPCheckStore(nil)
			store.enablePersistence(path, now)
			store.mu.Lock()
			gotStart, gotComplete := store.scanStart, store.scanComplete
			store.mu.Unlock()
			if !gotStart.IsZero() || gotComplete {
				t.Fatalf("loaded expired generation: start=%v complete=%v, want zero/false", gotStart, gotComplete)
			}
		})
	}
}

// A recent partial generation still resumes with its original start so the
// scan measures only the stages left unchecked by the earlier run.
func TestScanGenerationResumesPartialWithinMaxWall(t *testing.T) {
	now := time.Now().Round(0)
	recent := now.Add(-proxyScanMaxWall + time.Minute)
	store := newProxyUDPCheckStore(nil)
	setScanGenerationForTest(t, store, recent, false)

	start, complete := store.scanGeneration(now)
	if !start.Equal(recent) || complete {
		t.Fatalf("recent partial generation changed: start=%v complete=%v, want %v false", start, complete, recent)
	}
}

// Resetting a future-dated generation must clear old stage stamps in both
// live entries and persisted entries so they cannot re-activate once the wall
// clock catches up inside the new generation window.
func TestScanGenerationFutureResetClearsOldStageStamps(t *testing.T) {
	now := time.Now().Round(0)
	future := now.Add(2 * time.Hour)
	store := newProxyUDPCheckStore(nil)
	key := "tcp:198.51.100.77:1080"
	hash := udpPersistKey(key)

	store.mu.Lock()
	store.scanStart = future
	store.entries[key] = &proxyUDPCheckEntry{scanUDPAt: future, scanIPv6At: future}
	store.persisted = map[string]udpPersistEntry{
		hash: {Key: hash, Status: proxyUDPUnknown, ScanUDPAt: future, ScanIPv6At: future},
	}
	store.mu.Unlock()

	start, complete := store.scanGeneration(now)
	if !start.Equal(now) || complete {
		t.Fatalf("scanGeneration=(%v, %v), want (%v, false)", start, complete, now)
	}
	store.mu.Lock()
	entry := store.entries[key]
	saved := store.persisted[hash]
	store.mu.Unlock()
	if !entry.scanUDPAt.IsZero() || !entry.scanIPv6At.IsZero() {
		t.Fatalf("live entry kept old future stage stamps: udp=%v ipv6=%v", entry.scanUDPAt, entry.scanIPv6At)
	}
	if !saved.ScanUDPAt.IsZero() || !saved.ScanIPv6At.IsZero() {
		t.Fatalf("persisted entry kept old future stage stamps: udp=%v ipv6=%v", saved.ScanUDPAt, saved.ScanIPv6At)
	}
}

// Background persistence must prune scan progress against the current clock,
// not against a stale future write high-water mark left by a clock rollback.
func TestPersistWriterPrunesScanProgressAgainstCurrentClock(t *testing.T) {
	prevNow := udpPersistNow
	t.Cleanup(func() { udpPersistNow = prevNow })

	base := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	clock := base
	udpPersistNow = func() time.Time { return clock }

	path := filepath.Join(t.TempDir(), "state.json")
	store := newProxyUDPCheckStore(nil)
	store.enablePersistence(path, base)

	// Simulate a future write high-water mark (past proxyScanMaxWall) before a
	// clock rollback, then start a fresh generation at base and record scan
	// progress at base.
	key := "tcp:198.51.100.78:1080"
	hash := udpPersistKey(key)
	store.mu.Lock()
	store.persistNow = base.Add(proxyScanMaxWall + time.Hour)
	store.scanStart = base
	store.scanComplete = false
	entry := &proxyUDPCheckEntry{result: proxyUDPResult{Status: proxyUDPUnknown}, scanIPv6At: base}
	store.entries[key] = entry
	_ = store.persistLocked(key, entry, base)
	store.mu.Unlock()

	if !store.flushPersistWithin(3 * time.Second) {
		t.Fatal("flush timed out")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state udpPersistFile
	if err := json.Unmarshal(b, &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Entries) != 1 || state.Entries[0].Key != hash {
		t.Fatalf("fresh scan progress was pruned by future persistNow high-water mark: %+v", state.Entries)
	}

	// Advancing the current clock past proxyScanMaxWall prunes the stale scan
	// progress even if no newer write moved persistNow.
	clock = base.Add(proxyScanMaxWall + time.Minute)
	store.mu.Lock()
	store.markPersistenceDirtyLocked(base)
	store.mu.Unlock()
	if !store.flushPersistWithin(3 * time.Second) {
		t.Fatal("second flush timed out")
	}
	b, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	state = udpPersistFile{}
	if err := json.Unmarshal(b, &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Entries) != 0 {
		t.Fatalf("expired scan progress was not pruned against current clock: %+v", state.Entries)
	}
}

// Capacity ordering must use the most recent activity across UDP, IPv6 and
// scan stage stamps so recent IPv6-only records (zero At) are not evicted first.
func TestWriteUDPPersistFileDoesNotRankRecentIPv6OnlyAsOldest(t *testing.T) {
	base := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	const fillerCount = 1025
	oversized := strings.Repeat("x", 64<<10)
	ipv6Key := fmt.Sprintf("%064x", 0)
	list := make([]udpPersistEntry, 0, fillerCount+1)
	// Recent IPv6-only entry has zero At but fresh IPv6.At.
	list = append(list, udpPersistEntry{
		Key:    ipv6Key,
		Status: proxyUDPUnknown,
		IPv6:   proxyIPv6Result{}.measured(base, proxyIPv6Yes, "yes", "2001:db8::1", "2001:db8::1"),
	})
	// Older UDP entries fill the file past udpStateMaxBytes.
	for i := 1; i <= fillerCount; i++ {
		list = append(list, udpPersistEntry{
			Key:     fmt.Sprintf("%064x", i),
			Status:  proxyUDPOK,
			At:      base.Add(-time.Duration(i) * time.Minute),
			TCPExit: oversized,
		})
	}
	path := filepath.Join(t.TempDir(), "state.json")
	dropped, err := writeUDPPersistFile(path, list, udpPersistExtras{})
	if err != nil {
		t.Fatal(err)
	}
	if len(dropped) == 0 {
		t.Fatal("expected byte-limit eviction")
	}
	for _, k := range dropped {
		if k == ipv6Key {
			t.Fatal("recent IPv6-only entry was evicted as oldest")
		}
	}
}

func TestStorePruneActivityTimestampUsesIPv6WhenUDPZero(t *testing.T) {
	base := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	olderUDP := &proxyUDPCheckEntry{at: base.Add(-time.Hour)}
	recentIPv6Only := &proxyUDPCheckEntry{
		ipv6: proxyIPv6Result{}.measured(base, proxyIPv6Yes, "yes", "2001:db8::2", "2001:db8::2"),
	}
	if !recentIPv6Only.latestActivityAtLocked().After(olderUDP.latestActivityAtLocked()) {
		t.Fatalf("recent IPv6-only activity=%v not after older UDP=%v",
			recentIPv6Only.latestActivityAtLocked(), olderUDP.latestActivityAtLocked())
	}
}
