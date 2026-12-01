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
// cancellation or restart must not be resumed once it is older than the scan
// ceiling. Its stage stamps would make the next scan skip identities measured
// days ago and report completion on those stale results.
func TestScanGenerationExpiresPartialPastMaxWall(t *testing.T) {
	now := time.Now().Round(0)
	old := now.Add(-proxyScanMaxWall - time.Minute)
	path := filepath.Join(t.TempDir(), "state.json")
	store := newProxyUDPCheckStore(nil)
	store.enablePersistence(path, old)
	setScanGenerationForTest(t, store, old, false)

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
