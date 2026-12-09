package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Ordering between a queued value and a socket write is decided by the queue
// lock and recorded durably. Queue write then socket write: the socket value is
// newer, so the restart keeps it. The queued value for another key still
// applies, and a refused op does not, even when its archive cannot be written.
func TestSocketWriteAfterAQueueWriteWinsOnRestart(t *testing.T) {
	_, dir := queueTestHome(t)
	writeQueueFile(t, dir,
		`[{"op":"set","key":"proxy_url_max","value":"5"},{"op":"set","key":"node_name","value":"queued-1"},{"op":"set","key":"not-a-real-key","value":"x"}]`)
	plantArchiveWriteFailure(t, dir)

	state := newControlState()
	mergePendingOverrides(state)
	// The archive cannot be written, but the valid ops still commit with their
	// receipt: the refusal is logged and cannot hold the batch.
	if v, ok := state.get("proxy_url_max"); !ok || v != "5" {
		t.Fatalf("merge proxy_url_max = %q (%v), want the queued 5", v, ok)
	}
	if v, ok := state.get("node_name"); !ok || v != "queued-1" {
		t.Fatalf("merge did not apply the queued ops: %q %v", v, ok)
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 1 {
		t.Fatalf("claims after the commit = %+v (err %v), want the one kept for its refusal", claims, err)
	}

	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "7"}); !resp.OK {
		t.Fatalf("set after the queued batch was refused: %+v", resp)
	}

	// Restart: the socket value is newer than the queued 5, and the queued op
	// for the other key is still on disk.
	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("restart value = %q (%v), want the socket value 7", v, ok)
	}
	if v, ok := restarted.get("node_name"); !ok || v != "queued-1" {
		t.Fatalf("restart dropped the queued op for the other key: %q (%v)", v, ok)
	}

	// Once the archive can be written, the kept file's refusal lands and the
	// file is removed. Its value never replays: the receipt proved it landed.
	clearArchiveWriteFailure(t, dir)
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("the archived batch replayed a value: %q (%v)", v, ok)
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 0 {
		t.Fatalf("claims after the archive = %+v (err %v), want none", claims, err)
	}
	if recorded := readRejectedArchive(t, dir); len(recorded) != 1 || recorded[0].Value != "x" {
		t.Fatalf("archive = %+v, want the one refused op", recorded)
	}
}

// The reverse order: a socket write, then a queued value for the same key. The
// queue is newer, so the restart applies it over the socket value.
func TestQueueWriteAfterASocketWriteWinsOnRestart(t *testing.T) {
	_, dir := queueTestHome(t)

	state := newControlState()
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "7"}); !resp.OK {
		t.Fatalf("set was refused: %+v", resp)
	}
	path := filepath.Join(dir, controlQueueFile)
	if err := appendQueuedOpLikeClient(path, pendingOp{Op: "set", Key: "proxy_url_max", Value: "5"}); err != nil {
		t.Fatalf("queue the newer op: %v", err)
	}

	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "5" {
		t.Fatalf("restart value = %q (%v), want the newer queued 5", v, ok)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the queue was not consumed: %v", err)
	}
}

// The startup env seed folds the same supersession records, so a superseded
// profile op cannot seed URNETWORK_PROFILE before initGlog runs.
func TestSeedIgnoresASupersededQueuedProfile(t *testing.T) {
	_, dir := queueTestHome(t)
	const id = "00112233445566778899aabbccddeeff"

	envelope := controlStateEnvelope{
		Version: 2,
		Values:  map[string]string{"profile": "turbo"},
		Superseded: []supersededControlOp{
			{Seq: 1, ID: id, Index: 0, Key: "profile"},
		},
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("encode envelope: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "provider_state.json"), encoded, 0o600); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if err := os.WriteFile(controlClaimPath(dir, 1, id), []byte(`[{"op":"set","key":"profile","value":"lowmem"}]`), 0o600); err != nil {
		t.Fatalf("write claim: %v", err)
	}

	t.Setenv("URNETWORK_PROFILE", "")
	seedEnvFromControlState()
	if got := os.Getenv("URNETWORK_PROFILE"); got != "turbo" {
		t.Fatalf("URNETWORK_PROFILE seeded as %q, want turbo (a superseded op must not seed)", got)
	}
}
