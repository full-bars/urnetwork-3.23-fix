package main

import (
	"os"
	"path/filepath"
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

// A claimed batch that cannot be committed no longer holds the socket back: the
// provider never refuses a mutation because the queue is stuck. The write lands,
// the uncommitted batch stays on disk for a later retry, and its op for the key
// this write changed is superseded so the restart cannot replay it over the
// acknowledged value.
func TestSocketSetLandsWhileAClaimedBatchCannotCommit(t *testing.T) {
	_, dir := queueTestHome(t)
	writeQueueFile(t, dir,
		`[{"op":"set","key":"proxy_url_max","value":"7"},{"op":"set","key":"not-a-real-key","value":"x"}]`)
	plantArchiveWriteFailure(t, dir)
	// The live audit switch is process-wide; a stub keeps it out of later tests.
	stubLiveSideEffect(t)

	state := newControlState()
	mergePendingOverrides(state)
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("merge did not apply the valid op: %q %v", v, ok)
	}
	claimPath := onlyClaimPath(t, dir)

	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "11"})
	if !resp.OK {
		t.Fatalf("a mutation was refused because the queue could not be settled: %+v", resp)
	}
	if v, ok := state.get("proxy_url_max"); !ok || v != "11" {
		t.Fatalf("live value after the set = %q (%v), want 11", v, ok)
	}
	// Reads are never blocked either.
	if got := handleControlRequest(state, controlRequest{Cmd: "get", Key: "proxy_url_max"}); !got.OK || got.Value != "11" {
		t.Fatalf("get after the set = %+v, want 11", got)
	}
	if got := handleControlRequest(state, controlRequest{Cmd: "status"}); !got.OK {
		t.Fatalf("status was refused: %+v", got)
	}
	// The uncommitted batch is still on disk: nothing was silently dropped.
	if _, err := os.Stat(claimPath); err != nil {
		t.Fatalf("the uncommitted claimed batch was removed: %v", err)
	}

	// A restart must not replay the queued 7 over the acknowledged 11.
	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "11" {
		t.Fatalf("restart replayed a queued value over the acknowledged 11: %q %v", v, ok)
	}

	// Fix the archive: the batch commits, its superseded op stays dead and its
	// refused op is archived.
	clearArchiveWriteFailure(t, dir)
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "11" {
		t.Fatalf("the retried batch changed the value to %q (%v), want 11", v, ok)
	}
	if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
		t.Fatalf("claimed batch still present after it was committed: %v", err)
	}
	recorded := readRejectedArchive(t, dir)
	if len(recorded) != 1 || recorded[0].Value != "x" {
		t.Fatalf("rejected archive = %+v, want the one refused op", recorded)
	}
}

// The whole mutation class lands while a batch is uncommitted: clear and the
// audit switch are writes too, and none of them may be refused by the queue.
func TestSocketMutationsLandWhileAClaimedBatchCannotCommit(t *testing.T) {
	_, dir := queueTestHome(t)
	writeQueueFile(t, dir,
		`[{"op":"set","key":"proxy_url_max","value":"7"},{"op":"set","key":"not-a-real-key","value":"x"}]`)
	plantArchiveWriteFailure(t, dir)
	// The live audit switch is process-wide; a stub keeps it out of later tests.
	stubLiveSideEffect(t)

	state := newControlState()
	mergePendingOverrides(state)
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("merge did not apply the valid op: %q %v", v, ok)
	}

	if resp := handleControlRequest(state, controlRequest{Cmd: "clear", Key: "proxy_url_max"}); !resp.OK {
		t.Fatalf("clear was refused because the queue could not be settled: %+v", resp)
	}
	if v, ok := state.get("proxy_url_max"); ok {
		t.Fatalf("cleared key is still set to %q", v)
	}
	if resp := handleControlRequest(state, controlRequest{Cmd: "audit", Action: "on"}); !resp.OK {
		t.Fatalf("audit switch was refused because the queue could not be settled: %+v", resp)
	}
	if v, ok := state.get("proxy_audit"); !ok || v != "on" {
		t.Fatalf("proxy_audit after the switch = %q (%v), want on", v, ok)
	}

	// The restart keeps the acknowledged values: the queued 7 is superseded for
	// the key the clear wrote, and nothing resurrects it.
	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("proxy_url_max"); ok {
		t.Fatalf("restart resurrected the cleared key as %q", v)
	}
	if v, ok := restarted.get("proxy_audit"); !ok || v != "on" {
		t.Fatalf("restart lost the audit switch: %q (%v), want on", v, ok)
	}
}
