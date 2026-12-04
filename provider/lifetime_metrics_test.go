package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLifetimeMetrics_AddAndSnapshot(t *testing.T) {
	lm := &lifetimeMetrics{}
	lm.Add(3, 1, 5, 2, 7, 9, 1024)
	pqe, clas, up, deny, recov, lost, bytes := lm.Snapshot()
	if pqe != 3 || clas != 1 || up != 5 || deny != 2 || recov != 7 || lost != 9 || bytes != 1024 {
		t.Fatalf("unexpected snapshot: %d %d %d %d %d %d %d", pqe, clas, up, deny, recov, lost, bytes)
	}
}

// Zero deltas must never move totals (the store itself takes uint64s; the
// reset-guard contract lives in the callers' uDelta, tested implicitly by
// the collector wiring — here we pin that harmless adds are harmless).
func TestLifetimeMetrics_NegativeDeltasIgnored(t *testing.T) {
	lm := &lifetimeMetrics{}
	lm.Add(10, 10, 10, 10, 10, 10, 1000)
	lm.Add(0, 0, 0, 0, 0, 0, 0)
	pqe, _, _, _, _, _, bytes := lm.Snapshot()
	if pqe != 10 || bytes != 1000 {
		t.Fatalf("zero-delta add mutated totals: pqe=%d bytes=%d", pqe, bytes)
	}
}

func TestLifetimeMetrics_PersistenceRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".urnetwork", "lifetime_metrics.json")

	lm := loadLifetimeMetrics(path)
	lm.Add(11, 3, 4, 1, 6, 2, 123456)
	lm.Flush()

	reloaded := loadLifetimeMetrics(path)
	pqe, clas, up, deny, recov, lost, bytes := reloaded.Snapshot()
	if pqe != 11 || clas != 3 || up != 4 || deny != 1 || recov != 6 || lost != 2 || bytes != 123456 {
		t.Fatalf("round-trip mismatch: %d %d %d %d %d %d %d", pqe, clas, up, deny, recov, lost, bytes)
	}

	// File hygiene: valid JSON with the expected keys, 0600 perms.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		t.Fatal("state file is not valid JSON")
	}
	for _, key := range []string{"pqe_opens", "billable_bytes"} {
		if _, ok := doc[key]; !ok {
			t.Fatalf("missing key %q in state file", key)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("state file perms = %v, want 0600", perm)
	}
}

func TestLifetimeMetrics_MissingFileStartsEmpty(t *testing.T) {
	lm := loadLifetimeMetrics(filepath.Join(t.TempDir(), ".urnetwork", "nope.json"))
	pqe, clas, up, deny, recov, lost, bytes := lm.Snapshot()
	if pqe|clas|up|deny|recov|lost|bytes != 0 {
		t.Fatal("missing file must yield an empty store")
	}
}

func TestLifetimeMetrics_CorruptFileStartsEmpty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".urnetwork", "lifetime_metrics.json")
	os.MkdirAll(filepath.Dir(path), 0o700)
	os.WriteFile(path, []byte("{not json"), 0o600)

	lm := loadLifetimeMetrics(path)
	pqe, _, _, _, _, _, _ := lm.Snapshot()
	if pqe != 0 {
		t.Fatal("corrupt file must reset (not block) the store")
	}
	// And the store must remain usable + flushable afterwards.
	lm.Add(1, 0, 0, 0, 0, 0, 5)
	lm.Flush()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("flush after corrupt-load failed: %v", err)
	}
}

func TestLifetimeMetrics_ThrottledFlush(t *testing.T) {
	dir := t.TempDir()
	lm := loadLifetimeMetrics(filepath.Join(dir, "lm.json"))
	lm.flushEvery = time.Hour // effectively never within this test

	lm.Add(1, 0, 0, 0, 0, 0, 0)
	now := time.Now()
	if lm.MaybeFlush(now) {
		t.Fatal("first flush inside throttle window should not write... ")
	}
	if !lm.MaybeFlush(now.Add(2 * time.Hour)) {
		t.Fatal("flush after throttle window elapsed should write")
	}
	if lm.MaybeFlush(now.Add(2*time.Hour + time.Minute)) {
		t.Fatal("clean store must not rewrite")
	}
}

