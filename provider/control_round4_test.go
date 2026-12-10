package main

import (
	"os"
	"testing"
)

// A drain that stops at a claim it cannot commit leaves every newer claim
// unprocessed. When the claim it stops at holds no ops, nothing is recorded as
// unapplied, and the socket write that follows must still supersede the newer
// claims or they replay over it.
func TestEmptyClaimThatStopsTheDrainStillSupersedesNewerClaims(t *testing.T) {
	for name, empty := range map[string]string{"empty array": `[]`, "null": `null`} {
		t.Run(name, func(t *testing.T) {
			_, dir := queueTestHome(t)
			stubLiveSideEffect(t)
			first := controlClaimPath(dir, 1, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
			if err := os.WriteFile(first, []byte(empty), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(controlClaimPath(dir, 2, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
				[]byte(`[{"op":"set","key":"node_name","value":"old"}]`), 0o600); err != nil {
				t.Fatal(err)
			}
			// The first claim cannot be committed during the socket write.
			controlClaimStageHook = func(stage string, claim *controlClaimFile) error {
				if stage == controlClaimAfterApply && claim.Seq == 1 {
					return os.ErrPermission
				}
				return nil
			}
			t.Cleanup(func() { controlClaimStageHook = nil })

			state := newControlState()
			if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "node_name", Value: "new"}); !resp.OK {
				t.Fatalf("set was refused: %+v", resp)
			}

			controlClaimStageHook = nil
			restarted, err := loadControlState()
			if err != nil {
				t.Fatalf("loadControlState: %v", err)
			}
			mergePendingOverrides(restarted)
			if v, _ := restarted.get("node_name"); v != "new" {
				t.Fatalf("node_name after the restart = %q, want the acknowledged %q", v, "new")
			}
		})
	}
}
