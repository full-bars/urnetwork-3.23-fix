package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// countQueueNotices replaces the queue-problem log with a counter for one test.
func countQueueNotices(t *testing.T) func() []string {
	t.Helper()
	orig := controlQueueNotice
	var lines []string
	controlQueueNotice = func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() { controlQueueNotice = orig })
	return func() []string {
		out := make([]string, len(lines))
		copy(out, lines)
		return out
	}
}

// A claimed file that is provably malformed holds no value, so it blocks
// nothing: it stays on disk, it is reported once per process even though every
// drain sees it, and the fresh queue behind it is applied in its turn.
func TestMalformedClaimedFileBlocksNothing(t *testing.T) {
	_, dir := queueTestHome(t)
	badPath := controlClaimPath(dir, 1, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if err := os.WriteFile(badPath, []byte("{not a batch"), 0o600); err != nil {
		t.Fatalf("write malformed claim: %v", err)
	}
	writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"after-the-garbage"}]`)
	notices := countQueueNotices(t)

	state := newControlState()
	mergePendingOverrides(state)
	if v, ok := state.get("node_name"); !ok || v != "after-the-garbage" {
		t.Fatalf("the fresh queue behind a malformed claim was not applied: %q (%v)", v, ok)
	}
	if _, err := os.Stat(badPath); err != nil {
		t.Fatalf("the malformed claimed file was removed: %v", err)
	}
	if got := notices(); len(got) != 1 {
		t.Fatalf("queue notices = %q, want one line for the malformed file", got)
	}

	// Two more drains (one per socket mutation) must not repeat the line, and
	// the mutations must land.
	for _, kv := range [][2]string{{"node_name", "second"}, {"node_name", "third"}} {
		if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: kv[0], Value: kv[1]}); !resp.OK {
			t.Fatalf("set %s=%s was refused over a malformed claim: %+v", kv[0], kv[1], resp)
		}
	}
	if got := notices(); len(got) != 1 {
		t.Fatalf("the malformed file was reported again on later drains: %q", got)
	}

	// A restart is a new process: the file is still malformed, so it is
	// reported once again.
	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	notices = countQueueNotices(t)
	mergePendingOverrides(restarted)
	if got := notices(); len(got) != 1 {
		t.Fatalf("a restart reported the malformed file %d time(s), want 1", len(got))
	}
	if v, ok := restarted.get("node_name"); !ok || v != "third" {
		t.Fatalf("restart value = %q (%v), want third", v, ok)
	}
}

// A claimed file that cannot be proven applied (it parses, but its sequence is
// below the persisted high-water mark and no receipt matches it) may hold a
// value, so nothing newer is applied over it. It still blocks no mutation and
// never stops the provider: the socket write lands and supersedes the queued
// value for its own key.
func TestUnprovableClaimedFileBlocksTheQueueNotMutations(t *testing.T) {
	_, dir := queueTestHome(t)
	const id = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	envelope := controlStateEnvelope{Version: 2, Values: map[string]string{},
		AppliedClaims: &controlAppliedClaims{HighWater: 1}}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("encode envelope: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "provider_state.json"), encoded, 0o600); err != nil {
		t.Fatalf("write state: %v", err)
	}
	claimPath := controlClaimPath(dir, 1, id)
	if err := os.WriteFile(claimPath, []byte(`[{"op":"set","key":"proxy_url_max","value":"5"}]`), 0o600); err != nil {
		t.Fatalf("write claim: %v", err)
	}
	queuePath := writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"queued"}]`)
	notices := countQueueNotices(t)

	state, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(state)
	if v, ok := state.get("proxy_url_max"); ok {
		t.Fatalf("an unprovable batch was applied as %q", v)
	}
	if v, ok := state.get("node_name"); ok {
		t.Fatalf("a newer queued op was applied over the unprovable batch as %q", v)
	}
	if _, err := os.Stat(claimPath); err != nil {
		t.Fatalf("the unprovable claimed file was removed: %v", err)
	}

	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "node_name", Value: "socket"}); !resp.OK {
		t.Fatalf("set was refused because the queue could not be proven: %+v", resp)
	}
	if v, ok := state.get("node_name"); !ok || v != "socket" {
		t.Fatalf("live value = %q (%v), want socket", v, ok)
	}
	if _, err := os.Stat(queuePath); !os.IsNotExist(err) {
		t.Fatalf("the queue op for the mutated key survived the supersession: %v", err)
	}
	if got := notices(); len(got) != 1 {
		t.Fatalf("queue notices = %q, want one line for the unprovable file", got)
	}

	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(restarted)
	if v, ok := restarted.get("node_name"); !ok || v != "socket" {
		t.Fatalf("restart value = %q (%v), want socket", v, ok)
	}
	if v, ok := restarted.get("proxy_url_max"); ok {
		t.Fatalf("restart applied the unprovable batch as %q", v)
	}
}
