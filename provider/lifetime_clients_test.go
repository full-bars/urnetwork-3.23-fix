package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestLifetimeClientsSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	lm := loadLifetimeMetrics(path)
	lm.CountClients(3)
	lm.CountClients(3) // nothing new
	lm.CountClients(5)
	lm.Flush()
	_, since := lm.ClientTotal(5)

	// The next process starts its own tracker at zero.
	lm = loadLifetimeMetrics(path)
	if got := clientTotal(lm); got != 5 {
		t.Fatalf("reloaded clients = %d, want 5", got)
	}
	lm.CountClients(2)
	if total, gotSince := lm.ClientTotal(4); total != 9 || gotSince.Unix() != since.Unix() {
		t.Fatalf("clients = %d since %v, want 9 since %v", total, gotSince, since)
	}
}

// Two live processes (a hot swap) each add the clients they found. A reset in
// one discards the other process's pending observations.
func TestLifetimeClientsMergeAndReset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	a, b := loadLifetimeMetrics(path), loadLifetimeMetrics(path)
	a.CountClients(10)
	b.CountClients(20)
	a.Flush()
	b.Flush()
	if got := clientTotal(loadLifetimeMetrics(path)); got != 30 {
		t.Fatalf("merged clients = %d, want 30", got)
	}
	a.Add(0, 0, 0, 0, 0, 0, 7)
	a.CountClients(11) // found before the reset, not yet saved
	if err := b.ResetClients(func() uint64 { return 20 }); err != nil {
		t.Fatal(err)
	}
	_, resetSince := b.ClientTotal(20)
	a.Flush()
	reloaded := loadLifetimeMetrics(path)
	if got := clientTotal(reloaded); got != 0 {
		t.Fatalf("clients after the reset = %d, want 0", got)
	}
	if _, since := reloaded.ClientTotal(0); since.Unix() != resetSince.Unix() {
		t.Fatalf("clients since %v after the reset, want %v", since, resetSince)
	}
	if billed, _ := reloaded.TrafficTotals(); billed != 7 {
		t.Fatalf("the client reset changed the billed total: %d, want 7", billed)
	}
	a.CountClients(13)
	b.CountClients(21)
	a.Flush()
	b.Flush()
	if got := clientTotal(loadLifetimeMetrics(path)); got != 3 {
		t.Fatalf("clients = %d, want 3", got)
	}

	// A traffic reset leaves the client count alone.
	if err := a.ResetTraffic(); err != nil {
		t.Fatal(err)
	}
	if got := clientTotal(loadLifetimeMetrics(path)); got != 3 {
		t.Fatalf("the traffic reset changed the client count: %d, want 3", got)
	}
}

func TestLifetimeClientsResetFailureChangesNothing(t *testing.T) {
	dir := t.TempDir()
	lm := loadLifetimeMetrics(filepath.Join(dir, "lifetime.json"))
	lm.CountClients(4)
	lm.Flush()
	_, since := lm.ClientTotal(4)
	lm.path = dir // reading a directory as the store fails
	restarted := false
	if err := lm.ResetClients(func() uint64 { restarted = true; return 4 }); err == nil {
		t.Fatal("reset unexpectedly succeeded")
	}
	if total, gotSince := lm.ClientTotal(4); total != 4 || !gotSince.Equal(since) || restarted {
		t.Fatalf("after a failed reset: %d since %v, restarted=%v; want 4 since %v, not restarted", total, gotSince, restarted, since)
	}
}

// A reset whose rename went through but whose directory sync failed is in
// place: it reports the error, as a traffic reset does, and counts from zero.
func TestLifetimeClientsResetDirectorySyncFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	lm := loadLifetimeMetrics(path)
	lm.CountClients(4)
	lm.Flush()
	expected := errors.New("directory sync failed")
	original := lifetimeMetricsSyncDir
	lifetimeMetricsSyncDir = func(string) error { return expected }
	t.Cleanup(func() { lifetimeMetricsSyncDir = original })
	restarted := false
	if err := lm.ResetClients(func() uint64 { restarted = true; return 6 }); !errors.Is(err, expected) {
		t.Fatalf("reset error = %v, want %v", err, expected)
	}
	if total, _ := lm.ClientTotal(6); total != 0 || !restarted {
		t.Fatalf("after the reset: %d clients, restarted=%v; want 0 and restarted", total, restarted)
	}
	saved, _, exists, err := readLifetimeMetricsFile(path)
	if err != nil || !exists || saved.UniqueClients == nil || *saved.UniqueClients != 0 {
		t.Fatalf("saved clients after the reset: count=%v exists=%v error=%v, want stored zero", saved.UniqueClients, exists, err)
	}
}

