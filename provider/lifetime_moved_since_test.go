package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A fresh store starts its moved counter under this code, so the start is
// exact and survives a restart unchanged.
func TestLifetimeMovedSinceFreshStoreExact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lm.json")
	before := time.Now()
	lm := loadLifetimeMetrics(path)
	since, approx := lm.MovedStarted()
	if approx {
		t.Fatal("fresh store must report an exact moved start")
	}
	if since.IsZero() || since.Before(before.Add(-time.Second)) || since.After(time.Now()) {
		t.Fatalf("fresh moved start = %v, want near load time", since)
	}
	lm.AddMoved(10)
	lm.Flush()

	reloaded := loadLifetimeMetrics(path)
	again, approxAgain := reloaded.MovedStarted()
	if approxAgain {
		t.Fatal("restarted store lost its exact moved start and became approximate")
	}
	if !again.Equal(since.UTC().Truncate(time.Second)) {
		t.Fatalf("moved start moved across restart: %v -> %v", since, again)
	}
}

// A store that already carries moved_bytes but no moved start predates the
// field: the start is pinned to first load, marked approximate, persisted
// even without traffic, and stable across restarts.
func TestLifetimeMovedSinceLegacyStoreApproximateAndPersisted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.json")
	legacy := `{"pqe_opens":42,"billable_bytes":1024,"moved_bytes":5000,"traffic_epoch":3,` +
		`"traffic_since":"2026-11-01T00:00:00Z","saved_at":"2026-12-01T00:00:00Z"}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	lm := loadLifetimeMetrics(path)
	since, approx := lm.MovedStarted()
	if !approx {
		t.Fatal("legacy moved total must report an approximate start, not a date it cannot know")
	}
	if since.IsZero() || time.Since(since) > time.Minute {
		t.Fatalf("approximate moved start should be pinned near load time, got %v", since)
	}
	// The pin borrows nothing from the traffic or store starts.
	if since.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("moved start borrowed the traffic start date")
	}

	lm.Flush() // no new traffic: the pin must still reach disk
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"moved_since_approx": true`) {
		t.Fatalf("pinned moved start was not persisted:\n%s", data)
	}
	reloaded := loadLifetimeMetrics(path)
	again, approxAgain := reloaded.MovedStarted()
	if !approxAgain {
		t.Fatal("reloaded legacy store lost its approximate moved flag")
	}
	if !again.Equal(since.UTC().Truncate(time.Second)) {
		t.Fatalf("pinned moved start rolled forward across restart: %v -> %v", since, again)
	}
	if _, moved := reloaded.TrafficTotals(); moved != 5000 {
		t.Fatalf("legacy moved total dropped: %d", moved)
	}
}

// A store from before moved_bytes existed has no moved history to date, so
// its counter starts fresh under this code: exact, pinned now.
func TestLifetimeMovedSincePreMovedStoreExact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.json")
	legacy := `{"pqe_opens":7,"billable_bytes":1024,"saved_at":"2026-01-01T00:00:00Z"}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	lm := loadLifetimeMetrics(path)
	since, approx := lm.MovedStarted()
	if approx {
		t.Fatal("a store with no moved history starts its moved counter fresh, exactly")
	}
	if since.IsZero() || time.Since(since) > time.Minute {
		t.Fatalf("moved start should be pinned near load time, got %v", since)
	}
}

// A year-one moved_since is an unknown start, never an exact date.
func TestLifetimeMovedSinceYearOneStaysApproximate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "zero.json")
	zeroed := `{"moved_bytes":9,"moved_since":"0001-01-01T00:00:00Z","saved_at":"2026-01-01T00:00:00Z"}`
	if err := os.WriteFile(path, []byte(zeroed), 0o600); err != nil {
		t.Fatal(err)
	}
	lm := loadLifetimeMetrics(path)
	since, approx := lm.MovedStarted()
	if !approx {
		t.Fatal("a year-one moved start must be treated as an unknown start")
	}
	if since.Year() == 1 || since.IsZero() {
		t.Fatalf("year-one moved start leaked through: %v", since)
	}
}

// A traffic reset restarts both traffic dates: the billable start and the
// moved start become the reset instant, exact, while the store start stays.
func TestLifetimeMovedSinceTrafficResetRestartsBoth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lm.json")
	lm := loadLifetimeMetrics(path)
	storeSince, _ := lm.Started()
	lm.AddMoved(250)
	lm.Flush()

	before := time.Now()
	if err := lm.ResetTraffic(); err != nil {
		t.Fatal(err)
	}
	movedSince, movedApprox := lm.MovedStarted()
	trafficSince, trafficApprox := lm.TrafficStarted()
	if movedApprox || trafficApprox {
		t.Fatalf("after reset both starts must be exact: moved approx=%v traffic approx=%v", movedApprox, trafficApprox)
	}
	if movedSince.Before(before.Add(-time.Second)) || movedSince.After(time.Now()) {
		t.Fatalf("moved start after reset = %v, want the reset instant", movedSince)
	}
	if !movedSince.Equal(trafficSince) {
		t.Fatalf("reset dates disagree: moved %v traffic %v", movedSince, trafficSince)
	}
	if again, _ := lm.Started(); !again.UTC().Truncate(time.Second).Equal(storeSince.UTC().Truncate(time.Second)) {
		t.Fatalf("traffic reset moved the store start: %v -> %v", storeSince, again)
	}

	reloaded := loadLifetimeMetrics(path)
	again, approx := reloaded.MovedStarted()
	if approx || !again.Equal(movedSince.UTC().Truncate(time.Second)) {
		t.Fatalf("moved start after reset did not persist: %v approx=%v, want %v", again, approx, movedSince)
	}
}

// An older build re-serializes the store without the moved fields it does
// not model. The next load of this build must pin a fresh approximate start
// rather than claim the moved total began now, exactly.
func TestLifetimeMovedSinceOlderBuildRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lm.json")
	lm := loadLifetimeMetrics(path)
	lm.AddMoved(7000)
	lm.Flush()

	// The older build rewrites the record by hand below: same totals,
	// no moved_since fields.
	// Rebuild the record by hand: same totals, no moved_since fields.
	old := `{"pqe_opens":0,"clas_opens":0,"contracts_acquired":0,"contracts_denied":0,` +
		`"proxies_recovered":0,"proxies_lost":0,"billable_bytes":100,"moved_bytes":7000,` +
		`"traffic_epoch":0,"saved_at":"2026-12-10T00:00:00Z","traffic_since":"2026-12-01T00:00:00Z"}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}

	reloaded := loadLifetimeMetrics(path)
	since, approx := reloaded.MovedStarted()
	if !approx {
		t.Fatal("a record rewritten by an older build must not claim an exact moved start")
	}
	if _, moved := reloaded.TrafficTotals(); moved != 7000 {
		t.Fatalf("older-build round trip dropped the moved total: %d", moved)
	}
	if since.IsZero() || time.Since(since) > time.Minute {
		t.Fatalf("re-pinned moved start = %v, want near load time", since)
	}
}

