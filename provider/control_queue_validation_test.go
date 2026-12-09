package main

import (
	"strings"
	"testing"
)

// A queued value the socket would refuse must not land through the queue: the
// next `get` would report it as set while its reader quietly fell back to the
// default. The op is refused and archived, exactly as the socket refuses it.
func TestQueuedInvalidValueIsRefusedAndArchived(t *testing.T) {
	home := withTempHome(t)
	state := newControlState()

	// The socket refuses this value, so the queue must too.
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "notanumber"}); resp.OK {
		t.Fatalf("the socket accepted proxy_url_max=notanumber: %+v", resp)
	}
	writePendingOverrides(t, home, `[{"op":"set","key":"proxy_url_max","value":"notanumber"}]`)
	if applied := mergePendingOverrides(state); len(applied) != 0 {
		t.Fatalf("the queue applied a value the socket refuses: %+v", applied)
	}
	if v, ok := state.get("proxy_url_max"); ok {
		t.Fatalf("proxy_url_max = %q in memory, want unset", v)
	}
	rejected := readRejectedFile(t, home)
	if len(rejected) != 1 {
		t.Fatalf("rejected entries = %d, want 1: %+v", len(rejected), rejected)
	}
	if rejected[0].Key != "proxy_url_max" || rejected[0].Value != "notanumber" || rejected[0].Op != "set" {
		t.Fatalf("rejected entry = %+v, want the queued proxy_url_max op", rejected[0])
	}
	if !strings.Contains(rejected[0].Reason, "non-negative integer") {
		t.Fatalf("rejected reason = %q, want the socket's validation message", rejected[0].Reason)
	}
}

// The socket caps a set value at maxControlSetValue; a larger value queued in
// the file must be refused the same way instead of landing on the next start.
func TestQueuedOversizedValueIsRefusedAndArchived(t *testing.T) {
	home := withTempHome(t)
	state := newControlState()
	oversized := strings.Repeat("a", maxControlSetValue+1)
	writePendingOverrides(t, home, `[{"op":"set","key":"node_name","value":"`+oversized+`"}]`)
	if applied := mergePendingOverrides(state); len(applied) != 0 {
		t.Fatalf("the queue applied a value larger than the socket's cap: %d op(s)", len(applied))
	}
	if v, ok := state.get("node_name"); ok {
		t.Fatalf("node_name = %d bytes in memory, want unset", len(v))
	}
	rejected := readRejectedFile(t, home)
	if len(rejected) != 1 {
		t.Fatalf("rejected entries = %d, want 1", len(rejected))
	}
	if !strings.Contains(rejected[0].Reason, "value too large") {
		t.Fatalf("rejected reason = %q, want the size cap", rejected[0].Reason)
	}
}
