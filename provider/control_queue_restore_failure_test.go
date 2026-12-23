package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// failSocketStatePersist makes the next state persist fail by putting a
// directory where provider_state.json belongs.
func failSocketStatePersist(t *testing.T, dir string) {
	t.Helper()
	statePath := filepath.Join(dir, "provider_state.json")
	if err := os.Remove(statePath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Mkdir(statePath, 0o700); err != nil {
		t.Fatal(err)
	}
}

// primeRewrittenFreshQueue leaves the fresh queue as a file the drain rewrites:
// an unprovable older claim stops the drain, so the mutation's own key is
// removed from the fresh queue and the other key stays.
func primeRewrittenFreshQueue(t *testing.T, dir string) (original string) {
	t.Helper()
	claimPath := controlClaimPath(dir, 1, "00112233445566778899aabbccddeeff")
	if err := os.WriteFile(claimPath, []byte(`[{"op":"set","key":"proxy_url_max","value":"7"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	state := newControlState()
	state.appliedClaims = &controlAppliedClaims{HighWater: 1}
	if err := state.persist(); err != nil {
		t.Fatal(err)
	}
	original = `[{"op":"set","key":"proxy_url_max","value":"5"},{"op":"set","key":"node_name","value":"kept"}]`
	writeQueueFile(t, dir, original)
	return original
}

// A restore that cannot write its copy loses the queued value. The reply must
// say so and name the keys, so the operator can queue them again.
func TestFailedRestoreWriteIsReportedToTheCaller(t *testing.T) {
	_, dir := queueTestHome(t)
	primeRewrittenFreshQueue(t, dir)
	// A directory where the restore's temp file belongs makes the write fail.
	if err := os.Mkdir(filepath.Join(dir, controlQueueFile+".restore.tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	state := newControlState()
	state.appliedClaims = &controlAppliedClaims{HighWater: 1}
	failSocketStatePersist(t, dir)

	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "9"})
	if resp.OK {
		t.Fatal("set succeeded with an unwritable state file")
	}
	if !strings.Contains(resp.Error, "could not be restored") || !strings.Contains(resp.Error, "proxy_url_max") {
		t.Fatalf("the reply hides the lost queued override: %q", resp.Error)
	}
}

// A restore whose final rename fails keeps the full original queue in a named
// file next to the queue, and the reply names it.
func TestFailedRestoreRenameKeepsTheOriginalQueue(t *testing.T) {
	for _, req := range []controlRequest{
		{Cmd: "set", Key: "proxy_url_max", Value: "9"},
		{Cmd: "clear", Key: "proxy_url_max"},
	} {
		t.Run(req.Cmd, func(t *testing.T) {
			_, dir := queueTestHome(t)
			original := primeRewrittenFreshQueue(t, dir)
			state := newControlState()
			state.appliedClaims = &controlAppliedClaims{HighWater: 1}
			failSocketStatePersist(t, dir)

			queuePath := filepath.Join(dir, controlQueueFile)
			previous := atomicFileRename
			atomicFileRename = func(from, to string) error {
				if to == queuePath {
					return errors.New("injected rename failure")
				}
				return previous(from, to)
			}
			t.Cleanup(func() { atomicFileRename = previous })

			resp := handleControlRequest(state, req)
			if resp.OK {
				t.Fatal("the change succeeded with an unwritable state file")
			}
			keptPath := queuePath + ".restore.kept"
			if !strings.Contains(resp.Error, "pending_overrides.json.restore.kept") {
				t.Fatalf("the reply does not name the kept copy: %q", resp.Error)
			}
			kept, err := os.ReadFile(keptPath)
			if err != nil {
				t.Fatalf("the original queue was not kept: %v", err)
			}
			if string(kept) != original {
				t.Fatalf("kept copy = %q, want the original queue %q", kept, original)
			}
			if _, err := os.Stat(queuePath + ".restore.tmp"); !os.IsNotExist(err) {
				t.Fatalf("the temp copy was left under its temp name: %v", err)
			}
		})
	}
}

// A restore that works restores the original bytes and replies as before.
func TestSuccessfulRestoreLeavesNoCopyAndNoNote(t *testing.T) {
	_, dir := queueTestHome(t)
	original := primeRewrittenFreshQueue(t, dir)
	state := newControlState()
	state.appliedClaims = &controlAppliedClaims{HighWater: 1}
	failSocketStatePersist(t, dir)

	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "9"})
	if resp.OK || strings.Contains(resp.Error, "could not be restored") {
		t.Fatalf("unexpected reply %+v", resp)
	}
	got, err := os.ReadFile(filepath.Join(dir, controlQueueFile))
	if err != nil || string(got) != original {
		t.Fatalf("queue = %q (%v), want the original %q", got, err, original)
	}
	for _, name := range []string{".restore.tmp", ".restore.kept"} {
		if _, err := os.Stat(filepath.Join(dir, controlQueueFile+name)); !os.IsNotExist(err) {
			t.Fatalf("%s left behind: %v", name, err)
		}
	}
}

// The refusal archive is written with the same steps as the other durable
// files: the temp file is fsynced before the rename.
func TestRejectedArchiveIsFsyncedBeforeRename(t *testing.T) {
	_, dir := queueTestHome(t)
	queuePath := filepath.Join(dir, controlQueueFile)
	archive := filepath.Join(dir, pendingOverridesRejectedFile)

	var order []string
	prevSync, prevRename := atomicFileSync, atomicFileRename
	atomicFileSync = func(f *os.File) error {
		order = append(order, "sync")
		return prevSync(f)
	}
	atomicFileRename = func(from, to string) error {
		order = append(order, "rename")
		return prevRename(from, to)
	}
	t.Cleanup(func() { atomicFileSync, atomicFileRename = prevSync, prevRename })

	rejected := []rejectedPendingOverride{{Key: "node_name", Value: "x", Reason: "refused"}}
	if err := recordRejectedPendingOverrides(queuePath, rejected); err != nil {
		t.Fatal(err)
	}
	if strings.Join(order, ",") != "sync,rename" {
		t.Fatalf("steps = %v, want the fsync before the rename", order)
	}
	info, err := os.Stat(archive)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("archive mode = %o, want 0600", info.Mode().Perm())
	}
}

// A failed fsync is a failed write: the caller keeps the refused ops in the
// queue, the old archive stays, and no temp file is left behind.
func TestRejectedArchiveFailedFsyncIsAFailedWrite(t *testing.T) {
	_, dir := queueTestHome(t)
	queuePath := filepath.Join(dir, controlQueueFile)
	archive := filepath.Join(dir, pendingOverridesRejectedFile)
	old := "[]\n"
	if err := os.WriteFile(archive, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := atomicFileSync
	atomicFileSync = func(*os.File) error { return errors.New("injected fsync failure") }
	t.Cleanup(func() { atomicFileSync = prev })

	rejected := []rejectedPendingOverride{{Key: "node_name", Value: "x", Reason: "refused"}}
	err := recordRejectedPendingOverrides(queuePath, rejected)
	if err == nil || !strings.Contains(err.Error(), "write "+pendingOverridesRejectedFile) || !strings.Contains(err.Error(), "injected fsync failure") {
		t.Fatalf("err = %v, want a write failure naming the fsync error", err)
	}
	if got, _ := os.ReadFile(archive); string(got) != old {
		t.Fatalf("archive changed after a failed fsync: %q", got)
	}
	if _, err := os.Stat(archive + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temp file left behind: %v", err)
	}
}