// An older build rewrites the record without the client fields. The count is
// then unknown, so the process keeps its committed count and continues
// counting observations in its current generation.
func TestLifetimeClientsSurviveAnOlderWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	lm := loadLifetimeMetrics(path)
	lm.CountClients(5)
	lm.Flush()
	_, since := lm.ClientTotal(5)

	older := persistedLifetimeMetrics{PQEOpens: 1, SavedAt: time.Now().UTC().Format(time.RFC3339)}
	blob, err := json.Marshal(older)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0600); err != nil {
		t.Fatal(err)
	}
	lm.syncTrafficEpoch() // a clean process reads the rewrite
	if total, gotSince := lm.ClientTotal(5); total != 5 || !gotSince.Equal(since) {
		t.Fatalf("after the older write: %d since %v, want 5 since %v", total, gotSince, since)
	}
	lm.CountClients(7)
	lm.Flush()
	if got := clientTotal(loadLifetimeMetrics(path)); got != 7 {
		t.Fatalf("saved clients = %d, want 7", got)
	}
}

func TestLifetimeClientsResetRetriesDirectorySync(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	lm := loadLifetimeMetrics(path)
	lm.CountClients(1)
	lm.Flush()
	original := lifetimeMetricsSyncDir
	t.Cleanup(func() { lifetimeMetricsSyncDir = original })
	calls := 0
	lifetimeMetricsSyncDir = func(string) error {
		calls++
		if calls == 1 {
			return errors.New("sync failed")
		}
		return nil
	}
	if err := lm.ResetClients(func() uint64 { return 1 }); err == nil {
		t.Fatal("expected sync error")
	}
	lm.Flush()
	if calls != 2 {
		t.Fatalf("sync calls=%d, want 2", calls)
	}
}

func TestReviewPeerResetDoesNotResurrectPendingClients(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lifetime.json")
	a, b := loadLifetimeMetrics(p), loadLifetimeMetrics(p)
	a.CountClients(5)
	if err := b.ResetClients(func() uint64 { return 0 }); err != nil {
		t.Fatal(err)
	}
	a.Flush()
	got := loadLifetimeMetrics(p).UniqueClients
	if got != 0 {
		t.Fatalf("pre-reset pending clients resurrected: got %d, want 0", got)
	}
}

func TestPeerResetDropsUnsampledClients(t *testing.T) {
	tracker := useClientIdentityTracker(t)
	path := filepath.Join(t.TempDir(), "lifetime.json")
	a, b := loadLifetimeMetrics(path), loadLifetimeMetrics(path)
	tracker.Observe(connect.Id{1}, time.Now())
	if err := b.ResetClients(func() uint64 { return 0 }); err != nil {
		t.Fatal(err)
	}
	a.syncTrafficEpoch()
	a.CountClients(tracker.Found())
	a.Flush()
	if got := clientTotal(loadLifetimeMetrics(path)); got != 0 {
		t.Fatalf("unsampled pre-reset clients = %d, want 0", got)
	}
}

func TestLifetimeClientsOlderGenerationPreservesPending(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	lm := loadLifetimeMetrics(path)
	tracker := useClientIdentityTracker(t)
	if err := lm.ResetClients(tracker.Reset); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000000, 0)
	for i := byte(1); i <= 5; i++ {
		tracker.Observe(connect.Id{i}, now)
	}
	lm.CountClients(tracker.Found())
	lm.Flush()
	for i := byte(6); i <= 7; i++ {
		tracker.Observe(connect.Id{i}, now)
	}
	blob, err := json.Marshal(persistedLifetimeMetrics{PQEOpens: 1, SavedAt: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0600); err != nil {
		t.Fatal(err)
	}
	lm.syncTrafficEpoch()
	if total, _ := lm.ClientTotal(tracker.Found()); total != 7 {
		t.Fatalf("total = %d, want 7", total)
	}
}

func TestLifetimeClientsOlderGenerationPreservesPendingWhenDirty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	lm := loadLifetimeMetrics(path)
	tracker := useClientIdentityTracker(t)
	if err := lm.ResetClients(tracker.Reset); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000000, 0)
	for i := byte(1); i <= 5; i++ {
		tracker.Observe(connect.Id{i}, now)
	}
	lm.CountClients(tracker.Found())
	lm.Flush()
	for i := byte(6); i <= 7; i++ {
		tracker.Observe(connect.Id{i}, now)
	}
	blob, err := json.Marshal(persistedLifetimeMetrics{PQEOpens: 1, SavedAt: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0600); err != nil {
		t.Fatal(err)
	}
	lm.Add(1, 0, 0, 0, 0, 0, 0)
	lm.syncTrafficEpoch()
	if total, _ := lm.ClientTotal(tracker.Found()); total != 7 {
		t.Fatalf("total = %d, want 7", total)
	}
}
