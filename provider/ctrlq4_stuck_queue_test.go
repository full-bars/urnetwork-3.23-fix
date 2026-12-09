package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// readQueuedOps reads pending_overrides.json back as the ops it holds.
func readQueuedOps(t *testing.T, path string) []pendingOp {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read queue: %v", err)
	}
	var ops []pendingOp
	if err := json.Unmarshal(data, &ops); err != nil {
		t.Fatalf("parse queue: %v", err)
	}
	return ops
}

// The two temp paths the merge writes when it finalizes a queue. A directory
// planted at each makes the write fail deterministically (os.WriteFile onto a
// directory) without depending on permissions the test user may bypass.
func queueFinalizationPaths(home, queuePath string) []string {
	return []string{
		filepath.Join(home, ".urnetwork", pendingOverridesRejectedFile+".tmp"),
		queuePath + ".retry.tmp",
	}
}

func plantQueueWriteFailures(t *testing.T, home, queuePath string) {
	t.Helper()
	for _, p := range queueFinalizationPaths(home, queuePath) {
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatalf("plant failing path %s: %v", p, err)
		}
	}
}

func clearQueueWriteFailures(t *testing.T, home, queuePath string) {
	t.Helper()
	for _, p := range queueFinalizationPaths(home, queuePath) {
		if err := os.Remove(p); err != nil {
			t.Fatalf("remove planted path %s: %v", p, err)
		}
	}
}

// When neither the rejected archive nor the refused-only rewrite can be
// written, the queue keeps the op the merge already applied. The next start
// then replays that op over any newer accepted write, and the operator's
// acknowledged value is lost. The provider must keep serving, so the queue is
// remembered instead: every later mutation retries the rewrite once and is
// refused, naming the queue and the state dir, until it can be saved.
func TestStuckQueueRefusesSetUntilTheQueueIsSaved(t *testing.T) {
	home := withTempHome(t)
	path := writePendingOverrides(t, home, `[
		{"op":"set","key":"proxy_url_max","value":"7"},
		{"op":"set","key":"not-a-real-key","value":"x"}
	]`)
	plantQueueWriteFailures(t, home, path)

	state := newControlState()
	mergePendingOverrides(state)
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("merge did not apply the valid op: %q %v", v, ok)
	}
	// Nothing could be rewritten, so the applied op is still in the queue.
	if ops := readQueuedOps(t, path); len(ops) != 2 {
		t.Fatalf("queue after both writes failed = %+v, want both ops untouched", ops)
	}

	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "11"})
	if resp.OK {
		t.Fatal("set was accepted while the queue could not be saved; a restart would replay 7 over it")
	}
	for _, want := range []string{path, filepath.Dir(path)} {
		if !strings.Contains(resp.Error, want) {
			t.Fatalf("refusal %q does not name %q", resp.Error, want)
		}
	}
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("refused set changed the live value to %q (%v), want 7", v, ok)
	}
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if v, ok := reloaded.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("refused set was persisted as %q (%v), want the merged 7", v, ok)
	}

	// Reads are never blocked by a stuck queue.
	got := handleControlRequest(state, controlRequest{Cmd: "get", Key: "proxy_url_max"})
	if !got.OK || got.Value != "7" {
		t.Fatalf("get while the queue is stuck = %+v, want 7", got)
	}

	// The refused op stays queued: recovery writes exactly those and nothing
	// the merge already applied.
	ops := readQueuedOps(t, path)
	if len(ops) != 2 || ops[1].Key != "not-a-real-key" {
		t.Fatalf("queue while stuck = %+v, want the refused op still in it", ops)
	}

	// Fix the state dir: the first mutation retries the rewrite, then moves on.
	clearQueueWriteFailures(t, home, path)
	resp = handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "11"})
	if !resp.OK {
		t.Fatalf("set after the state dir recovered was refused: %+v", resp)
	}
	if v, ok := state.get("proxy_url_max"); !ok || v != "11" {
		t.Fatalf("recovered set did not apply: %q %v", v, ok)
	}
	reloaded, err = loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if v, ok := reloaded.get("proxy_url_max"); !ok || v != "11" {
		t.Fatalf("recovered set was persisted as %q (%v), want 11", v, ok)
	}
	ops = readQueuedOps(t, path)
	if len(ops) != 1 || ops[0].Key != "not-a-real-key" {
		t.Fatalf("queue after recovery = %+v, want only the refused op", ops)
	}

	// A restart merges that queue and must not replay 7 over the 11.
	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "11" {
		t.Fatalf("restart replayed a queued value over the acknowledged 11: %q %v", v, ok)
	}
}

