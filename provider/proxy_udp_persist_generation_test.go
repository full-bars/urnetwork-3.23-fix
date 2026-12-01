package main

import (
	"encoding/json"
	"os"
	"path/filepath"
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
