package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func readPendingQueue(t *testing.T, path string) []pendingOp {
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

// A refused op is only safe to lose once the archive holds it. When the archive
// cannot be written the batch must not be committed at all: its values are not
// persisted, its claimed file stays on disk holding the whole batch, and the
// retry archives the refusal before the receipt lands.
func TestMergePendingOverrides_KeepsRejectedOpsWhenArchiveWriteFails(t *testing.T) {
	home, dir := queueTestHome(t)
	queue := writePendingOverrides(t, home,
		`[{"op":"set","key":"proxy_url_max","value":"7"},{"op":"set","key":"not-a-real-key","value":"x"}]`)
	// A directory where the archive's temp file goes makes the write fail
	// deterministically (os.WriteFile onto a directory), without depending on
	// file permissions the test user may bypass.
	if err := os.Mkdir(filepath.Join(dir, pendingOverridesRejectedFile+".tmp"), 0o700); err != nil {
		t.Fatalf("plant temp directory: %v", err)
	}

	state := newControlState()
	mergePendingOverrides(state)

	if v, found := state.get("proxy_url_max"); !found || v != "7" {
		t.Fatalf("valid op not applied: %q %v", v, found)
	}
	// The batch is not committed, so nothing about it may be durable: a
	// persisted value here would later be written again without its receipt.
	if _, err := os.Stat(queue); !os.IsNotExist(err) {
		t.Fatalf("the queue was not claimed: %v", err)
	}
	claimPath := onlyClaimPath(t, dir)
	if ops := readPendingQueue(t, claimPath); len(ops) != 2 {
		t.Fatalf("claimed batch after the failed archive = %+v, want both ops kept", ops)
	}
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if v, ok := reloaded.get("proxy_url_max"); ok {
		t.Fatalf("an uncommitted batch was persisted as %q", v)
	}
	if reloaded.appliedClaims != nil && len(reloaded.appliedClaims.Receipts) != 0 {
		t.Fatalf("receipts persisted without the archive: %+v", reloaded.appliedClaims.Receipts)
	}

	// Clear the obstruction: the retry archives the refusal, persists the
	// value with its receipt and removes the claimed file.
	if err := os.Remove(filepath.Join(dir, pendingOverridesRejectedFile+".tmp")); err != nil {
		t.Fatalf("remove temp directory: %v", err)
	}
	mergePendingOverrides(state)
	if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
		t.Fatalf("claimed file still present after the retry: %v", err)
	}
	recorded := readRejectedArchive(t, dir)
	if len(recorded) != 1 || recorded[0].Key != "not-a-real-key" {
		t.Fatalf("rejected archive = %+v, want the single refusal", recorded)
	}
	if recorded[0].ClaimID == "" || recorded[0].Index != 1 {
		t.Fatalf("refusal not keyed by claim and index: %+v", recorded[0])
	}
	reloaded, err = loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if v, ok := reloaded.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("retry did not persist the value with its receipt: %q %v", v, ok)
	}
	if reloaded.appliedClaims == nil || len(reloaded.appliedClaims.Receipts) != 1 {
		t.Fatalf("receipts after the retry = %+v, want one", reloaded.appliedClaims)
	}

	// A start that finds nothing new must not append the same refusal twice.
	mergePendingOverrides(state)
	if got := readRejectedArchive(t, dir); len(got) != 1 {
		t.Fatalf("rejected archive after an idle merge = %+v, want the one entry", got)
	}
}

// An archive that cannot be read is not empty history. Treating the read error
// as "no earlier entries" overwrote the operator's earlier rejections with the
// new batch, and the batch was committed on top of that. Only a missing file is
// empty history.
func TestMergePendingOverrides_KeepsArchiveAndQueueWhenArchiveUnreadable(t *testing.T) {
	home, dir := queueTestHome(t)
	writePendingOverrides(t, home,
		`[{"op":"set","key":"proxy_url_max","value":"9"},{"op":"set","key":"not-a-real-key","value":"x"}]`)
	archive := filepath.Join(dir, pendingOverridesRejectedFile)
	if err := os.Mkdir(archive, 0o700); err != nil {
		t.Fatalf("plant unreadable archive: %v", err)
	}

	state := newControlState()
	mergePendingOverrides(state)

	if v, found := state.get("proxy_url_max"); !found || v != "9" {
		t.Fatalf("valid op not applied: %q %v", v, found)
	}
	claimPath := onlyClaimPath(t, dir)
	if ops := readPendingQueue(t, claimPath); len(ops) != 2 {
		t.Fatalf("claimed batch after an unreadable archive = %+v, want both ops kept", ops)
	}
	info, err := os.Stat(archive)
	if err != nil || !info.IsDir() {
		t.Fatalf("the existing archive was replaced: stat %v, isDir %v", err, err == nil && info.IsDir())
	}

	// Once the archive is readable again the refusal is recorded, the batch
	// is committed and the claimed file is removed.
	if err := os.Remove(archive); err != nil {
		t.Fatalf("remove archive directory: %v", err)
	}
	mergePendingOverrides(state)
	if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
		t.Fatalf("claimed file still present after the retry: %v", err)
	}
	recorded := readRejectedArchive(t, dir)
	if len(recorded) != 1 || recorded[0].Key != "not-a-real-key" {
		t.Fatalf("rejected archive = %+v, want the single refusal", recorded)
	}
}
