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

// A claimed batch the provider cannot prove it did not already apply is left in
// place and nothing newer is applied over it. That must not hold back a socket
// mutation: the write lands, the claim stays for inspection, and a restart does
// not replay the claimed value over the acknowledged write.
func TestSocketSetLandsWhileAClaimedBatchCannotCommit(t *testing.T) {
	_, dir := queueTestHome(t)
	stubLiveSideEffect(t)
	// A claim at seq 1 with no receipt, next to a persisted high-water mark of
	// 1: the provider cannot prove this batch did not already land, so it is
	// unprovable and is left in place rather than replayed.
	claimPath := controlClaimPath(dir, 1, "00112233445566778899aabbccddeeff")
	if err := os.WriteFile(claimPath, []byte(`[{"op":"set","key":"proxy_url_max","value":"7"}]`), 0o600); err != nil {
		t.Fatalf("write claimed batch: %v", err)
	}
	state := newControlState()
	state.appliedClaims = &controlAppliedClaims{HighWater: 1}
	if err := state.persist(); err != nil {
		t.Fatalf("seed the high-water mark: %v", err)
	}

	mergePendingOverrides(state)
	if _, ok := state.get("proxy_url_max"); ok {
		t.Fatal("an unprovable claimed batch reached the state")
	}
	if _, err := os.Stat(claimPath); err != nil {
		t.Fatalf("the unprovable claimed batch was removed: %v", err)
	}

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

	// A restart must not replay the claimed 7 over the acknowledged 11.
	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "11" {
		t.Fatalf("restart replayed a claimed value over the acknowledged 11: %q %v", v, ok)
	}
	if _, err := os.Stat(claimPath); err != nil {
		t.Fatalf("the unprovable claimed batch was removed on restart: %v", err)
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