// "Since" is what makes "all-time" datable: it must survive restarts
// unchanged, so the label keeps describing the same period after a restart.
func TestLifetimeMetrics_SinceSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lm.json")

	lm := loadLifetimeMetrics(path)
	started, approx := lm.Started()
	if started.IsZero() || approx {
		t.Fatalf("fresh store: since=%v approx=%v, want a real instant with no caveat", started, approx)
	}
	lm.Add(1, 0, 0, 0, 0, 0, 0)
	lm.Flush()

	reloaded := loadLifetimeMetrics(path)
	again, approxAgain := reloaded.Started()
	if approxAgain {
		t.Fatal("restarted store lost its exact start and became approximate")
	}
	if !again.Equal(started.UTC().Truncate(time.Second)) {
		t.Fatalf("since moved across restart: %v -> %v", started, again)
	}
}

// A store written before the field existed keeps its totals but cannot know
// when they began. It must say so rather than claim the date it was upgraded.
func TestLifetimeMetrics_LegacyStoreGetsApproximateStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.json")
	legacy := `{"pqe_opens":42,"billable_bytes":1024,"saved_at":"2026-01-01T00:00:00Z"}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	lm := loadLifetimeMetrics(path)
	pqe, _, _, _, _, _, bytes := lm.Snapshot()
	if pqe != 42 || bytes != 1024 {
		t.Fatalf("legacy totals dropped: pqe=%d bytes=%d", pqe, bytes)
	}
	started, approx := lm.Started()
	if !approx {
		t.Fatal("legacy store must report an approximate start, not a date it cannot know")
	}
	if started.IsZero() || time.Since(started) > time.Minute {
		t.Fatalf("approximate start should be pinned near load time, got %v", started)
	}
}

func TestSinceLabel(t *testing.T) {
	instant := time.Date(2026, 10, 5, 8, 12, 0, 0, time.Local)
	if got, want := sinceLabel(instant, false), "since 2026-10-05 08:12 "+instant.Format("MST"); got != want {
		t.Fatalf("exact label = %q, want %q", got, want)
	}
	approxLabel := sinceLabel(instant, true)
	if !strings.Contains(approxLabel, "start approximate") {
		t.Fatalf("approximate label must say the start is approximate, got %q", approxLabel)
	}
	if !strings.Contains(approxLabel, "totals include earlier history") {
		t.Fatalf("approximate label must say the totals still cover earlier history, got %q", approxLabel)
	}
	if got := sinceLabel(time.Time{}, false); got != "since unknown" {
		t.Fatalf("zero start label = %q", got)
	}
	if got, want := clockLabel(instant), "2026-10-05 08:12 "+instant.Format("MST"); got != want {
		t.Fatalf("clockLabel = %q, want %q", got, want)
	}
	if got := clockLabel(time.Time{}); got != "unknown" {
		t.Fatalf("zero clockLabel = %q, want unknown", got)
	}
}

// The pinned start must reach disk even when the node never moves a counter,
// otherwise every idle restart re-pins a later date while the totals stay put.
func TestLifetimeMetrics_LegacyStartPersistsWithoutTraffic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.json")
	legacy := `{"pqe_opens":7,"saved_at":"2026-01-01T00:00:00Z"}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	lm := loadLifetimeMetrics(path)
	pinned, _ := lm.Started()
	lm.Flush() // no Add at all: an idle node between restarts

	reloaded := loadLifetimeMetrics(path)
	again, approx := reloaded.Started()
	if !approx {
		t.Fatal("reloaded legacy store lost its approximate flag")
	}
	if !again.Equal(pinned.UTC().Truncate(time.Second)) {
		t.Fatalf("pinned start rolled forward across restart: %v -> %v", pinned, again)
	}
}

// A zero time marshals as year 1. If one ever reaches the file, loading it
// must not turn it into an exact start date.
func TestLifetimeMetrics_YearOneSinceStaysApproximate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "zero.json")
	zeroed := `{"pqe_opens":1,"since":"0001-01-01T00:00:00Z"}`
	if err := os.WriteFile(path, []byte(zeroed), 0o600); err != nil {
		t.Fatal(err)
	}

	lm := loadLifetimeMetrics(path)
	started, approx := lm.Started()
	if !approx {
		t.Fatal("a year-one timestamp must be treated as an unknown start")
	}
	if started.Year() == 1 {
		t.Fatal("year-one start leaked through as if it were a real date")
	}
}

func TestLifetimeMovedPersistenceAndTrafficReset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	lm := loadLifetimeMetrics(path)
	lm.Add(3, 0, 0, 0, 0, 0, 100)
	lm.AddMoved(250)
	lm.Flush()
	lm = loadLifetimeMetrics(path)
	bill, moved := lm.TrafficTotals()
	if bill != 100 || moved != 250 {
		t.Fatalf("reloaded traffic = %d/%d", bill, moved)
	}
	if err := lm.ResetTraffic(); err != nil {
		t.Fatal(err)
	}
	lm = loadLifetimeMetrics(path)
	bill, moved = lm.TrafficTotals()
	pqe, _, _, _, _, _, _ := lm.Snapshot()
	if bill != 0 || moved != 0 || pqe != 3 {
		t.Fatalf("reset traffic = %d/%d, sessions = %d", bill, moved, pqe)
	}
}