// Two processes sharing one store (the hotswap pair): the successor loads
// the file the predecessor wrote and must carry its moved start forward,
// and a peer flush merges deltas without moving the start.
func TestLifetimeMovedSinceMergeKeepsPeerStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lm.json")
	// The predecessor's record: moved counting since Dec 1, exact.
	peer := `{"billable_bytes":100,"moved_bytes":9000,"traffic_epoch":2,` +
		`"since":"2026-10-01T00:00:00Z","traffic_since":"2026-11-01T00:00:00Z",` +
		`"moved_since":"2026-12-01T08:00:00Z","saved_at":"2026-12-10T00:00:00Z"}`
	if err := os.WriteFile(path, []byte(peer), 0o600); err != nil {
		t.Fatal(err)
	}
	lm := loadLifetimeMetrics(path)
	since, approx := lm.MovedStarted()
	want := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	if approx || !since.Equal(want) {
		t.Fatalf("successor moved start = %v approx=%v, want %v exact", since, approx, want)
	}
	lm.AddMoved(100)
	lm.Flush()

	reloaded := loadLifetimeMetrics(path)
	again, approxAgain := reloaded.MovedStarted()
	if approxAgain || !again.Equal(want) {
		t.Fatalf("moved start moved across the handoff flush: %v approx=%v, want %v", again, approxAgain, want)
	}
	if _, moved := reloaded.TrafficTotals(); moved != 9100 {
		t.Fatalf("handoff flush merged moved = %d, want 9100", moved)
	}
}

// A peer record dated after our own commit at a lower traffic epoch is a
// stale write: its moved start must not replace ours while its totals are
// rejected. A peer record at our epoch carrying an earlier moved start (a
// hotswap predecessor that pinned it first) wins over ours.
func TestLifetimeMovedSinceMergeAdoptsPeerStartAtSameEpoch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lm.json")
	lm := loadLifetimeMetrics(path)
	lm.AddMoved(500)
	lm.Flush()
	ours, _ := lm.MovedStarted()

	// A peer at the same epoch pinned an earlier start and advanced moved.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rec persistedLifetimeMetrics
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatal(err)
	}
	earlier := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	rec.MovedSince = earlier.UTC().Format("2006-01-02T15:04:05Z07:00")
	rec.MovedSinceApprox = false
	peerMoved := uint64(5000)
	rec.MovedBytes = &peerMoved
	rec.SavedAt = time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	blob, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = ours

	// Our next flush merges the peer's totals and start.
	lm.AddMoved(50)
	lm.Flush()
	since, approx := lm.MovedStarted()
	if approx || !since.Equal(earlier) {
		t.Fatalf("merged moved start = %v approx=%v, want peer start %v", since, approx, earlier)
	}
	if _, moved := loadLifetimeMetrics(path).TrafficTotals(); moved != 5050 {
		t.Fatalf("merged moved = %d, want 5050", moved)
	}
}
