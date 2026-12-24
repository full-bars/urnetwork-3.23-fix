package main

import (
	"testing"

	connect "github.com/urnetwork/connect"
)

func TestSendWindowPeerLimitKeyIsLiveOnOrOff(t *testing.T) {
	const key = "send_window_peer_limit"
	if needsRestart(key) {
		t.Errorf("%s must be live", key)
	}
	for _, v := range []string{"on", "off"} {
		if err := validateControlValue(key, v); err != nil {
			t.Errorf("%s=%s: %v", key, v, err)
		}
	}
	if err := validateControlValue(key, "count"); err == nil {
		t.Errorf("%s=count accepted", key)
	}
}

// The peer window clamp is on by default, a persisted off wins, clearing
// returns to on, and a live set changes running sequences without a restart.
func TestSendWindowPeerLimitKeyIsOnByDefaultAndLive(t *testing.T) {
	withTempHome(t)
	t.Cleanup(func() { connect.SetSendWindowPeerLimit(true) })
	connect.SetSendWindowPeerLimit(false)

	applyPersistedRuntimeTuning(newControlState())
	if !connect.SendWindowPeerLimitEnabled() {
		t.Fatal("on with nothing persisted")
	}

	state := newControlState()
	if err := state.set("send_window_peer_limit", "off"); err != nil {
		t.Fatal(err)
	}
	applyPersistedRuntimeTuning(state)
	if connect.SendWindowPeerLimitEnabled() {
		t.Fatal("persisted off was not applied")
	}
	if err := applyLiveDefault("send_window_peer_limit"); err != nil {
		t.Fatal(err)
	}
	if !connect.SendWindowPeerLimitEnabled() {
		t.Fatal("clearing the key did not return to on")
	}

	live := newControlState()
	resp := handleControlRequest(live, controlRequest{Cmd: "set", Key: "send_window_peer_limit", Value: "off"})
	if !resp.OK || resp.NeedsRestart {
		t.Fatalf("live set off: %+v", resp)
	}
	if connect.SendWindowPeerLimitEnabled() {
		t.Fatal("live off did not reach running sequences")
	}
}
