package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A DoH url can carry an account id in its path. The saved settings in the
// bundle keep the host only, as the provider's log does.
func TestDiagSettingsFilesTextHidesDohPaths(t *testing.T) {
	const servers = "https://dns.example/acct7f3k2/box, 192.0.2.53,https://dns.example/%zz/acct7f3k2,dns.example/acct7f3k2"
	const want = "dns_servers = https://dns.example/...,192.0.2.53,(not a DNS server),(not a DNS server)"
	for name, body := range map[string]string{
		"provider_state.json":    `{"values":{"dns_servers":"` + servers + `","plain":"a/b"}}`,
		"pending_overrides.json": `[{"op":"set","key":"dns_servers","value":"` + servers + `"},{"op":"set","key":"plain","value":"a/b"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			got := diagSettingsFilesText(Provider{StateDir: dir})
			if strings.Contains(got, "acct7f3k2") {
				t.Errorf("settings text shows the DoH path:\n%s", got)
			}
			for _, keep := range []string{want, "plain = a/b"} {
				if !strings.Contains(got, keep) {
					t.Errorf("settings text lacks %q:\n%s", keep, got)
				}
			}
		})
	}
}