// The gate belongs to the whole mutation class, not just "set": clear and the
// audit switch would lose the same way. Each mutation retries the rewrite
// exactly once, so a stuck state dir costs one failed write per command and
// not a retry storm.
func TestStuckQueueGatesClearAndAuditWithOneRetryEach(t *testing.T) {
	home := withTempHome(t)
	path := writePendingOverrides(t, home, `[
		{"op":"set","key":"proxy_url_max","value":"7"},
		{"op":"set","key":"not-a-real-key","value":"x"}
	]`)
	plantQueueWriteFailures(t, home, path)

	state := newControlState()
	mergePendingOverrides(state)
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("merge did not apply the valid op: %q %v", v, ok)
	}

	attempts := 0
	orig := rewriteStuckPendingOverrides
	rewriteStuckPendingOverrides = func(stuck *stuckControlQueue) error {
		attempts++
		return errors.New("state directory is not writable")
	}
	t.Cleanup(func() { rewriteStuckPendingOverrides = orig })

	if resp := handleControlRequest(state, controlRequest{Cmd: "clear", Key: "proxy_url_max"}); resp.OK {
		t.Fatal("clear was accepted while the queue could not be saved")
	}
	if _, ok := state.get("proxy_url_max"); !ok {
		t.Fatal("refused clear dropped the value the merge applied")
	}
	if resp := handleControlRequest(state, controlRequest{Cmd: "audit", Action: "on"}); resp.OK {
		t.Fatal("audit switch was accepted while the queue could not be saved")
	}
	if v, ok := state.get("proxy_audit"); ok {
		t.Fatalf("refused audit switch reached the state as %q", v)
	}
	if resp := handleControlRequest(state, controlRequest{Cmd: "status"}); !resp.OK {
		t.Fatalf("status while the queue is stuck was refused: %+v", resp)
	}
	if attempts != 2 {
		t.Fatalf("retries = %d, want exactly one per refused mutation (2)", attempts)
	}
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if v, ok := reloaded.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("a refused mutation persisted proxy_url_max=%q (%v), want the merged 7", v, ok)
	}
	if _, ok := reloaded.get("proxy_audit"); ok {
		t.Fatal("a refused audit switch was persisted")
	}
}

// A merge that finalizes the queue later is the recovery the operator wants,
// and the mark must not outlive it: a stale mark would refuse every mutation
// after the queue had already been consumed.
func TestStuckQueueClearsWhenTheMergeFinalizes(t *testing.T) {
	home := withTempHome(t)
	path := writePendingOverrides(t, home, `[
		{"op":"set","key":"proxy_url_max","value":"7"},
		{"op":"set","key":"not-a-real-key","value":"x"}
	]`)
	plantQueueWriteFailures(t, home, path)

	state := newControlState()
	mergePendingOverrides(state)
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("merge did not apply the valid op: %q %v", v, ok)
	}

	attempts := 0
	orig := rewriteStuckPendingOverrides
	rewriteStuckPendingOverrides = func(stuck *stuckControlQueue) error {
		attempts++
		return errors.New("state directory is not writable")
	}
	t.Cleanup(func() { rewriteStuckPendingOverrides = orig })
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "11"}); resp.OK {
		t.Fatal("set was accepted while the queue could not be saved")
	}

	// Fix the paths and let the merge finalize the queue: the archive is
	// written and the queue is removed.
	clearQueueWriteFailures(t, home, path)
	mergePendingOverrides(state)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("queue still present after the merge finalized it: %v", err)
	}

	attempts = 0
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "13"}); !resp.OK {
		t.Fatalf("set after the merge finalized the queue was refused: %+v", resp)
	}
	if attempts != 0 {
		t.Fatalf("retries after the queue was finalized = %d, want 0: the stuck mark outlived the queue", attempts)
	}
	if v, ok := state.get("proxy_url_max"); !ok || v != "13" {
		t.Fatalf("set after recovery = %q (%v), want 13", v, ok)
	}
}
