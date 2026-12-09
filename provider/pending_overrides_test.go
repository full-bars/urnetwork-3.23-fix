package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func writePendingOverrides(t *testing.T, home, content string) string {
	t.Helper()
	dir := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(dir, "pending_overrides.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	return path
}

func TestMergePendingOverrides_MissingFileIsNoop(t *testing.T) {
	withTempHome(t)
	s := newControlState()

	mergePendingOverrides(s) // must not panic or error on a fresh box

	if _, found := s.get("node_name"); found {
		t.Fatalf("expected empty state, nothing was queued")
	}
}

func TestMergePendingOverrides_AppliesInOrderThenDeletesFile(t *testing.T) {
	home := withTempHome(t)
	path := writePendingOverrides(t, home, `[
		{"op":"set","key":"node_name","value":"nyc-1"},
		{"op":"set","key":"node_name","value":"nyc-2"},
		{"op":"set","key":"fast_auth","value":"on"},
		{"op":"clear","key":"fast_auth"}
	]`)
	s := newControlState()

	mergePendingOverrides(s)

	if v, found := s.get("node_name"); !found || v != "nyc-2" {
		t.Fatalf("node_name = (%q, %v), want (%q, true) — ops must apply in order", v, found, "nyc-2")
	}
	if _, found := s.get("fast_auth"); found {
		t.Fatalf("fast_auth should have been cleared by the last op")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("pending_overrides.json should be deleted after a successful merge, stat err = %v", err)
	}

	// The merge must have persisted, not just changed memory.
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if v, found := reloaded.get("node_name"); !found || v != "nyc-2" {
		t.Fatalf("persisted node_name = (%q, %v), want (%q, true)", v, found, "nyc-2")
	}
}

func TestMergePendingOverrides_MalformedJSONLeftInPlace(t *testing.T) {
	home := withTempHome(t)
	path := writePendingOverrides(t, home, `not json`)
	s := newControlState()

	mergePendingOverrides(s) // must not crash startup over a bad queue file

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("malformed pending_overrides.json should be left for inspection, got stat err = %v", err)
	}
}

func TestMergePendingOverrides_InvalidEntrySkippedOthersApplied(t *testing.T) {
	home := withTempHome(t)
	path := writePendingOverrides(t, home, `[
		{"op":"set","key":"not-a-real-key","value":"x"},
		{"op":"bogus-op","key":"node_name","value":"x"},
		{"op":"set","key":"node_name","value":"nyc-1"}
	]`)
	s := newControlState()

	mergePendingOverrides(s)

	if v, found := s.get("node_name"); !found || v != "nyc-1" {
		t.Fatalf("node_name = (%q, %v), want (%q, true) — the one valid op should still apply", v, found, "nyc-1")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("queue file should still be deleted once the valid entries are applied, stat err = %v", err)
	}
}

// TestMergePendingOverrides_ClaimFailureLeavesFileForRetry covers the case
// where the queue cannot be claimed: the batch is never applied, the queue file
// survives so the next startup retries, and nothing reaches the state in
// memory (a value applied without its claim would be replayed or lost).
func TestMergePendingOverrides_ClaimFailureLeavesFileForRetry(t *testing.T) {
	home := withTempHome(t)
	path := writePendingOverrides(t, home, `[{"op":"set","key":"node_name","value":"nyc-1"}]`)
	s := newControlState()

	// The pending-overrides lock file persists across invocations (created on
	// first acquire, never removed), mirroring urnet-tools' own lock. Pre-create
	// it so the merge gets past lock acquisition and exercises the claim-failure
	// path. Inject the rename error below so this check works for root and
	// unprivileged test runners alike.
	lockPath := path + ".lock"
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatalf("pre-create lock file: %v", err)
	}
	previousRename := controlClaimRename
	controlClaimRename = func(_, _ string) error { return errors.New("forced claim failure") }
	t.Cleanup(func() { controlClaimRename = previousRename })

	mergePendingOverrides(s)

	if v, found := s.get("node_name"); found {
		t.Fatalf("a batch that could not be claimed reached the state as %q", v)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("queue file should be kept for retry when the claim fails, stat err = %v", err)
	}
}
