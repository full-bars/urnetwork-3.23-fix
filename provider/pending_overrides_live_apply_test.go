package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// preparePendingQueue points HOME at a fresh state dir and returns the queue
// path, with the startup merge already consumed so only what the test queues
// afterwards is in scope.
func preparePendingQueue(t *testing.T) (*controlState, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir() reads this on Windows
	dir := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}
	state := newControlState()
	if ops := mergePendingOverrides(state); len(ops) != 0 {
		t.Fatalf("empty queue reported %d applied op(s)", len(ops))
	}
	return state, filepath.Join(dir, "pending_overrides.json")
}

func writePendingQueue(t *testing.T, path, queue string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(queue), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}
}

// stubLiveSideEffect records the live applies a test triggers and reports the
// recorded calls. The recorded stub is what proves which key reached the live
// path and with what value; the real one is restored when the test ends.
func stubLiveSideEffect(t *testing.T) func() []struct{ Key, Value string } {
	t.Helper()
	orig := applyLiveSideEffect
	type call struct{ Key, Value string }
	var calls []call
	applyLiveSideEffect = func(key, value string) error {
		calls = append(calls, call{Key: key, Value: value})
		return nil
	}
	t.Cleanup(func() { applyLiveSideEffect = orig })
	return func() []struct{ Key, Value string } {
		out := make([]struct{ Key, Value string }, len(calls))
		for i, c := range calls {
			out[i] = struct{ Key, Value string }{c.Key, c.Value}
		}
		return out
	}
}

// TestListenTimeMergeAppliesQueuedLiveEffect covers the window the re-read
// exists for: a set that finds no socket is queued, the queue is merged when
// the listener binds, and the live key must take effect in the running process
// the way a socket set would, not at the next restart. A restart-only key in
// the same queue must be stored without touching the live path.
func TestListenTimeMergeAppliesQueuedLiveEffect(t *testing.T) {
	state, queue := preparePendingQueue(t)
	writePendingQueue(t, queue, `[{"op":"set","key":"gomemlimit","value":"512MiB"},{"op":"set","key":"profile","value":"turbo-v8"}]`)
	calls := stubLiveSideEffect(t)

	applyQueueOnceControlSocketListens(state, time.Time{})

	got := calls()
	if len(got) != 1 || got[0].Key != "gomemlimit" || got[0].Value != "512MiB" {
		t.Fatalf("live applies = %+v, want exactly gomemlimit=512MiB", got)
	}
	if v, ok := state.get("gomemlimit"); !ok || v != "512MiB" {
		t.Fatalf("live key not stored by the merge: %q %v", v, ok)
	}
	// profile needs a restart, so it is stored and left to the startup replay.
	if v, ok := state.get("profile"); !ok || v != "turbo-v8" {
		t.Fatalf("restart-only key not stored by the merge: %q %v", v, ok)
	}
}

// TestListenTimeMergeAppliesClearedLiveDefault covers the other op: a queued
// clear of a live key must reapply the runtime default at listen time, the same
// path the socket's clear takes.
func TestListenTimeMergeAppliesClearedLiveDefault(t *testing.T) {
	state, queue := preparePendingQueue(t)
	if err := state.setWithValue("baseline", "off", SourcePending); err != nil {
		t.Fatalf("seed baseline: %v", err)
	}
	calls := stubLiveSideEffect(t)
	writePendingQueue(t, queue, `[{"op":"clear","key":"baseline"}]`)

	applyQueueOnceControlSocketListens(state, time.Time{})

	got := calls()
	if len(got) != 1 || got[0].Key != "baseline" || got[0].Value != "on" {
		t.Fatalf("live applies = %+v, want baseline=on (the cleared default)", got)
	}
	if _, ok := state.get("baseline"); ok {
		t.Fatal("cleared key is still stored")
	}
}

// TestListenTimeMergeRestartsCarriersOnlyWhenTheRoleChanges proves the merge
// makes the same carrier decision the socket does: turning a carrier key off
// restarts the role, and storing the same value again does not.
func TestListenTimeMergeRestartsCarriersOnlyWhenTheRoleChanges(t *testing.T) {
	state, queue := preparePendingQueue(t)
	// The extender_udp* keys have no side effect of their own beyond the
	// carrier restart, so the stub keeps the test off the real manager.
	stubLiveSideEffect(t)
	orig := restartExtenderCarriers
	restarts := 0
	restartExtenderCarriers = func() error {
		restarts++
		return nil
	}
	t.Cleanup(func() { restartExtenderCarriers = orig })

	writePendingQueue(t, queue, `[{"op":"set","key":"extender_udp443","value":"off"}]`)
	applyQueueOnceControlSocketListens(state, time.Time{})
	if restarts != 1 {
		t.Fatalf("carrier restarts after turning the role off = %d, want 1", restarts)
	}

	// The same value again changes nothing, so the role must not be drained.
	writePendingQueue(t, queue, `[{"op":"set","key":"extender_udp443","value":"off"}]`)
	applyQueueOnceControlSocketListens(state, time.Time{})
	if restarts != 1 {
		t.Fatalf("carrier restarts after re-storing the same value = %d, want 1", restarts)
	}

	// A key that does not govern the carriers never restarts them.
	writePendingQueue(t, queue, `[{"op":"set","key":"gomemlimit","value":"256MiB"}]`)
	applyQueueOnceControlSocketListens(state, time.Time{})
	if restarts != 1 {
		t.Fatalf("carrier restarts after a non-carrier key = %d, want 1", restarts)
	}

	// Clearing the key returns it to the on default, which brings the role back.
	writePendingQueue(t, queue, `[{"op":"clear","key":"extender_udp443"}]`)
	applyQueueOnceControlSocketListens(state, time.Time{})
	if restarts != 2 {
		t.Fatalf("carrier restarts after clearing the off key = %d, want 2", restarts)
	}
}
