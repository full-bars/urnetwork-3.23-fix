package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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

// at and claim_id are read back from the archive too, so a damaged entry must
// not push the file past the 4 MiB urnet-tools reads. A real claim id stays
// whole, or a retried batch would archive its refusals twice.
func TestRejectedArchiveBoundsTimestampAndClaimID(t *testing.T) {
	const readerLimit = 4 << 20
	dir := t.TempDir()
	archive := filepath.Join(dir, pendingOverridesRejectedFile)
	huge := strings.Repeat("\x01", 500<<10)
	old, err := json.Marshal([]rejectedPendingOverride{
		{Op: "set", Key: "node_name", Reason: "r", At: huge, ClaimID: "t"},
		{Op: "set", Key: "node_name", Reason: "r", At: "t", ClaimID: huge},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, old, 0o600); err != nil {
		t.Fatal(err)
	}
	const id = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	entry := rejectedPendingOverride{Op: "set", Key: "node_name", Reason: "r", At: "2026-12-09T00:00:00Z", ClaimID: id}
	for attempt := 0; attempt < 2; attempt++ {
		if err := recordRejectedPendingOverrides(filepath.Join(dir, controlQueueFile), []rejectedPendingOverride{entry}); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > readerLimit {
		t.Fatalf("archive is %d bytes, past the %d byte reader limit", len(data), readerLimit)
	}
	var kept []rejectedPendingOverride
	if err := json.Unmarshal(data, &kept); err != nil {
		t.Fatal(err)
	}
	if len(kept) != 3 {
		t.Fatalf("kept %d entries, want the two old ones and one new one", len(kept))
	}
	if got := kept[2]; got.ClaimID != id || got.At != entry.At {
		t.Fatalf("new entry = %+v, want its claim id and timestamp whole", got)
	}
}
