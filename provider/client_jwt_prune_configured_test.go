package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/urnetwork/connect"
)

var pruneTestNow = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

func pruneTestStore(t *testing.T, entries map[string]clientJWTEntry) (*clientJWTStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store.json")
	seed := newClientJWTStore(path)
	seed.clock = func() time.Time { return pruneTestNow }
	for k, e := range entries {
		if err := seed.Put(k, e); err != nil {
			t.Fatal(err)
		}
	}
	s := newClientJWTStore(path)
	s.clock = func() time.Time { return pruneTestNow }
	s.pruneClock = s.clock
	return s, path
}

func captureImportant(t *testing.T) *[]string {
	t.Helper()
	var lines []string
	importantLogHook = func(line string) { lines = append(lines, line) }
	t.Cleanup(func() { importantLogHook = nil })
	return &lines
}

// A configured proxy keeps its identity however old, through load and flush.
func TestJWTStoreConfiguredOldEntrySurvivesLoadAndFlush(t *testing.T) {
	old := pruneTestNow.Add(-200 * 24 * time.Hour)
	s, path := pruneTestStore(t, map[string]clientJWTEntry{
		"configured": {ByClientJWT: "a", ClientID: "c1", MintedAt: old},
		"gone":       {ByClientJWT: "b", ClientID: "c2", MintedAt: old},
	})
	s.SetConfigured([]string{"configured"})
	lines := captureImportant(t)

	if _, ok := s.Get("configured"); !ok {
		t.Fatal("old configured entry pruned at load")
	}
	if _, ok := s.Get("gone"); ok {
		t.Fatal("old unconfigured entry survived load")
	}
	if len(*lines) != 1 || !strings.Contains((*lines)[0], "1 pruned") {
		t.Fatalf("load must log the pruned count with the important log, got %v", *lines)
	}

	*lines = nil
	if err := s.Put("other", clientJWTEntry{ByClientJWT: "c", ClientID: "c3", MintedAt: pruneTestNow}); err != nil {
		t.Fatal(err)
	}
	reloaded := newClientJWTStore(path)
	if _, ok := reloaded.Get("configured"); !ok {
		t.Fatal("old configured entry dropped by a flush of another key")
	}
}

// With the configured set unknown nothing is pruned.
func TestJWTStoreUnknownConfiguredSetPrunesNothing(t *testing.T) {
	old := pruneTestNow.Add(-400 * 24 * time.Hour)
	s, _ := pruneTestStore(t, map[string]clientJWTEntry{
		"a": {ByClientJWT: "a", ClientID: "c1", MintedAt: old},
		"b": {ByClientJWT: "b", ClientID: "c2", MintedAt: old},
	})
	if s.Count() != 2 {
		t.Fatalf("count=%d, want 2: nothing may be pruned before the configured set is known", s.Count())
	}
	if err := s.Put("c", clientJWTEntry{ClientID: "c3", MintedAt: pruneTestNow}); err != nil {
		t.Fatal(err)
	}
	if s.Count() != 3 {
		t.Fatalf("count=%d after flush, want 3", s.Count())
	}
}

// An unconfigured entry lives 90 days after its last use or mint, not 30.
func TestJWTStoreUnconfiguredPrunedAfter90DaysNotBefore(t *testing.T) {
	day := 24 * time.Hour
	entries := map[string]clientJWTEntry{
		"d89":  {ClientID: "c1", MintedAt: pruneTestNow.Add(-89 * day)},
		"d91":  {ClientID: "c2", MintedAt: pruneTestNow.Add(-91 * day)},
		"used": {ClientID: "c3", MintedAt: pruneTestNow.Add(-300 * day), LastUsedAt: pruneTestNow.Add(-10 * day)},
	}
	s, _ := pruneTestStore(t, entries)
	s.SetConfigured([]string{})
	captureImportant(t)
	if _, ok := s.Get("d89"); !ok {
		t.Error("entry of 89 days pruned, want kept")
	}
	if _, ok := s.Get("used"); !ok {
		t.Error("entry used 10 days ago pruned, want kept")
	}
	if _, ok := s.Get("d91"); ok {
		t.Error("entry of 91 days kept, want pruned")
	}
}

func TestJWTStoreFlushLogsPrunedCount(t *testing.T) {
	old := pruneTestNow.Add(-100 * 24 * time.Hour)
	s, _ := pruneTestStore(t, map[string]clientJWTEntry{
		"x": {ClientID: "c1", MintedAt: old},
		"y": {ClientID: "c2", MintedAt: old},
	})
	// load first with the set unknown, then learn it, then flush
	if s.Count() != 2 {
		t.Fatal("setup")
	}
	s.SetConfigured([]string{})
	lines := captureImportant(t)
	if err := s.Put("z", clientJWTEntry{ClientID: "c3", MintedAt: pruneTestNow}); err != nil {
		t.Fatal(err)
	}
	if len(*lines) != 1 || !strings.Contains((*lines)[0], "pruned 2 stored identities") {
		t.Fatalf("flush must log the pruned count, got %v", *lines)
	}
	if s.Count() != 1 {
		t.Fatalf("count=%d, want 1", s.Count())
	}
}

