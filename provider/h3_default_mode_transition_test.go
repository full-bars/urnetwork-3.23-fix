package main

import (
	"testing"

	"github.com/urnetwork/connect"
)

// TestH3ModeFollowsProxyTransitions pins the applied h3 MODE across proxy
// resolution changes. connect.H3Enabled alone cannot tell "off" from "direct".
func TestH3ModeFollowsProxyTransitions(t *testing.T) {
	oldState, oldStatus, oldApplied := globalControlState, currentProxyResolution(), h3AppliedSetting.Load()
	oldH3, oldOffer, oldSend := connect.H3Enabled(), connect.H3DatagramsEnabled(), connect.H3DatagramSendEnabled()
	t.Cleanup(func() {
		globalControlState = oldState
		proxyResolutionStatus.Store(oldStatus)
		h3AppliedSetting.Store(oldApplied)
		connect.SetH3Enabled(oldH3)
		connect.SetH3DatagramsEnabled(oldOffer)
		connect.SetH3DatagramSendEnabled(oldSend)
	})

	applied := func(t *testing.T, step, want string) {
		t.Helper()
		setting := h3AppliedSetting.Load()
		if setting == nil {
			t.Fatalf("%s: no h3 mode applied, want %s", step, want)
		}
		if got := setting.String(); got != want {
			t.Errorf("%s: h3=%s, want %s", step, got, want)
		}
	}

	for _, tc := range []struct {
		name, env, key        string
		directOnly, withProxy string
	}{
		{"unset", "", "", "on", "direct"},
		{"environment on", "on", "", "on", "on"},
		{"explicit off", "on", "off", "off", "off"},
		{"explicit direct", "", "direct", "direct", "direct"},
		{"explicit on", "", "on", "on", "on"},
		{"explicit auto", "", "auto", "auto", "auto"},
		{"explicit count", "", "5", "5", "5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("URNETWORK_H3", tc.env)
			globalControlState = newControlState()
			if tc.key != "" {
				if err := globalControlState.set("h3", tc.key); err != nil {
					t.Fatal(err)
				}
			}
			// what the startup control replay does before the first reload
			replay := func() {
				proxyResolutionStatus.Store(proxyResolutionPending)
				h3AppliedSetting.Store(nil)
				if err := applyLiveSideEffect("h3", resolveH3Mode(globalControlState, currentProxyResolution()).String()); err != nil {
					t.Fatal(err)
				}
			}

			replay()
			setProxyResolutionOK()
			applied(t, "fresh start with proxies", tc.withProxy)

			replay()
			setProxyResolutionStatus(proxyResolutionZeroValid, "")
			applied(t, "fresh start direct-only", tc.directOnly)
			setProxyResolutionOK()
			applied(t, "proxies added", tc.withProxy)
			setProxyResolutionStatus(proxyResolutionZeroValid, "")
			applied(t, "proxies removed", tc.directOnly)
			setProxyResolutionStatus(proxyResolutionEmpty, "")
			applied(t, "source gone empty", tc.withProxy)
		})
	}
}

// TestH3ClearedKeyMatchesRestart checks that unsetting h3 applies the mode a
// restart would settle on.
func TestH3ClearedKeyMatchesRestart(t *testing.T) {
	oldStatus, oldApplied, oldH3 := currentProxyResolution(), h3AppliedSetting.Load(), connect.H3Enabled()
	t.Cleanup(func() {
		proxyResolutionStatus.Store(oldStatus)
		h3AppliedSetting.Store(oldApplied)
		connect.SetH3Enabled(oldH3)
	})
	t.Setenv("URNETWORK_H3", "")

	for _, tc := range []struct {
		name       string
		resolution int32
		want       string
	}{
		{"direct-only", proxyResolutionZeroValid, "on"},
		{"with proxies", proxyResolutionOK, "direct"},
	} {
		proxyResolutionStatus.Store(tc.resolution)
		if err := applyLiveDefault("h3"); err != nil {
			t.Fatal(err)
		}
		if got := h3AppliedSetting.Load().String(); got != tc.want {
			t.Errorf("%s: cleared h3 applied %s, want %s", tc.name, got, tc.want)
		}
	}
}
