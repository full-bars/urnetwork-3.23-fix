package main

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestExtenderHealthCarrierVisibility(t *testing.T) {
	ports := []extenderPortReading{{Name: "tcp 443", Up: true}, {Name: "udp 443", Up: true}, {Name: "dns 4053", Up: true}}
	family := &connect.ExtenderFamilyActivationStatus{
		Activated:       true,
		Carriers:        []string{connect.ExtenderCarrierTcp},
		RefusedCarriers: []connect.ExtenderCarrierPort{{Carrier: connect.ExtenderCarrierQuic, Port: 443}, {Carrier: connect.ExtenderCarrierDns, Port: 4053}},
	}
	reading := extenderControlReading{Known: true, Running: true, RoleState: extenderStateServing,
		Ports: ports, Families: []extenderFamilyReading{{IpVersion: 4, State: extenderFamilyActivated, Ports: extenderFamilyPorts(ports, family, true)}},
	}
	line := formatExtenderHealthLine(reading, time.Time{})
	for _, want := range []string{"tcp 443 bound, accepted", "udp 443 bound, probe failed", "dns 4053 bound, probe failed"} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %q in %q", want, line)
		}
	}
	family.Carriers = []string{connect.ExtenderCarrierTcp, connect.ExtenderCarrierQuic, connect.ExtenderCarrierDns}
	family.DnsPorts = []int{4053}
	family.RefusedCarriers = nil
	reading.Families[0].Ports = extenderFamilyPorts(ports, family, true)
	line = formatExtenderHealthLine(reading, time.Time{})
	if strings.Contains(line, "probe failed") || !strings.Contains(line, "udp 443 bound, accepted") {
		t.Fatalf("recovery: %s", line)
	}
}

func TestExtenderFamilyPortsUnknownAndUnbound(t *testing.T) {
	ports := []extenderPortReading{{Name: "tcp 443", Up: true}, {Name: "udp 443"}, {Name: "dns 4053", Up: true}, {Name: "dns 53", Up: true}}
	family := &connect.ExtenderFamilyActivationStatus{
		Carriers:        []string{connect.ExtenderCarrierTcp, connect.ExtenderCarrierDns},
		DnsPorts:        []int{53},
		RefusedCarriers: []connect.ExtenderCarrierPort{{Carrier: connect.ExtenderCarrierDns, Port: 4053}},
	}
	for _, tc := range []struct {
		active bool
		want   []string
	}{
		{true, []string{"bound, accepted", "not bound", "bound, probe failed", "bound, accepted"}},
		{false, []string{"bound, not confirmed", "not bound", "bound, not confirmed", "bound, not confirmed"}},
	} {
		got := extenderFamilyPorts(ports, family, tc.active)
		for i, want := range tc.want {
			if got[i].State != want {
				t.Errorf("active=%t %s: got %q, want %q", tc.active, ports[i].Name, got[i].State, want)
			}
		}
	}
}

// A family restored from an older pacing record is active, and nothing says
// what the platform accepted or refused: its bound ports read as not checked
// since the restart, not as a failure.
func TestExtenderFamilyPortsOldRecordNotCheckedSinceRestart(t *testing.T) {
	ports := []extenderPortReading{
		{Name: "tcp 443", Up: true},
		{Name: "udp 443", Up: true},
		{Name: "dns 4053", Up: true},
	}
	family := &connect.ExtenderFamilyActivationStatus{IpVersion: 4, Activated: true}
	for _, got := range extenderFamilyPorts(ports, family, true) {
		if got.State != "bound, not checked since restart" {
			t.Errorf("%s: got %q, want the state of an older restored record", got.Name, got.State)
		}
	}
}
