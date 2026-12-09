package main

import (
	"os"
	"testing"
)

// The socket write and the queue write are ordered by the queue lock: a
// mutation drains the queued backlog under that lock before it applies its own
// value, so a queued value is always older than the value the socket
// acknowledges, and a restart can never replay it over.
func TestSocketSetDrainsTheQueueBeforeItApplies(t *testing.T) {
	_, dir := queueTestHome(t)
	path := writeQueueFile(t, dir, `[{"op":"set","key":"proxy_url_max","value":"7"}]`)

	state := newControlState()
	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "11"})
	if !resp.OK {
		t.Fatalf("set was refused over a queued value: %+v", resp)
	}
	if v, ok := state.get("proxy_url_max"); !ok || v != "11" {
		t.Fatalf("live value after the set = %q (%v), want 11", v, ok)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the queue survived the mutation that drained it: %v", err)
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 0 {
		t.Fatalf("claimed files after the mutation = %+v (err %v), want none", claims, err)
	}

	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "11" {
		t.Fatalf("restart replayed the older queued value: %q (%v), want 11", v, ok)
	}
}

// A batch a crash left claimed is drained by the next mutation, not replayed
// over it later: the claim is finalized (receipt and all) before the socket
// value lands, so the file is gone and the restart keeps the socket value.
func TestSocketSetDrainsAClaimedFileBeforeItApplies(t *testing.T) {
	_, dir := queueTestHome(t)
	path := writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"queued-1"}]`)

	// Claim the queue the way the merge does, then stop: this is the state a
	// crash between the claim and the commit leaves on disk.
	release, err := acquirePendingOverridesLock(path)
	if err != nil {
		t.Fatalf("lock queue: %v", err)
	}
	claim, err := claimControlQueue(path, nil, nil)
	release()
	if err != nil {
		t.Fatalf("claim queue: %v", err)
	}

	state := newControlState()
	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "node_name", Value: "socket-2"})
	if !resp.OK {
		t.Fatalf("set over a claimed batch was refused: %+v", resp)
	}
	if v, ok := state.get("node_name"); !ok || v != "socket-2" {
		t.Fatalf("live value after the set = %q (%v), want socket-2", v, ok)
	}
	if _, err := os.Stat(claim.Path); !os.IsNotExist(err) {
		t.Fatalf("the claimed batch the mutation drained is still on disk: %v", err)
	}

	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("node_name"); !ok || v != "socket-2" {
		t.Fatalf("restart replayed the drained value: %q (%v), want socket-2", v, ok)
	}
}

// The clear path is a mutation too: it drains the queued value for the key it
// clears, so the restart does not resurrect it.
func TestSocketClearDrainsTheQueueFirst(t *testing.T) {
	_, dir := queueTestHome(t)
	path := writeQueueFile(t, dir, `[{"op":"set","key":"proxy_url_refresh","value":"900s"}]`)

	state := newControlState()
	resp := handleControlRequest(state, controlRequest{Cmd: "clear", Key: "proxy_url_refresh"})
	if !resp.OK {
		t.Fatalf("clear was refused over a queued value: %+v", resp)
	}
	if v, ok := state.get("proxy_url_refresh"); ok {
		t.Fatalf("cleared key is still set to %q", v)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the queue survived the clear that drained it: %v", err)
	}

	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("proxy_url_refresh"); ok {
		t.Fatalf("restart resurrected the cleared key as %q", v)
	}
}

// The audit switch shares the mutation class, so it drains too: a queued audit
// value cannot be replayed over the switch on the next start.
func TestSocketAuditSwitchDrainsTheQueueFirst(t *testing.T) {
	_, dir := queueTestHome(t)
	path := writeQueueFile(t, dir, `[{"op":"set","key":"proxy_audit","value":"off"}]`)
	// The live audit switch is process-wide; a stub keeps it out of later tests.
	stubLiveSideEffect(t)

	state := newControlState()
	resp := handleControlRequest(state, controlRequest{Cmd: "audit", Action: "on"})
	if !resp.OK {
		t.Fatalf("audit switch was refused over a queued value: %+v", resp)
	}
	if v, ok := state.get("proxy_audit"); !ok || v != "on" {
		t.Fatalf("proxy_audit after the switch = %q (%v), want on", v, ok)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the queue survived the audit switch that drained it: %v", err)
	}

	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("proxy_audit"); !ok || v != "on" {
		t.Fatalf("restart replayed the older queued audit value: %q (%v), want on", v, ok)
	}
}
