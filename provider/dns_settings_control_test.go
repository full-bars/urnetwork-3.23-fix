package main

import (
	"strings"
	"testing"

	"github.com/urnetwork/connect"
)

func TestDnsControlKeys(t *testing.T) {
	for _, key := range []string{"dns_servers", "dns_backup"} {
		if !liveEffectKeys[key] {
			t.Errorf("%s: needs a restart, want live", key)
		}
	}
	for _, value := range []string{"off", "https://dns.example/dns-query,192.0.2.53"} {
		if err := validateControlValue("dns_servers", value); err != nil {
			t.Errorf("dns_servers %q: %v", value, err)
		}
	}
	if err := validateControlValue("dns_servers", "dns.example"); err == nil {
		t.Error("dns_servers accepted a bare host name")
	}
	if err := validateControlValue("dns_backup", "maybe"); err == nil {
		t.Error("dns_backup accepted a value that is not on or off")
	}
}

// The startup replay follows the persisted values in both directions.
func TestDnsSettingsStartupReplay(t *testing.T) {
	oldState := globalControlState
	t.Cleanup(func() {
		globalControlState = oldState
		connect.SetUserDnsServers(connect.DnsServers{})
		connect.SetDohBackupEnabled(true)
	})
	state := newControlState()
	globalControlState = state

	if err := state.set("dns_servers", "192.0.2.53"); err != nil {
		t.Fatal(err)
	}
	if err := state.set("dns_backup", "off"); err != nil {
		t.Fatal(err)
	}
	applyPersistedRuntimeTuning(state)
	if got := connect.UserDnsServers().PlainIpv4; len(got) != 1 || got[0] != "192.0.2.53" {
		t.Errorf("servers: %v", got)
	}
	if connect.DohBackupEnabled() {
		t.Error("backups on, want the persisted off")
	}

	// set accepts either case, so either case must turn the backups off
	connect.SetDohBackupEnabled(true)
	if err := state.set("dns_backup", "OFF"); err != nil {
		t.Fatal(err)
	}
	applyPersistedRuntimeTuning(state)
	if connect.DohBackupEnabled() {
		t.Error("backups on, want the persisted OFF")
	}

	state.clear("dns_servers")
	state.clear("dns_backup")
	applyPersistedRuntimeTuning(state)
	if !connect.UserDnsServers().Empty() || !connect.DohBackupEnabled() {
		t.Error("cleared keys did not return to the defaults")
	}
}

func TestDohPlainFallbackMetric(t *testing.T) {
	if text := providerExtraMetrics(); !strings.Contains(text, "\nurnet_doh_plain_dns_fallback_total ") {
		t.Fatal("no urnet_doh_plain_dns_fallback_total")
	}
}

// A DoH url can carry an account id in its path. The log keeps the host only.
func TestControlLogValueHidesDohPaths(t *testing.T) {
	got := controlLogValue("dns_servers", "https://dns.example/abc123, 192.0.2.53,https://192.0.2.1/dns-query")
	if want := "https://dns.example/...,192.0.2.53,https://192.0.2.1/..."; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, value := range []string{"off", ""} {
		if got := controlLogValue("dns_servers", value); got != value {
			t.Errorf("%q became %q", value, got)
		}
	}
	// a value that is no url still must not show a path
	if got := controlLogValue("dns_servers", "https://dns.example/%zz/abc123,dns.example/abc123"); strings.Contains(got, "abc123") {
		t.Errorf("an entry that does not parse shows its path: %q", got)
	}
	if got := controlLogValue("node_name", "a/b"); got != "a/b" {
		t.Errorf("another key changed: %q", got)
	}
}

// The diag bundle's settings follow the same rule as the log.
func TestDiagSettingsTextHidesDohPaths(t *testing.T) {
	oldState := globalControlState
	t.Cleanup(func() { globalControlState = oldState })
	state := newControlState()
	globalControlState = state
	if err := state.set("dns_servers", "https://dns.example/acct7f3k2/box,192.0.2.53"); err != nil {
		t.Fatal(err)
	}
	got := diagSettingsText()
	if strings.Contains(got, "acct7f3k2") {
		t.Errorf("settings text shows the DoH path:\n%s", got)
	}
	if !strings.Contains(got, "dns_servers = https://dns.example/...,192.0.2.53") {
		t.Errorf("settings text lost the DNS servers:\n%s", got)
	}
}