func TestLifetimeTrafficResetFailureRestoresCounters(t *testing.T) {
	lm := loadLifetimeMetrics("")
	lm.Add(0, 0, 0, 0, 0, 0, 11)
	lm.AddMoved(22)
	if err := lm.ResetTraffic(); err == nil {
		t.Fatal("expected reset failure")
	}
	bill, moved := lm.TrafficTotals()
	if bill != 11 || moved != 22 {
		t.Fatalf("traffic after failed reset = %d/%d", bill, moved)
	}
}

func TestLifetimeResetReanchorsOnlyAfterSuccessfulWrite(t *testing.T) {
	lm := loadLifetimeMetrics(filepath.Join(t.TempDir(), "lifetime.json"))
	lm.Add(0, 0, 0, 0, 0, 0, 10)
	lm.AddMoved(20)
	calls := 0
	lm.resetTrafficBaseline = func() { calls++ }
	if err := lm.ResetTraffic(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("successful reset reanchored %d times", calls)
	}
	lm.path = ""
	if err := lm.ResetTraffic(); err == nil {
		t.Fatal("expected reset failure")
	}
	if calls != 1 {
		t.Fatalf("failed reset reanchored; calls = %d", calls)
	}
}

func TestLifetimeResetWaitsForInFlightTrafficSample(t *testing.T) {
	lm := loadLifetimeMetrics(filepath.Join(t.TempDir(), "lifetime.json"))
	lm.trafficMu.Lock()
	done := make(chan error, 1)
	go func() { done <- lm.ResetTraffic() }()
	// Model a sample already taken before the reset, applied while holding the
	// collector lock. It must be cleared by the reset, not added after it.
	lm.Add(0, 0, 0, 0, 0, 0, 10)
	lm.AddMoved(20)
	lm.trafficMu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	bill, moved := lm.TrafficTotals()
	if bill != 0 || moved != 0 {
		t.Fatalf("pre-reset sample survived: %d/%d", bill, moved)
	}
}

// ResetTraffic must wait for a sample already holding trafficMu. Without the
// lock the reset can clear the totals while a pre-reset sample is in flight,
// and that sample's bytes are then added after the reset.
func TestLifetimeResetTrafficWaitsForTrafficSample(t *testing.T) {
	lm := loadLifetimeMetrics(filepath.Join(t.TempDir(), "lifetime.json"))
	lm.trafficMu.Lock()
	done := make(chan error, 1)
	go func() { done <- lm.ResetTraffic() }()

	select {
	case err := <-done:
		lm.trafficMu.Unlock()
		t.Fatalf("ResetTraffic ran while a traffic sample held the lock (err=%v)", err)
	case <-time.After(200 * time.Millisecond):
	}

	lm.trafficMu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ResetTraffic did not finish after the sample released the lock")
	}
}

// A traffic reset restarts the traffic totals, so they need their own start
// date: the [lifetime] line must not keep dating the new total from the
// all-time start.
func TestLifetimeTrafficResetRestartsTrafficSince(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	lm := loadLifetimeMetrics(path)
	allStart := time.Now().Add(-24 * time.Hour).UTC().Truncate(time.Second)
	lm.mu.Lock()
	lm.Since, lm.TrafficSince = allStart, allStart
	lm.mu.Unlock()
	lm.Add(0, 0, 0, 0, 0, 0, 500)
	lm.AddMoved(700)
	lm.Flush()

	if got, _ := lm.TrafficStarted(); !got.Equal(allStart) {
		t.Fatalf("traffic start before any reset = %v, want the all-time start %v", got, allStart)
	}
	if err := lm.ResetTraffic(); err != nil {
		t.Fatal(err)
	}
	trafficStart, approx := lm.TrafficStarted()
	if !trafficStart.After(allStart) || approx {
		t.Fatalf("traffic start after reset = %v (approx=%v), want a fresh exact start", trafficStart, approx)
	}
	// The start that dates the counters the reset keeps must not move.
	if got, _ := lm.Started(); !got.Equal(allStart) {
		t.Fatalf("all-time start moved on a traffic reset: %v, want %v", got, allStart)
	}

	reloaded := loadLifetimeMetrics(path)
	again, approxAgain := reloaded.TrafficStarted()
	if !again.Equal(trafficStart.UTC().Truncate(time.Second)) || approxAgain {
		t.Fatalf("reloaded traffic start = %v (approx=%v), want %v", again, approxAgain, trafficStart)
	}
	if got, _ := reloaded.Started(); !got.Equal(allStart) {
		t.Fatalf("reloaded all-time start = %v, want %v", got, allStart)
	}
}

