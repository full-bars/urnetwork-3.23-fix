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

// A refused op must not vanish with the batch, but its archive is a record, not
// a gate: when the archive cannot be written the batch still commits with its
// receipt, so a permanently unwritable archive cannot block every later CLI
// value. applyPendingControlOps logs each refused op with its reason; the
// archive stays absent because its write failed.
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
	if _, err := os.Stat(queue); !os.IsNotExist(err) {
		t.Fatalf("the queue was not claimed: %v", err)
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 1 {
		t.Fatalf("claims after the commit = %+v (err %v), want the one kept for its refusal", claims, err)
	}
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if v, ok := reloaded.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("the committed batch was not persisted: %q %v", v, ok)
	}
	if reloaded.appliedClaims == nil || len(reloaded.appliedClaims.Receipts) != 1 {
		t.Fatalf("receipts after the commit = %+v, want one", reloaded.appliedClaims)
	}
	if _, err := os.Stat(filepath.Join(dir, pendingOverridesRejectedFile)); !os.IsNotExist(err) {
		t.Fatalf("the archive was written despite the planted failure: %v", err)
	}

	// Clear the obstruction: the next drain archives the refusal, removes the
	// claimed file, and does not replay its value (the receipt proved it landed).
	if err := os.Remove(filepath.Join(dir, pendingOverridesRejectedFile+".tmp")); err != nil {
		t.Fatalf("remove temp directory: %v", err)
	}
	mergePendingOverrides(state)
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("retry changed the value to %q (%v)", v, ok)
	}
	recorded := readRejectedArchive(t, dir)
	if len(recorded) != 1 || recorded[0].Key != "not-a-real-key" {
		t.Fatalf("rejected archive = %+v, want the single refusal", recorded)
	}
	if recorded[0].ClaimID == "" || recorded[0].Index != 1 {
		t.Fatalf("refusal not keyed by claim and index: %+v", recorded[0])
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 0 {
		t.Fatalf("claims after the archive = %+v (err %v), want none", claims, err)
	}

	// A start that finds nothing new must not append the same refusal twice.
	mergePendingOverrides(state)
	if got := readRejectedArchive(t, dir); len(got) != 1 {
		t.Fatalf("rejected archive after an idle merge = %+v, want the one entry", got)
	}
}

// An archive that cannot be read is not empty history, and it is not a gate
// either: the batch commits with its receipt and the archive is left untouched.
// Treating the read error as "no earlier entries" used to overwrite the
// operator's rejections, and refusing to commit used to wedge the queue.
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
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 1 {
		t.Fatalf("claims after the commit = %+v (err %v), want the one kept for its refusal", claims, err)
	}
	info, err := os.Stat(archive)
	if err != nil || !info.IsDir() {
		t.Fatalf("the existing archive was replaced: stat %v, isDir %v", err, err == nil && info.IsDir())
	}
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if v, ok := reloaded.get("proxy_url_max"); !ok || v != "9" {
		t.Fatalf("the committed batch was not persisted: %q %v", v, ok)
	}
	if reloaded.appliedClaims == nil || len(reloaded.appliedClaims.Receipts) != 1 {
		t.Fatalf("receipts after the commit = %+v, want one", reloaded.appliedClaims)
	}

	// Once the archive path is usable the refusal lands and the kept file goes;
	// the value does not replay.
	if err := os.Remove(archive); err != nil {
		t.Fatalf("remove archive directory: %v", err)
	}
	mergePendingOverrides(state)
	if v, ok := state.get("proxy_url_max"); !ok || v != "9" {
		t.Fatalf("the archived batch replayed the value as %q (%v)", v, ok)
	}
	recorded := readRejectedArchive(t, dir)
	if len(recorded) != 1 || recorded[0].Key != "not-a-real-key" {
		t.Fatalf("rejected archive = %+v, want the single refusal", recorded)
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 0 {
		t.Fatalf("claims after the archive = %+v (err %v), want none", claims, err)
	}
}
