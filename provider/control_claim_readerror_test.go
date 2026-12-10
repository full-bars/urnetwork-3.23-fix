package main

import (
	"os"
	"runtime"
	"testing"
)

// A transient read error on an unapplied claimed file stops the plan with no
// ops to record, so the socket write used to record no supersession and the
// older value replayed once the file read again. The write now records the key
// against the highest claim sequence that exists or could exist, so the op is
// dead on replay without the file ever being read.
func TestTransientClaimReadErrorDoesNotReorder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs a non-root user for the EACCES on the claim file")
	}
	if runtime.GOOS == "windows" {
		t.Skip("file modes do not deny a read on Windows")
	}
	_, dir := queueTestHome(t)
	stubLiveSideEffect(t)
	claim := controlClaimPath(dir, 1, "00112233445566778899aabbccddeeff")
	if err := os.WriteFile(claim, []byte(`[{"op":"set","key":"node_name","value":"old"}]`), 0o600); err != nil {
		t.Fatalf("write claim: %v", err)
	}
	if err := os.Chmod(claim, 0o000); err != nil {
		t.Fatalf("make the claim unreadable: %v", err)
	}
	state := newControlState()
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "node_name", Value: "new"}); !resp.OK {
		t.Fatalf("set refused: %+v", resp)
	}
	// The write recorded the key against the claim's sequence, so the op is
	// dead even though the file could not be read when the write landed.
	if len(state.supersededKeys) != 1 || state.supersededKeys[0].Key != "node_name" || state.supersededKeys[0].Seq != 1 {
		t.Fatalf("superseded keys = %+v, want node_name after sequence 1", state.supersededKeys)
	}
	if err := os.Chmod(claim, 0o600); err != nil {
		t.Fatalf("restore the claim: %v", err)
	}
	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(restarted)
	if v, _ := restarted.get("node_name"); v != "new" {
		t.Fatalf("restart replayed the older queued node_name=%q over the acknowledged new", v)
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 0 {
		t.Fatalf("claims after the replay-blocked commit = %+v (err %v), want none", claims, err)
	}
	// The record is not needed once the file is gone, and the next drain drops
	// it so the envelope stays bounded.
	mergePendingOverrides(restarted)
	if len(restarted.supersededKeys) != 0 {
		t.Fatalf("superseded keys outlived their claimed file: %+v", restarted.supersededKeys)
	}
}
