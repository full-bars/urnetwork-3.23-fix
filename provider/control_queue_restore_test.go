package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The reviewer's case: a refused set whose own persist fails must not take the
// queued value the drain's rewrite removed with it.
func TestFreshQueueValueSurvivesAFailedSocketPersist(t *testing.T) {
	_, dir := queueTestHome(t)
	writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"a"},{"op":"set","key":"not-a-real-key","value":"x"}]`)
	plantArchiveWriteFailure(t, dir)
	state := newControlState()
	mergePendingOverrides(state) // the claimed batch is kept for its refusal
	if err := appendQueuedOpLikeClient(filepath.Join(dir, controlQueueFile), pendingOp{Op: "set", Key: "proxy_url_max", Value: "5"}); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, "provider_state.json")
	if err := os.Remove(statePath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Mkdir(statePath, 0o700); err != nil {
		t.Fatal(err)
	}
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "9"}); resp.OK {
		t.Fatal("set succeeded with an unwritable state file")
	}
	_ = os.Remove(statePath)
	clearArchiveWriteFailure(t, dir)
	restarted, err := loadControlState()
	if err != nil {
		t.Fatal(err)
	}
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "5" {
		t.Errorf("queued proxy_url_max=5 lost: the refused set 9 removed it from the queue; got %q %v", v, ok)
	}
}

// The drain stopped at an unprovable claim, so the fresh queue is still a file.
// The mutation supersedes the fresh queue's op for its key, then its own
// persist fails. The rewrite must be undone: the queued value was the newest
// value the provider had and the mutation never landed.
func TestFreshQueueRewriteIsUndoneWhenTheSocketPersistFails(t *testing.T) {
	_, dir := queueTestHome(t)
	// An unprovable claim stops the drain before the fresh queue, so the fresh
	// queue is rewritten rather than claimed.
	claimPath := controlClaimPath(dir, 1, "00112233445566778899aabbccddeeff")
	if err := os.WriteFile(claimPath, []byte(`[{"op":"set","key":"proxy_url_max","value":"7"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	state := newControlState()
	state.appliedClaims = &controlAppliedClaims{HighWater: 1}
	if err := state.persist(); err != nil {
		t.Fatal(err)
	}
	writeQueueFile(t, dir, `[{"op":"set","key":"proxy_url_max","value":"5"}]`)

	statePath := filepath.Join(dir, "provider_state.json")
	if err := os.Remove(statePath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Mkdir(statePath, 0o700); err != nil {
		t.Fatal(err)
	}
	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "9"})
	if resp.OK {
		t.Fatal("set succeeded with an unwritable state file")
	}
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}

	queued := readQueuedProxyMax(t, dir)
	if queued != "5" {
		t.Fatalf("the failed change lost the queued proxy_url_max=5: queue now holds %q", queued)
	}

	// With the unprovable claim out of the way, the restored queue applies the
	// value the operator queued, and the failed set's 9 never existed.
	if err := os.Remove(claimPath); err != nil {
		t.Fatal(err)
	}
	restarted, err := loadControlState()
	if err != nil {
		t.Fatal(err)
	}
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "5" {
		t.Fatalf("restored queue applied %q (%v), want the queued 5", v, ok)
	}
}

// readQueuedProxyMax returns the proxy_url_max value the fresh queue holds.
func readQueuedProxyMax(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, controlQueueFile))
	if err != nil {
		t.Fatalf("read queue: %v", err)
	}
	var ops []pendingOp
	if err := json.Unmarshal(data, &ops); err != nil {
		t.Fatalf("parse queue: %v", err)
	}
	for _, op := range ops {
		if op.Key == "proxy_url_max" {
			return op.Value
		}
	}
	return ""
}
