package main

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestExtenderCarrierSettingsCombinations(t *testing.T) {
	withTempHome(t)
	previous := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() { globalControlState = previous; globalExtenderRole.Store(nil) })
	t.Setenv(extenderTcp443Env, "")
	t.Setenv(extenderUdp443Env, "")
	t.Setenv(extenderUdp4053Env, "")
	t.Setenv(extenderUdp53Env, "")
	t.Setenv(extenderDns53Env, "on")
	t.Setenv(extenderWebRtcEnv, "off")
	keys := []string{"extender_tcp443", "extender_udp443", "extender_udp4053", "extender_udp53"}
	names := []string{"tcp 443", "udp 443", "dns 4053", "dns 53"}
	for mask := 0; mask < 16; mask++ {
		t.Run(fmt.Sprint(mask), func(t *testing.T) {
			for i, key := range keys {
				value := "off"
				if mask&(1<<i) != 0 {
					value = "on"
				}
				if err := globalControlState.set(key, value); err != nil {
					t.Fatal(err)
				}
			}
			config := defaultExtenderRoleConfig()
			seams := testExtenderRoleConfig(t)
			var tcpListenCalls atomic.Int32
			config.keyPath = seams.keyPath
			config.listen = func(network, address string) (net.Listener, error) {
				tcpListenCalls.Add(1)
				return seams.listen(network, address)
			}
			config.listenPacket = seams.listenPacket
			role, err := startExtenderRole(context.Background(), config)
			if err != nil {
				t.Fatal(err)
			}
			defer role.CloseAndWait()
			waitExtenderRoleReady(t, role)
			snapshot := role.snapshot()
			wantTcp := mask&(1<<0) != 0
			if !wantTcp && tcpListenCalls.Load() != 0 {
				t.Errorf("tcp listen called %d times while extender_tcp443=off", tcpListenCalls.Load())
			}
			if mask == 0 {
				if snapshot.State != extenderStateOff {
					t.Errorf("all-off state = %q, want %q", snapshot.State, extenderStateOff)
				}
				if len(snapshot.ListenErrors) != 0 {
					t.Errorf("all-off listen errors = %v, want empty", snapshot.ListenErrors)
				}
			} else if snapshot.State != extenderStateServing {
				t.Errorf("mask %d state = %q, want %q", mask, snapshot.State, extenderStateServing)
			}
			got := []bool{
				slices.Contains(snapshot.Carriers, connect.ExtenderCarrierTcp),
				slices.Contains(snapshot.Carriers, connect.ExtenderCarrierQuic),
				slices.Contains(snapshot.DnsPorts, 4053),
				slices.Contains(snapshot.DnsPorts, 53),
			}
			advertised := []bool{
				slices.Contains(role.activationCarriers(), connect.ExtenderCarrierTcp),
				slices.Contains(role.activationCarriers(), connect.ExtenderCarrierQuic),
				slices.Contains(role.activationDnsPorts(), 4053),
				slices.Contains(role.activationDnsPorts(), 53),
			}
			m := newExtenderManager()
			m.role = role
			reading := m.Reading()
			text := formatExtenderHealthLine(reading, time.Now())
			for i, name := range names {
				want := mask&(1<<i) != 0
				if got[i] != want || advertised[i] != want {
					t.Errorf("%s bound=%v offered=%v want %v; snapshot=%+v", name, got[i], advertised[i], want, snapshot)
				}
				if !want && !strings.Contains(text, name+" disabled by setting") {
					t.Errorf("missing disabled state for %s: %s", name, text)
				}
			}
			if !wantTcp {
				if strings.Contains(text, "tcp 443 is down") {
					t.Errorf("disabled tcp 443 reported as down: %s", text)
				}
				if !strings.Contains(text, "tcp 443 is disabled by setting") {
					t.Errorf("missing disabled tcp 443 notice: %s", text)
				}
			}
		})
	}
}

func TestExtenderCarrierSettingsControlPersistence(t *testing.T) {
	withTempHome(t)
	state := newControlState()
	for _, key := range []string{"extender_tcp443", "extender_udp443", "extender_udp4053", "extender_udp53"} {
		if validateControlValue(key, "invalid") == nil {
			t.Fatalf("%s accepted invalid", key)
		}
		if res := handleControlRequest(state, controlRequest{Cmd: "set", Key: key, Value: "off"}); !res.OK {
			t.Fatalf("%s: %+v", key, res)
		}
	}
	loaded, err := loadControlState()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"extender_tcp443", "extender_udp443", "extender_udp4053", "extender_udp53"} {
		if v, ok := loaded.get(key); !ok || v != "off" {
			t.Fatalf("%s = %q, %v", key, v, ok)
		}
	}
}

