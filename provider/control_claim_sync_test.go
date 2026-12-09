package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// The claim rename succeeds but the directory sync after it fails. The claim
// exists under its claimed name, so it must be treated as claimed and applied
// before the socket write that follows: reporting the claim as failed left the
// older queued value on disk to replay over the acknowledged socket value.
func TestClaimSyncFailureKeepsTheClaim(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs a non-root user for the EACCES on open(dir)")
	}
	if runtime.GOOS == "windows" {
		t.Skip("directory permissions do not behave the same on Windows")
	}
	_, dir := queueTestHome(t)
	stubLiveSideEffect(t)
	writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"queued"}]`)

	orig := controlClaimRename
	controlClaimRename = func(from, to string) error {
		if err := os.Rename(from, to); err != nil {
			return err
		}
		// open(dir) now fails, so the sync after the rename fails too. The
		// rename itself has happened.
		return os.Chmod(filepath.Dir(to), 0o300)
	}
	t.Cleanup(func() { controlClaimRename = orig; os.Chmod(dir, 0o700) })

	state := newControlState()
	first := handleControlRequest(state, controlRequest{Cmd: "set", Key: "node_name", Value: "socket"})
	controlClaimRename = orig
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("restore dir mode: %v", err)
	}
	if !first.OK {
		t.Fatalf("set refused: %+v", first)
	}
	if v, _ := state.get("node_name"); v != "socket" {
		t.Fatalf("acknowledged node_name=socket was overwritten by the older queued value %q", v)
	}
	// A mutation on another key drains any backlog the first write left.
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "3"}); !resp.OK {
		t.Fatalf("second set refused: %+v", resp)
	}
	if v, _ := state.get("node_name"); v != "socket" {
		t.Fatalf("node_name = %q after the second drain, want the acknowledged socket value", v)
	}

	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(restarted)
	if v, _ := restarted.get("node_name"); v != "socket" {
		t.Fatalf("restart replayed the older queued node_name=%q over the acknowledged socket value", v)
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 0 {
		t.Fatalf("claims after the sync failure = %+v (err %v), want none", claims, err)
	}
}