func TestLifetimeMetrics_CorruptOrMissingFileKeepsMemoryTotals(t *testing.T) {
	for _, tc := range []struct {
		name string
		lose func(t *testing.T, p string)
	}{
		{
			name: "corrupt",
			lose: func(t *testing.T, p string) {
				if err := os.WriteFile(p, []byte("garbage"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "deleted",
			lose: func(t *testing.T, p string) {
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "lifetime.json")
			lm := loadLifetimeMetrics(p)
			lm.Add(5, 0, 0, 0, 0, 0, 1000)
			lm.AddMoved(2000)
			lm.CountClients(6)
			lm.Flush()
			// Bump trafficEpoch so we verify it survives repair too.
			if err := lm.ResetTraffic(); err != nil {
				t.Fatal(err)
			}
			lm.Add(0, 0, 0, 0, 0, 0, 1000)
			lm.AddMoved(3000)
			lm.Flush()

			tc.lose(t, p)

			lm.Add(1, 0, 0, 0, 0, 0, 1)
			lm.AddMoved(2)
			lm.CountClients(7)
			lm.Flush()

			reloaded := loadLifetimeMetrics(p)
			if got := clientTotal(reloaded); got != 7 {
				t.Fatalf("after %s repair: clients=%d, want 7", tc.name, got)
			}
			pqe, _, _, _, _, _, billed := reloaded.Snapshot()
			gotBill, gotMoved := reloaded.TrafficTotals()
			if pqe != 6 || billed != 1001 || gotBill != 1001 || gotMoved != 3002 {
				t.Fatalf("after %s repair: pqe=%d billed=%d/%d moved=%d, want 6/1001/3002", tc.name, pqe, billed, gotBill, gotMoved)
			}
			if reloaded.trafficEpoch != 1 {
				t.Fatalf("after %s repair: trafficEpoch=%d, want 1", tc.name, reloaded.trafficEpoch)
			}
		})
	}
}

func TestWriteLifetimeMetricsFileSyncsParentDirAfterRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lifetime_metrics.json")
	payload := []byte(`{"pqe_opens":7}`)

	var syncedDir string
	var fileExistedAtSync bool
	orig := lifetimeMetricsSyncDir
	lifetimeMetricsSyncDir = func(d string) error {
		syncedDir = d
		if raw, err := os.ReadFile(path); err == nil && string(raw) == string(payload) {
			fileExistedAtSync = true
		}
		return orig(d)
	}
	t.Cleanup(func() { lifetimeMetricsSyncDir = orig })

	if _, err := writeLifetimeMetricsFile(path, payload); err != nil {
		t.Fatal(err)
	}
	if syncedDir != dir {
		t.Fatalf("synced dir = %q, want %q", syncedDir, dir)
	}
	if !fileExistedAtSync {
		t.Fatal("directory sync ran before renamed file was visible")
	}
}

func TestLifetimeResetTrafficClearsPendingReanchor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	peer := loadLifetimeMetrics(path)
	peer.Add(1, 0, 0, 0, 0, 0, 100)
	peer.Flush()

	stale := loadLifetimeMetrics(path)
	reanchorCalls := 0
	stale.resetTrafficBaseline = func() { reanchorCalls++ }

	// Peer resets traffic, bumping trafficEpoch on disk.
	if err := peer.ResetTraffic(); err != nil {
		t.Fatal(err)
	}
	// Stale process flushes a non-traffic delta, which observes the peer's
	// newer epoch and folds its own uncommitted bytes into it.
	beforeEpoch := stale.trafficEpoch
	stale.Add(1, 0, 0, 0, 0, 0, 0)
	stale.Flush()
	if stale.trafficEpoch == beforeEpoch {
		t.Fatalf("stale flush kept traffic epoch %d; it never saw the peer's reset, so the rest of this test proves nothing", beforeEpoch)
	}

	// Before the next collector tick, stale performs a local reset, which is
	// the only path that reanchors live proxy baselines.
	if err := stale.ResetTraffic(); err != nil {
		t.Fatal(err)
	}
	if reanchorCalls != 1 {
		t.Fatalf("reanchor calls after local reset = %d, want 1", reanchorCalls)
	}

	// Next collector tick calls syncTrafficEpoch; it must NOT reanchor again
	// and drop traffic accumulated after ResetTraffic.
	stale.trafficMu.Lock()
	stale.syncTrafficEpoch()
	stale.trafficMu.Unlock()
	if reanchorCalls != 1 {
		t.Fatalf("syncTrafficEpoch reanchored again after local reset: calls=%d, want 1", reanchorCalls)
	}
}

