package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func readRejectedFile(t *testing.T, home string) []rejectedPendingOverride {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, ".urnetwork", pendingOverridesRejectedFile))
	if err != nil {
		t.Fatalf("read %s: %v", pendingOverridesRejectedFile, err)
	}
	var got []rejectedPendingOverride
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("parse %s: %v", pendingOverridesRejectedFile, err)
	}
	return got
}

// A queued op the provider refuses must be kept, not deleted with the batch:
// the operator saw success from urnet-tools and needs a trace of why the value
// never applied.
func TestMergePendingOverridesKeepsRejectedOps(t *testing.T) {
	home := withTempHome(t)
	writePendingOverrides(t, home, `[
		{"op":"set","key":"not-a-real-key","value":"x"},
		{"op":"set","key":"node_name","value":"nyc-1"}
	]`)
	state := newControlState()

	mergePendingOverrides(state)

	if v, ok := state.get("node_name"); !ok || v != "nyc-1" {
		t.Fatalf("valid op lost: %q %v", v, ok)
	}
	rejected := readRejectedFile(t, home)
	if len(rejected) != 1 {
		t.Fatalf("rejected entries = %d, want 1", len(rejected))
	}
	if rejected[0].Key != "not-a-real-key" || rejected[0].Value != "x" || rejected[0].Op != "set" {
		t.Fatalf("rejected entry = %+v, want the unknown-key op", rejected[0])
	}
	if rejected[0].Reason == "" || rejected[0].At == "" {
		t.Fatalf("rejected entry needs a reason and a time, got %+v", rejected[0])
	}

	// A later batch appends and keeps the earlier entry.
	writePendingOverrides(t, home, `[{"op":"bogus-op","key":"node_name"}]`)
	mergePendingOverrides(state)
	rejected = readRejectedFile(t, home)
	if len(rejected) != 2 || rejected[1].Key != "node_name" {
		t.Fatalf("rejected entries = %+v, want the earlier one plus node_name last", rejected)
	}
}

func TestRecordRejectedPendingOverridesBoundsNewest(t *testing.T) {
	dir := t.TempDir()
	queuePath := filepath.Join(dir, "pending_overrides.json")
	var existing []rejectedPendingOverride
	for i := 0; i < maxRejectedPendingOverrides+10; i++ {
		existing = append(existing, rejectedPendingOverride{Op: "set", Key: "old", Reason: "r"})
	}
	encoded, err := json.Marshal(existing)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, pendingOverridesRejectedFile), encoded, 0o600); err != nil {
		t.Fatalf("write existing: %v", err)
	}

	recordRejectedPendingOverrides(queuePath, []rejectedPendingOverride{{Op: "set", Key: "gomemlimit", Value: "x", Reason: "bad value"}})

	data, err := os.ReadFile(filepath.Join(dir, pendingOverridesRejectedFile))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var got []rejectedPendingOverride
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("parse back: %v", err)
	}
	if len(got) != maxRejectedPendingOverrides {
		t.Fatalf("entries = %d, want %d", len(got), maxRejectedPendingOverrides)
	}
	if last := got[len(got)-1]; last.Key != "gomemlimit" || last.Reason != "bad value" {
		t.Fatalf("newest entry = %+v, want the op just rejected", last)
	}
}

// An unreadable rejected file is left for inspection rather than overwritten.
func TestRecordRejectedPendingOverridesLeavesUnreadableFile(t *testing.T) {
	dir := t.TempDir()
	bad := []byte("not json")
	if err := os.WriteFile(filepath.Join(dir, pendingOverridesRejectedFile), bad, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	// The caller deletes the claimed file when this returns nil, so a false
	// success would discard the refusal.
	if err := recordRejectedPendingOverrides(filepath.Join(dir, "pending_overrides.json"), []rejectedPendingOverride{{Op: "set", Key: "x", Reason: "bad"}}); err == nil {
		t.Fatal("an archive the provider cannot read was reported as written")
	}

	got, err := os.ReadFile(filepath.Join(dir, pendingOverridesRejectedFile))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != string(bad) {
		t.Fatalf("unreadable file was rewritten: %q", got)
	}
}

// A refused op whose reason is a value echo can be cut at the byte cap leaking
// half a rune. The file is hand-read, so the cut has to land on a rune
// boundary: with a 3-byte rune straddling byte 200, the kept prefix must be
// valid UTF-8 and stop before that rune.
func TestRecordRejectedPendingOverridesTruncatesReasonOnRuneBoundary(t *testing.T) {
	dir := t.TempDir()
	// 199 ASCII bytes, then a 3-byte rune whose bytes occupy 199..201, so a
	// 200-byte cut would keep its first two bytes and no more.
	reason := strings.Repeat("a", maxRejectedPendingReasonBytes-1) + "€" + strings.Repeat("z", 40)
	recordRejectedPendingOverrides(filepath.Join(dir, "pending_overrides.json"), []rejectedPendingOverride{{Op: "set", Key: "x", Reason: reason}})
	data, err := os.ReadFile(filepath.Join(dir, pendingOverridesRejectedFile))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var got []rejectedPendingOverride
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("entries = %d, want 1", len(got))
	}
	stored := strings.TrimSuffix(got[0].Reason, "...")
	if !utf8.ValidString(stored) {
		t.Fatalf("kept reason is not valid UTF-8: %q", stored)
	}
	if len(stored) > maxRejectedPendingReasonBytes {
		t.Fatalf("kept reason is %d bytes, over the %d cap", len(stored), maxRejectedPendingReasonBytes)
	}
	if want := strings.Repeat("a", maxRejectedPendingReasonBytes-1); stored != want {
		t.Fatalf("kept reason = %q, want the 199 ASCII bytes before the rune", stored)
	}
}

func TestRecordRejectedPendingOverridesTruncatesReason(t *testing.T) {
	dir := t.TempDir()
	long := make([]byte, maxRejectedPendingReasonBytes+50)
	for i := range long {
		long[i] = 'x'
	}
	recordRejectedPendingOverrides(filepath.Join(dir, "pending_overrides.json"), []rejectedPendingOverride{{Op: "set", Key: "x", Reason: string(long)}})
	data, err := os.ReadFile(filepath.Join(dir, pendingOverridesRejectedFile))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var got []rejectedPendingOverride
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(got) != 1 || len(got[0].Reason) > maxRejectedPendingReasonBytes+3 {
		t.Fatalf("reason not truncated: %+v", got)
	}
}
