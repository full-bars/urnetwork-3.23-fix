package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The archive's temp path. A directory planted at it makes the archive write
// fail deterministically (os.WriteFile onto a directory) without depending on
// permissions the test user may bypass.
func plantArchiveWriteFailure(t *testing.T, dir string) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(dir, pendingOverridesRejectedFile+".tmp"), 0o700); err != nil {
		t.Fatalf("plant failing archive path: %v", err)
	}
}

func clearArchiveWriteFailure(t *testing.T, dir string) {
	t.Helper()
	if err := os.Remove(filepath.Join(dir, pendingOverridesRejectedFile+".tmp")); err != nil {
		t.Fatalf("remove planted archive path: %v", err)
	}
}

// A batch the merge cannot archive is not committed: its claimed file stays on
// disk holding every op, so the next start retries it instead of replaying a
// value nobody recorded, and no newer command may be acknowledged before that
// backlog is settled. The provider keeps serving reads throughout, and once the
// state directory is writable again the pending command settles the backlog and
// then lands.
func TestStuckQueueRefusesSetUntilTheQueueIsSaved(t *testing.T) {
	home, dir := queueTestHome(t)
	writePendingOverrides(t, home,
		`[{"op":"set","key":"proxy_url_max","value":"7"},{"op":"set","key":"not-a-real-key","value":"x"}]`)
	plantArchiveWriteFailure(t, dir)

	state := newControlState()
	mergePendingOverrides(state)
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("merge did not apply the valid op: %q %v", v, ok)
	}
	claimPath := onlyClaimPath(t, dir)

	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "11"})
	if resp.OK {
		t.Fatal("set was accepted while the claimed batch could not be committed; a restart would replay 7 over it")
	}
	for _, want := range []string{claimPath, dir} {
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
	if v, ok := reloaded.get("proxy_url_max"); ok {
		t.Fatalf("an uncommitted batch was persisted as %q", v)
	}

	// Reads are never blocked by an uncommitted batch.
	got := handleControlRequest(state, controlRequest{Cmd: "get", Key: "proxy_url_max"})
	if !got.OK || got.Value != "7" {
		t.Fatalf("get while the batch is uncommitted = %+v, want 7", got)
	}
	if got := handleControlRequest(state, controlRequest{Cmd: "status"}); !got.OK {
		t.Fatalf("status while the batch is uncommitted was refused: %+v", got)
	}

	// Fix the state dir: the mutation settles the backlog first, then lands.
	clearArchiveWriteFailure(t, dir)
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
	if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
		t.Fatalf("claimed batch still present after it was committed: %v", err)
	}
	recorded := readRejectedArchive(t, dir)
	if len(recorded) != 1 || recorded[0].Key != "not-a-real-key" {
		t.Fatalf("rejected archive = %+v, want the one refused op", recorded)
	}

	// A restart finds nothing left to apply and must not replay the old value
	// over the acknowledged 11.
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
// audit switch would be replayed over the same way. Each mutation retries the
// batch exactly once, so an unwritable state dir costs one failed attempt per
// command and not a retry storm.
func TestStuckQueueGatesClearAndAuditWithOneRetryEach(t *testing.T) {
	home, dir := queueTestHome(t)
	writePendingOverrides(t, home,
		`[{"op":"set","key":"proxy_url_max","value":"7"},{"op":"set","key":"not-a-real-key","value":"x"}]`)
	plantArchiveWriteFailure(t, dir)

	state := newControlState()
	mergePendingOverrides(state)
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("merge did not apply the valid op: %q %v", v, ok)
	}

	attempts := 0
	controlClaimStageHook = func(stage string, claim *controlClaimFile) error {
		if stage == controlClaimAfterApply {
			attempts++
		}
		return nil
	}
	t.Cleanup(func() { controlClaimStageHook = nil })

	if resp := handleControlRequest(state, controlRequest{Cmd: "clear", Key: "proxy_url_max"}); resp.OK {
		t.Fatal("clear was accepted while the claimed batch could not be committed")
	}
	if _, ok := state.get("proxy_url_max"); !ok {
		t.Fatal("refused clear dropped the value the merge applied")
	}
	if resp := handleControlRequest(state, controlRequest{Cmd: "audit", Action: "on"}); resp.OK {
		t.Fatal("audit switch was accepted while the claimed batch could not be committed")
	}
	if v, ok := state.get("proxy_audit"); ok {
		t.Fatalf("refused audit switch reached the state as %q", v)
	}
	if resp := handleControlRequest(state, controlRequest{Cmd: "status"}); !resp.OK {
		t.Fatalf("status while the batch is uncommitted was refused: %+v", resp)
	}
	if attempts != 2 {
		t.Fatalf("batch retries = %d, want exactly one per refused mutation (2)", attempts)
	}
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if v, ok := reloaded.get("proxy_url_max"); ok {
		t.Fatalf("a refused mutation persisted proxy_url_max=%q, want nothing committed", v)
	}
	if _, ok := reloaded.get("proxy_audit"); ok {
		t.Fatal("a refused audit switch was persisted")
	}
}

// A batch that commits later is the recovery the operator wants, and the closed
// mutation class must not outlive it: a stale mark would refuse every mutation
// after the batch had already landed.
func TestStuckQueueClearsWhenTheMergeFinalizes(t *testing.T) {
	home, dir := queueTestHome(t)
	writePendingOverrides(t, home,
		`[{"op":"set","key":"proxy_url_max","value":"7"},{"op":"set","key":"not-a-real-key","value":"x"}]`)
	plantArchiveWriteFailure(t, dir)

	state := newControlState()
	mergePendingOverrides(state)
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("merge did not apply the valid op: %q %v", v, ok)
	}
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "11"}); resp.OK {
		t.Fatal("set was accepted while the claimed batch could not be committed")
	}

	// Fix the archive and let a mutation settle the batch: the archive is
	// written and the claimed file is committed.
	clearArchiveWriteFailure(t, dir)
	mergePendingOverrides(state)
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 0 {
		t.Fatalf("claimed files after the merge finalized the batch = %+v (err %v), want none", claims, err)
	}

	state.queueStuckMu.Lock()
	stuck := state.queueStuck
	state.queueStuckMu.Unlock()
	if stuck != nil {
		t.Fatalf("the batch committed but its mark outlived it: %+v", stuck)
	}
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "13"}); !resp.OK {
		t.Fatalf("set after the batch was finalized was refused: %+v", resp)
	}
	if v, ok := state.get("proxy_url_max"); !ok || v != "13" {
		t.Fatalf("set after recovery = %q (%v), want 13", v, ok)
	}
}