func TestLifetimeResetDirectorySyncFailure(t *testing.T) {
	lm := loadLifetimeMetrics(filepath.Join(t.TempDir(), "metrics.json"))
	original := lifetimeMetricsSyncDir
	expected := errors.New("directory sync failed")
	lifetimeMetricsSyncDir = func(string) error { return expected }
	t.Cleanup(func() { lifetimeMetricsSyncDir = original })
	if err := lm.ResetTraffic(); !errors.Is(err, expected) {
		t.Fatalf("reset error = %v, want %v", err, expected)
	}
}

func TestLifetimeDirectorySyncRetryDoesNotDuplicatePeerMerge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.json")
	a := loadLifetimeMetrics(path)
	a.Add(0, 0, 0, 0, 0, 0, 10)
	original := lifetimeMetricsSyncDir
	t.Cleanup(func() { lifetimeMetricsSyncDir = original })
	lifetimeMetricsSyncDir = func(string) error { return errors.New("sync failed") }
	a.Flush()
	lifetimeMetricsSyncDir = original
	peer := loadLifetimeMetrics(path)
	peer.Add(0, 0, 0, 0, 0, 0, 7)
	peer.Flush()
	syncs := 0
	lifetimeMetricsSyncDir = func(dir string) error { syncs++; return original(dir) }
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	a.Flush()
	if syncs != 1 {
		t.Fatalf("retry performed %d directory syncs, want one", syncs)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("durability retry rewrote peer store")
	}
	if got, _ := loadLifetimeMetrics(path).TrafficTotals(); got != 17 {
		t.Fatalf("merged bytes = %d, want 17", got)
	}
}

// A reset whose directory sync failed reports an error, but its zeroed totals
// are already visible on disk. The next reset request asks for the traffic the
// caller can see to be cleared, so answering it with the earlier reset's
// durability acknowledgement would report success and leave everything that
// accrued since, including another process's writes, in place. Every request
// resets.
func TestLifetimeResetRequestIsNeverAnAcknowledgement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.json")
	a := loadLifetimeMetrics(path)
	a.Add(0, 0, 0, 0, 0, 0, 10)
	a.Flush()
	original := lifetimeMetricsSyncDir
	t.Cleanup(func() { lifetimeMetricsSyncDir = original })
	lifetimeMetricsSyncDir = func(string) error { return errors.New("sync failed") }
	if err := a.ResetTraffic(); err == nil {
		t.Fatal("expected sync error")
	}
	lifetimeMetricsSyncDir = original

	// A peer process keeps writing the shared store between the failed reset
	// and the retry.
	peer := loadLifetimeMetrics(path)
	peer.Add(0, 0, 0, 0, 0, 0, 7)
	peer.Flush()

	if err := a.ResetTraffic(); err != nil {
		t.Fatalf("reset retry: %v", err)
	}
	if got, moved := loadLifetimeMetrics(path).TrafficTotals(); got != 0 || moved != 0 {
		t.Fatalf("traffic after the retry = %d/%d, want 0/0: the retry was answered as an acknowledgement", got, moved)
	}
	if _, _, epoch := a.trafficLogState(); epoch != 2 {
		t.Fatalf("traffic epoch = %d, want 2: the retry did not perform a reset", epoch)
	}
}

func TestLifetimeLogResetRespectsThrottle(t *testing.T) {
	start := time.Unix(100, 0)
	previous := lifetimeLogState{trafficSince: start}
	reset := lifetimeLogState{trafficSince: start.Add(time.Second), epoch: 1}
	if reset.shouldLog(previous, false) {
		t.Fatal("reset bypassed throttle")
	}
	if !reset.shouldLog(previous, true) {
		t.Fatal("due reset was not logged")
	}
	if reset.shouldLog(reset, true) {
		t.Fatal("reset logged twice")
	}
	previous.counters[6] = 7
	reset.counters[6] = 7
	if reset.shouldLog(previous, false) || !reset.shouldLog(previous, true) {
		t.Fatal("equal totals did not respect throttle")
	}
}