func TestExtenderCarrierSettingsDefaultsAndEnv(t *testing.T) {
	previous := globalControlState
	globalControlState = newControlState()
	t.Cleanup(func() { globalControlState = previous })
	t.Setenv(extenderTcp443Env, "")
	t.Setenv(extenderUdp443Env, "")
	t.Setenv(extenderUdp4053Env, "")
	t.Setenv(extenderUdp53Env, "")
	t.Setenv(extenderDns53Env, "on")
	config := defaultExtenderRoleConfig()
	if !config.dnsPrivilegedPort ||
		!slices.Contains(config.ports[443], connect.ExtenderConnectModeTcpTls) ||
		!slices.Contains(config.ports[443], connect.ExtenderConnectModeQuic) ||
		!slices.Contains(config.ports[4053], connect.ExtenderConnectModeDns) {
		t.Fatalf("defaults: %+v", config)
	}
	t.Setenv(extenderDns53Env, "off")
	if defaultExtenderRoleConfig().dnsPrivilegedPort {
		t.Fatal("legacy URNETWORK_EXTENDER_DNS53 did not disable 53")
	}

	// Each individual carrier env var disables its carrier and is overridden
	// by an explicit control setting.
	for _, tc := range []struct {
		env, key, name string
	}{
		{extenderTcp443Env, "extender_tcp443", "tcp 443"},
		{extenderUdp443Env, "extender_udp443", "udp 443"},
		{extenderUdp4053Env, "extender_udp4053", "dns 4053"},
		{extenderUdp53Env, "extender_udp53", "dns 53"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			globalControlState = newControlState()
			t.Setenv(tc.env, "off")
			cfg := defaultExtenderRoleConfig()
			if !cfg.disabledCarriers[tc.name] {
				t.Fatalf("%s=off did not disable %s: %+v", tc.env, tc.name, cfg.disabledCarriers)
			}
			if !carrierChangeOnSet(tc.key, "on", "", false) {
				t.Fatalf("carrierChangeOnSet(%s, on) should detect flip from env off", tc.key)
			}
			if err := globalControlState.set(tc.key, "on"); err != nil {
				t.Fatal(err)
			}
			cfg = defaultExtenderRoleConfig()
			if cfg.disabledCarriers[tc.name] {
				t.Fatalf("control %s=on did not override %s=off", tc.key, tc.env)
			}
			if !carrierChangeOnClear(tc.key, "on", true) {
				t.Fatalf("carrierChangeOnClear(%s, on) should detect return to env off", tc.key)
			}
		})
	}
}

func TestExtenderCarrierAllOffThenReenable(t *testing.T) {
	withTempHome(t)
	t.Setenv(extenderWebRtcEnv, "off")
	oldState, oldManager := globalControlState, globalExtenderManager
	state := newControlState()
	globalControlState = state
	m := newExtenderManager()
	globalExtenderManager = m
	m.environ = func(string) string { return "" }
	m.directEnabled = func() bool { return true }
	m.ctx = context.Background()
	seams := testExtenderRoleConfig(t)
	m.newConfig = func() extenderRoleConfig {
		cfg := defaultExtenderRoleConfig()
		cfg.keyPath, cfg.listen, cfg.listenPacket = seams.keyPath, seams.listen, seams.listenPacket
		return cfg
	}
	t.Cleanup(func() {
		m.stop("test complete")
		globalExtenderRole.Store(nil)
		globalControlState, globalExtenderManager = oldState, oldManager
	})
	for _, key := range []string{"extender_tcp443", "extender_udp443", "extender_udp4053", "extender_udp53"} {
		if err := state.set(key, "off"); err != nil {
			t.Fatal(err)
		}
	}
	m.Reconcile("test")
	role := m.Role()
	if role == nil {
		t.Fatal("role not started")
	}
	waitExtenderRoleReady(t, role)
	if snap := role.snapshot(); snap.State != extenderStateOff || len(snap.Carriers) != 0 {
		t.Fatalf("all-off snapshot: %+v", snap)
	}
	res := handleControlRequest(state, controlRequest{Cmd: "set", Key: "extender_udp443", Value: "on"})
	if !res.OK {
		t.Fatalf("re-enable udp443: %+v", res)
	}
	role = m.Role()
	if role == nil {
		t.Fatal("role missing after re-enable")
	}
	waitExtenderRoleReady(t, role)
	if snap := role.snapshot(); snap.State != extenderStateServing || !slices.Contains(snap.Carriers, connect.ExtenderCarrierQuic) || slices.Contains(snap.Carriers, connect.ExtenderCarrierTcp) {
		t.Fatalf("after re-enable udp443: %+v", snap)
	}
}
