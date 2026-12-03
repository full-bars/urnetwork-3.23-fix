package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/durablesync"
)

// pr1097RewriteLifetimeDoc edits the store file in place, dropping the named
// keys and setting the given ones, so a test can present the file another
// writer would produce without going through this process's struct.
func pr1097RewriteLifetimeDoc(t *testing.T, path string, drop []string, set map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, key := range drop {
		delete(doc, key)
	}
	for key, value := range set {
		doc[key] = value
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
}

func pr1097ReadLifetimeDoc(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// The traffic fields arrived after the store was already deployed. During a
// handoff the old parent's drain flush re-serializes the struct it models,
// dropping both keys from a file the successor already wrote. The successor
// must read the absence as "unknown" and keep its committed total and epoch;
// a present zero is still a real reset and must clear them.
func TestLifetimeLegacyRecordWithoutTrafficFieldsKeepsHandoffTotals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	lm := loadLifetimeMetrics(path)
	lm.mu.Lock()
	lm.trafficEpoch = 3
	lm.mu.Unlock()
	lm.Add(0, 0, 0, 0, 0, 0, 100)
	lm.AddMoved(5000)
	lm.Flush()

	pr1097RewriteLifetimeDoc(t, path, []string{"moved_bytes", "traffic_epoch"}, nil)
	lm.AddMoved(1)
	lm.Flush()

	doc := pr1097ReadLifetimeDoc(t, path)
	if got := doc["moved_bytes"]; got != float64(5001) {
		t.Fatalf("moved_bytes = %v, want the committed total plus the delta 5001", got)
	}
	if got := doc["traffic_epoch"]; got != float64(3) {
		t.Fatalf("traffic_epoch = %v, want the handed-off epoch 3", got)
	}

	// A record that carries the fields is authoritative, even at zero.
	pr1097RewriteLifetimeDoc(t, path, nil, map[string]any{"moved_bytes": 0, "traffic_epoch": 0})
	lm.AddMoved(1)
	lm.Flush()
	doc = pr1097ReadLifetimeDoc(t, path)
	if got := doc["moved_bytes"]; got != float64(1) {
		t.Fatalf("moved_bytes with a present zero = %v, want the new delta 1", got)
	}
	if got := doc["traffic_epoch"]; got != float64(0) {
		t.Fatalf("traffic_epoch with a present zero = %v, want 0", got)
	}
}

// A reset whose directory sync failed stays pending until a retry lands. Once
// it lands, the next reset must run a real reset: otherwise it is taken for the
// acknowledgement of the older one and reports success with the totals
// untouched and the epoch unchanged.
func TestLifetimeTrafficResetAfterDirectorySyncRetryRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	lm := loadLifetimeMetrics(path)
	baselineCalls := 0
	lm.resetTrafficBaseline = func() { baselineCalls++ }
	lm.Add(0, 0, 0, 0, 0, 0, 100)
	lm.AddMoved(200)

	original := lifetimeMetricsSyncDir
	lifetimeMetricsSyncDir = func(string) error { return errors.New("directory sync failed") }
	t.Cleanup(func() { lifetimeMetricsSyncDir = original })
	if err := lm.ResetTraffic(); err == nil {
		t.Fatal("reset with a failed directory sync returned no error")
	}
	lifetimeMetricsSyncDir = original
	if baselineCalls != 1 {
		t.Fatalf("reanchor calls after the reset = %d, want 1", baselineCalls)
	}

	// Traffic after the published reset. Its flush finishes the durability
	// step the reset left pending.
	lm.Add(0, 0, 0, 0, 0, 0, 500)
	lm.AddMoved(600)
	if !lm.MaybeFlush(time.Now().Add(time.Hour)) {
		t.Fatal("flush after the pending reset did not write")
	}
	if err := lm.ResetTraffic(); err != nil {
		t.Fatalf("second reset: %v", err)
	}
	billable, moved := lm.TrafficTotals()
	if billable != 0 || moved != 0 {
		t.Fatalf("traffic after the second reset = %d/%d, want 0/0", billable, moved)
	}
	_, _, epoch := lm.trafficLogState()
	if epoch != 2 {
		t.Fatalf("traffic epoch = %d, want 2 (the failed reset's and the new one)", epoch)
	}
	if baselineCalls != 2 {
		t.Fatalf("reanchor calls = %d, want 2: the second reset did not run", baselineCalls)
	}
}

// json.Unmarshal accepts a null document and leaves a zero struct, which the
// store would then treat as a legitimate base: every retained total is replaced
// by this process's uncommitted deltas. null is as damaged as unparsable JSON
// and must read as an absent store, which rebuilds from the committed totals.
func TestLifetimeNullStoreIsTreatedAsAbsent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	lm := loadLifetimeMetrics(path)
	lm.Add(5, 0, 0, 0, 0, 0, 1000)
	lm.AddMoved(2000)
	lm.Flush()

	if err := os.WriteFile(path, []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	lm.Add(0, 0, 0, 0, 0, 0, 100)
	lm.AddMoved(200)
	lm.Flush()

	reloaded := loadLifetimeMetrics(path)
	pqe, _, _, _, _, _, billable := reloaded.Snapshot()
	_, moved := reloaded.TrafficTotals()
	if pqe != 5 || billable != 1100 || moved != 2200 {
		t.Fatalf("after a null store was repaired: pqe=%d billable=%d moved=%d, want 5/1100/2200", pqe, billable, moved)
	}
}

// The lifetime store's directory sync must go through the shared helper so the
// Windows directory-flush refusal is absorbed while real I/O failures still
// surface. The helper refuses a descriptor that is not a directory on every
// platform; the previous open-and-sync implementation accepted any file, so
// this pins the delegation the Windows fix depends on.
func TestSyncLifetimeDirUsesDurablesync(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syncLifetimeDir(path); !errors.Is(err, durablesync.ErrNotDirectory) {
		t.Fatalf("syncLifetimeDir on a file = %v, want durablesync.ErrNotDirectory", err)
	}
	if err := syncLifetimeDir(filepath.Dir(path)); err != nil {
		t.Fatalf("syncLifetimeDir on a directory: %v", err)
	}
}
