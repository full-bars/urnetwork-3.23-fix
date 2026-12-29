package urnettools

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestExtenderCarrierPortStatus(t *testing.T) {
	for _, tc := range []struct{ name, portJSON, want string }{
		{"bound", `{"name":"udp 443","up":true}`, "udp 443 bound"},
		{"failed", `{"name":"udp 443","error":"address in use"}`, "udp 443 not bound (address in use)"},
		{"not reported", `{"name":"udp 443"}`, "udp 443 not bound"},
		{"disabled", `{"name":"udp 443","disabled":true}`, "udp 443 disabled by setting"},
		{"dns 53 in use", `{"name":"dns 53","reason":"address_in_use"}`, "dns 53 not bound (address already in use)"},
		{"dns 53 permission", `{"name":"dns 53","reason":"permission_denied"}`, "dns 53 not bound (permission denied)"},
		{"dns 53 not requested", `{"name":"dns 53","reason":"not_requested"}`, "dns 53 not requested"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var port ExtenderPort
			if err := json.Unmarshal([]byte(tc.portJSON), &port); err != nil {
				t.Fatal(err)
			}
			out := renderExtender(t, ExtenderReading{Source: SourceControlSocket, Running: true, Ports: []ExtenderPort{port}, Families: []ExtenderFamily{{IpVersion: 4, Ports: []ExtenderFamilyPort{{Name: "udp 443", State: tc.want[len("udp 443 "):]}}}}})
			if !strings.Contains(out, "Ports:             "+tc.want) {
				t.Fatalf("unexpected summary: %s", out)
			}
			if tc.name == "disabled" && !strings.Contains(out, "udp 443: disabled by setting") {
				t.Fatalf("unexpected family state: %s", out)
			}
		})
	}
}

func TestExtenderCarrierTcpDisabledStatus(t *testing.T) {
	out := renderExtender(t, ExtenderReading{
		Source:    SourceControlSocket,
		Running:   true,
		RoleState: "serving",
		Ports: []ExtenderPort{
			{Name: "tcp 443", Disabled: true},
			{Name: "udp 443", Up: true},
		},
		Families: []ExtenderFamily{
			{
				IpVersion: 4,
				State:     "held",
				Detail:    "tcp 443 is disabled by setting, so the platform cannot verify this host",
				Ports: []ExtenderFamilyPort{
					{Name: "tcp 443", State: "disabled by setting"},
					{Name: "udp 443", State: "bound, not confirmed"},
				},
			},
		},
	})
	if strings.Contains(out, "Problem:") || strings.Contains(out, "tcp 443 is down") {
		t.Fatalf("disabled tcp 443 must not render as a bind problem:\n%s", out)
	}
	for _, want := range []string{
		"Ports:             tcp 443 disabled by setting, udp 443 bound",
		"Note:              tcp 443 is disabled by setting, so the platform cannot verify or list this host.",
		"IPv4:              not active: tcp 443 is disabled by setting, so the platform cannot verify this host",
		"tcp 443: disabled by setting",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}
