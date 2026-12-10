package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// When the claim namespace cannot be listed, a socket mutation cannot prove
// that no older unapplied claim survives it. Acknowledging the write then would
// let that claim overwrite the acknowledged value at the next start, so the one
// mutation is refused and nothing is persisted for it.
func TestReadDirFailureRefusesTheSocketMutation(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs a non-root user for the EACCES on the state directory")
	}
	if runtime.GOOS == "windows" {
		t.Skip("directory modes do not deny ReadDir on Windows")
	}
	_, dir := queueTestHome(t)
	stubLiveSideEffect(t)
	claim := controlClaimPath(dir, 1, "00112233445566778899aabbccddeeff")
	if err := os.WriteFile(claim, []byte(`[{"op":"set","key":"node_name","value":"old"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	state := newControlState()
	// Write and execute, no read: the claim file stays readable and renamable,
	// only the directory listing fails.
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "node_name", Value: "new"})
	_ = os.Chmod(dir, 0o700)
	if resp.OK {
		t.Fatalf("socket set was acknowledged while the claim namespace could not be listed and an unapplied claim survived")
	}
	if !strings.Contains(resp.Error, controlQueueFile) || !strings.Contains(resp.Error, dir) {
		t.Fatalf("refusal does not name the queue file and the state directory: %q", resp.Error)
	}
	if v, ok := state.get("node_name"); ok {
		t.Errorf("refused mutation changed memory: node_name=%q", v)
	}
	if _, err := os.Stat(filepath.Join(dir, "provider_state.json")); err == nil {
		t.Errorf("refused mutation persisted a state file")
	}
	// Nothing was acknowledged, so the older claim still applies on the next
	// start: an operator who saw the refusal knows the value did not land.
	restarted, err := loadControlState()
	if err != nil {
		t.Fatal(err)
	}
	mergePendingOverrides(restarted)
	if v, _ := restarted.get("node_name"); v != "old" {
		t.Errorf("after the refused write the claimed node_name=%q, want the unacknowledged old claim to apply", v)
	}
}
