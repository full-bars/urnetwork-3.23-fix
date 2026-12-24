package main

import (
	"testing"

	connect "github.com/urnetwork/connect"
)

func TestSendWindowGrowthKeyIsLiveOnOrOff(t *testing.T) {
	const key = "send_window_growth"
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

func TestSendWindowGrowthIsOffUnlessPersistedOn(t *testing.T) {
	t.Cleanup(func() { connect.SetSendWindowGrowth(false) })

	applyPersistedRuntimeTuning(newControlState())
	if connect.SendWindowGrowthEnabled() {
		t.Fatal("on with nothing persisted")
	}

	state := newControlState()
	if err := state.set("send_window_growth", "on"); err != nil {
		t.Fatal(err)
	}
	applyPersistedRuntimeTuning(state)
	if !connect.SendWindowGrowthEnabled() {
		t.Fatal("persisted on was not applied")
	}
	if err := applyLiveDefault("send_window_growth"); err != nil {
		t.Fatal(err)
	}
	if connect.SendWindowGrowthEnabled() {
		t.Fatal("clearing the key left it on")
	}
}
