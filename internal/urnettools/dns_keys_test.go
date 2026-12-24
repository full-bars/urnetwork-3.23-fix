package urnettools

import (
	"strings"
	"testing"
)

func TestDnsSetKeys(t *testing.T) {
	for alias, want := range map[string]string{"dns-servers": "dns_servers", "dns_servers": "dns_servers", "DNS-Backup": "dns_backup"} {
		if got, ok := canonicalControlKey(alias); !ok || got != want {
			t.Errorf("%s: %q %v", alias, got, ok)
		}
	}
	if err := validateControlValue("dns_servers", "https://dns.example/dns-query,192.0.2.53"); err != nil {
		t.Error(err)
	}
	if err := validateControlValue("dns_servers", "dns.example"); err == nil {
		t.Error("accepted a bare host name")
	}
	if err := validateControlValue("dns_backup", "maybe"); err == nil {
		t.Error("accepted a value that is not on or off")
	}
	// off is a value for the backups, a clear for the servers
	if treatsOffAsClear("dns_backup") || !treatsOffAsClear("dns_servers") {
		t.Error("off handling")
	}
	for _, name := range []string{"dns-servers", "dns-backup"} {
		found := false
		for _, line := range setKeyHelps {
			found = found || strings.HasPrefix(strings.TrimSpace(line), name+" ")
		}
		if !found {
			t.Errorf("no help line for %s", name)
		}
	}
}