// The direct identity is never pruned.
func TestJWTStoreDirectNeverPruned(t *testing.T) {
	s, _ := pruneTestStore(t, map[string]clientJWTEntry{
		"direct": {ClientID: "c1", MintedAt: pruneTestNow.Add(-500 * 24 * time.Hour)},
	})
	s.SetConfigured([]string{})
	if _, ok := s.Get("direct"); !ok {
		t.Fatal("direct entry pruned")
	}
}

// Touch is throttled, in memory, and persisted by the next flush.
func TestJWTStoreTouchThrottledAndPersistedByNextFlush(t *testing.T) {
	s, path := pruneTestStore(t, map[string]clientJWTEntry{
		"p": {ClientID: "c1", MintedAt: pruneTestNow.Add(-60 * 24 * time.Hour)},
	})
	if !s.Touch("p") {
		t.Fatal("first touch must stamp")
	}
	if s.Touch("p") {
		t.Fatal("second touch inside the interval must not stamp")
	}
	if s.Touch("missing") {
		t.Fatal("touch of a missing key must not stamp")
	}
	if err := s.Put("q", clientJWTEntry{ClientID: "c2", MintedAt: pruneTestNow}); err != nil {
		t.Fatal(err)
	}
	got, _ := newClientJWTStore(path).Get("p")
	if !got.LastUsedAt.Equal(pruneTestNow) {
		t.Fatalf("last_used_at=%v not persisted by the next flush", got.LastUsedAt)
	}
}

// An old configured entry with an expired token is renewed with the same
// client_id, and the warm start schedules it as renewable instead of dialing
// with the expired token.
func TestProvideAuthRenewsOldConfiguredEntryWithSameClientID(t *testing.T) {
	home, restoreHome := withHome(t)
	defer restoreHome()
	writeAccountJWT(t, home, map[string]interface{}{
		"client_id":  testClientId,
		"network_id": "net-1",
	})
	path := filepath.Join(t.TempDir(), "store.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	restoreStore := withGlobalStore(t, path)
	defer restoreStore()

	const key = "198.51.100.7:1080"
	expiredJwt := createFakeJWTWithClaims(map[string]interface{}{
		"client_id": testClientId,
		"exp":       float64(time.Now().Add(-100 * 24 * time.Hour).Unix()),
	})
	_ = globalClientJWTStore.Put(key, clientJWTEntry{
		ByClientJWT: expiredJwt,
		ClientID:    testClientId,
		NetworkID:   "net-1",
		MintedAt:    time.Now().Add(-130 * 24 * time.Hour),
	})
	// the process restarts: a fresh store loads the file, then learns the set
	globalClientJWTStore = newClientJWTStore(path)
	globalClientJWTStore.SetConfigured([]string{key})
	// an unrelated flush must not remove the old configured entry either
	if err := globalClientJWTStore.Put("other", clientJWTEntry{ClientID: "c9", MintedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("URNETWORK_HOT_RESTART", "1")
	if tier := evaluateProxyWarmth(key, "net-1"); tier != WarmthRenewable {
		t.Fatalf("warmth=%v, want renewable (staggered launch, no dial with the expired token)", tier)
	}

	renewedJwt := createFakeJWTWithClaims(map[string]interface{}{
		"client_id": testClientId,
		"exp":       float64(time.Now().Add(time.Hour).Unix()),
	})
	calls := 0
	origFn := renewClientJWTFn
	defer func() { renewClientJWTFn = origFn }()
	renewClientJWTFn = func(_ context.Context, _, _ string, clientId connect.Id, _ string, _ *connect.ClientStrategy) (string, error) {
		calls++
		if clientId.String() != testClientId {
			t.Errorf("renewal called with clientId=%q, want %q", clientId.String(), testClientId)
		}
		return renewedJwt, nil
	}
	byJwt, id, reused, err := provideAuth(nil, nil, "", docopt.Opts{}, "node", key)
	if err != nil {
		t.Fatalf("provideAuth err = %v", err)
	}
	if calls != 1 || !reused || id.String() != testClientId || byJwt != renewedJwt {
		t.Fatalf("calls=%d reused=%v id=%s: want one renewal keeping client_id %s", calls, reused, id, testClientId)
	}
}
