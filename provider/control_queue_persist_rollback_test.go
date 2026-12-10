package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A mutation whose own save fails must not keep the supersession record it made
// before the save: the record would outlive a value nobody wrote, and a later
// successful save would then drop the queued op without a replacement.
func TestFailedSocketPersistDropsItsSupersessionRecords(t *testing.T) {
	_, dir := queueTestHome(t)
	calls := stubLiveSideEffect(t)
	writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"queued"}]`)

	// A directory where provider_state.json belongs makes every persist fail
	// deterministically, without depending on permissions.
	statePath := filepath.Join(dir, "provider_state.json")
	if err := os.Mkdir(statePath, 0o700); err != nil {
		t.Fatalf("plant state path directory: %v", err)
	}

	state := newControlState()
	mergePendingOverrides(state)
	if v, ok := state.get("node_name"); ok {
		t.Fatalf("a batch that could not be persisted was applied as %q", v)
	}

	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "node_name", Value: "refused"})
	if resp.OK {
		t.Fatal("set succeeded although the state file could not be written")
	}
	if v, ok := state.get("node_name"); ok {
		t.Fatalf("failed set left the value in memory as %q", v)
	}
	if len(state.superseded) != 0 {
		t.Fatalf("failed set kept supersession records: %+v", state.superseded)
	}

	// With the state dir writable again, the queued value is applied first (it
	// was never superseded) and the newer socket value wins.
	if err := os.Remove(statePath); err != nil {
		t.Fatalf("clear planted state path: %v", err)
	}
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "node_name", Value: "accepted"}); !resp.OK {
		t.Fatalf("set after the state dir recovered was refused: %+v", resp)
	}
	var order []string
	for _, call := range calls() {
		if call.Key == "node_name" {
			order = append(order, call.Value)
		}
	}
	if len(order) < 2 || order[len(order)-2] != "queued" || order[len(order)-1] != "accepted" {
		t.Fatalf("live applies for node_name = %v, want the queued value then accepted", order)
	}
	if v, ok := state.get("node_name"); !ok || v != "accepted" {
		t.Fatalf("final value = %q (%v), want accepted", v, ok)
	}
}
