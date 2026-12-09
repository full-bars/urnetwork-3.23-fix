package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// appendQueuedOpToFile appends ops to pending_overrides.json the way
// urnet-tools does when the control socket is unreachable: read the file,
// append, re-encode, all under the queue's cross-process lock.
func appendQueuedOpToFile(t *testing.T, path string, ops ...pendingOp) {
	t.Helper()
	release, err := acquirePendingOverridesLock(path)
	if err != nil {
		t.Fatalf("lock queue: %v", err)
	}
	defer release()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read queue: %v", err)
	}
	var existing []pendingOp
	if err := json.Unmarshal(data, &existing); err != nil {
		t.Fatalf("parse queue: %v", err)
	}
	encoded, err := json.MarshalIndent(append(existing, ops...), "", "  ")
	if err != nil {
		t.Fatalf("encode queue: %v", err)
	}
	if err := os.WriteFile(path, append(encoded, '\n'), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}
}

// The merge marks a queue stuck when it can neither archive its refusals nor
// rewrite the queue down to them. A CLI command whose socket write got ENOENT
// can still append to that queue, and the recovery write used to replace the
// file with the refused ops alone, silently dropping the acknowledged queued
// command. The retry must re-read the queue and keep everything the merge did
// not apply: the refused ops plus the appended command.
func TestStuckQueueRetryKeepsACommandAppendedAfterTheMerge(t *testing.T) {
	home := withTempHome(t)
	path := writePendingOverrides(t, home, `[
		{"op":"set","key":"proxy_url_max","value":"7"},
		{"op":"set","key":"not-a-real-key","value":"x"}
	]`)
	plantQueueWriteFailures(t, home, path)

	state := newControlState()
	mergePendingOverrides(state)
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("merge did not apply the valid op: %q %v", v, ok)
	}

	// urnet-tools could not reach the socket, so it queued its command after
	// the merge read the file. The merge never saw this op.
	appendQueuedOpToFile(t, path, pendingOp{Op: "set", Key: "proxy_url_max", Value: "13"})
	if ops := readQueuedOps(t, path); len(ops) != 3 {
		t.Fatalf("queue after the append = %+v, want the two merged ops plus the new one", ops)
	}

	// The state dir is still unwritable: the mutation is refused and the
	// appended command stays in the queue, untouched.
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "ramlogs", Value: "off"}); resp.OK {
		t.Fatal("set was accepted while the queue could not be saved")
	}
	ops := readQueuedOps(t, path)
	if len(ops) != 3 || ops[2].Key != "proxy_url_max" || ops[2].Value != "13" {
		t.Fatalf("queue while the retry keeps failing = %+v, want the appended command still in it", ops)
	}

	// Fix the state dir. The next mutation retries and recovers: the refused
	// op and the appended command stay queued, the op the merge applied goes.
	clearQueueWriteFailures(t, home, path)
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "ramlogs", Value: "off"}); !resp.OK {
		t.Fatalf("set after the state dir recovered was refused: %+v", resp)
	}
	ops = readQueuedOps(t, path)
	if len(ops) != 2 {
		t.Fatalf("queue after recovery = %+v, want the refused op and the appended command", ops)
	}
	if ops[0].Op != "set" || ops[0].Key != "not-a-real-key" {
		t.Fatalf("queue after recovery starts with %+v, want the refused op", ops[0])
	}
	if ops[1].Op != "set" || ops[1].Key != "proxy_url_max" || ops[1].Value != "13" {
		t.Fatalf("queue after recovery = %+v, want the appended command last", ops)
	}
	for _, op := range ops {
		if op.Key == "proxy_url_max" && op.Value == "7" {
			t.Fatalf("recovery kept the op the merge already applied: %+v", ops)
		}
	}

	// A later start runs the queue and applies the appended command, not the
	// value this process had already committed.
	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "13" {
		t.Fatalf("restart proxy_url_max = %q (%v), want the appended 13", v, ok)
	}
}

// If the queue head is not the ops the merge consumed, the applied ops cannot
// be told apart from new ones. The retry must refuse rather than guess, and
// leave the file untouched: dropping the wrong op loses an acknowledged
// setting, and rewriting a file another writer owns is worse than a refusal
// that names it.
func TestStuckQueueRetryLeavesTheQueueAloneWhenItsHeadChanged(t *testing.T) {
	home := withTempHome(t)
	path := writePendingOverrides(t, home, `[
		{"op":"set","key":"proxy_url_max","value":"7"},
		{"op":"set","key":"not-a-real-key","value":"x"}
	]`)
	plantQueueWriteFailures(t, home, path)

	state := newControlState()
	mergePendingOverrides(state)
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("merge did not apply the valid op: %q %v", v, ok)
	}

	// Something other than a pure append replaced the queue after the merge
	// read it, so its head no longer matches what this process consumed.
	foreign := `[{"op":"set","key":"proxy_url_max","value":"21"}]`
	if err := os.WriteFile(path, []byte(foreign), 0o600); err != nil {
		t.Fatalf("replace queue: %v", err)
	}
	clearQueueWriteFailures(t, home, path)

	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "ramlogs", Value: "off"})
	if resp.OK {
		t.Fatal("set was accepted although the queue head no longer matched the merge")
	}
	if !strings.Contains(resp.Error, path) || !strings.Contains(resp.Error, "changed since the merge read it") {
		t.Fatalf("refusal %q does not say the queue changed under the merge", resp.Error)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read queue: %v", err)
	}
	if string(data) != foreign {
		t.Fatalf("queue was rewritten despite the head mismatch: %s", data)
	}
	if v, ok := state.get("ramlogs"); ok {
		t.Fatalf("refused set reached the state as %q", v)
	}
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("live value after the refusal = %q (%v), want 7", v, ok)
	}
}
