package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A refused op whose archive cannot be written must not hold the batch in
// memory and re-run its live effects on every later drain. The batch commits
// once, with its receipt, and its claimed file stays as the record of the
// refusal a later drain archives. The receipt stops a replay, so a permanently
// unwritable archive cannot double an effect or block a later CLI value.
func TestQueuedBatchCommitsWhenItsRefusalArchiveCannotBeWritten(t *testing.T) {
	_, dir := queueTestHome(t)
	calls := stubLiveSideEffect(t)
	writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"q1"},{"op":"set","key":"not-a-real-key","value":"x"}]`)
	plantArchiveWriteFailure(t, dir)

	state := newControlState()
	applyMergedOverrideEffects(state, mergePendingOverrides(state))
	for _, v := range []string{"3", "4"} {
		if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: v}); !resp.OK {
			t.Fatalf("set refused: %+v", resp)
		}
	}
	n := 0
	for _, c := range calls() {
		if c.Key == "node_name" && c.Value == "q1" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("queued op's live effect ran %d time(s), want exactly once", n)
	}
	disk, err := loadControlState()
	if err != nil {
		t.Fatal(err)
	}
	v, _ := disk.get("node_name")
	if v != "q1" {
		t.Fatalf("node_name on disk = %q, want the committed q1", v)
	}
	if disk.appliedClaims == nil || len(disk.appliedClaims.Receipts) == 0 {
		t.Fatalf("batch value persisted without its receipt: %+v", disk.appliedClaims)
	}
	// The claim is kept until its refusal is archived; its receipt keeps a
	// replay impossible in the meantime.
	claims, err := listControlClaims(dir)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claims after the commit = %+v (err %v), want the one kept for its refusal", claims, err)
	}
	if _, err := os.Stat(filepath.Join(dir, pendingOverridesRejectedFile)); !os.IsNotExist(err) {
		t.Fatalf("the archive was written despite the planted failure: %v", err)
	}

	// A restart has nothing to replay: the batch landed exactly once.
	restarted, err := loadControlState()
	if err != nil {
		t.Fatal(err)
	}
	if applied := mergePendingOverrides(restarted); len(applied) != 0 {
		t.Fatalf("restart replayed %+v", applied)
	}
	if v, _ := restarted.get("node_name"); v != "q1" {
		t.Fatalf("restart node_name = %q, want q1", v)
	}
}
