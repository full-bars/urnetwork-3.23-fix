package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
)

func TestRegionToolsUnknown(t *testing.T) {
	previous := connect.IngressCountryCode()
	defer connect.SetIngressCountryCode(previous)
	for _, tc := range []struct{ name, data string }{
		{"provider_state.json", "{"},
		{"pending_overrides.claimed.broken", `[{"key":"connection_region"`},
		{"provider_state.json", `{"connection_region":null}`},
		{"pending_overrides.json", "{"},
		{"pending_overrides.json", `[{"key":"connection_region","op":"bad"}]`},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, tc.name), []byte(tc.data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := applyDnsSettings(dir); err == nil || connect.IngressCountryCode() == "" {
			t.Fatalf("%v failed open", tc)
		}
	}
	if err := applyDnsSettings(t.TempDir()); err != nil || connect.IngressCountryCode() != "" {
		t.Fatal("absent setting should reset", err)
	}
}

// Damage without the key keeps the default, and the base region covers an
// operator's own state directory.
func TestRegionToolsUnrelatedDamageAndOperators(t *testing.T) {
	previous := connect.IngressCountryCode()
	defer connect.SetIngressCountryCode(previous)
	write := func(dir, name, data string) {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	base := filepath.Join(t.TempDir(), ".urnetwork")
	child := filepath.Join(base, "operators", "operator.example", ".urnetwork")
	write(child, "pending_overrides.claimed.junk", "{")
	write(child, "pending_overrides.json", `[{"key":"","op":"bad"}]`)
	if err := applyDnsSettings(child); err != nil || connect.IngressCountryCode() != "" {
		t.Fatalf("%v %q", err, connect.IngressCountryCode())
	}
	write(base, "pending_overrides.json", `[{"key":"connection_region","op":"set","value":"ir"}]`)
	if err := applyDnsSettings(child); err != nil || connect.IngressCountryCode() != "ir" {
		t.Fatalf("base region: %v %q", err, connect.IngressCountryCode())
	}
	write(child, "provider_state.json", `{"connection_region":"cn"}`)
	if err := applyDnsSettings(child); err != nil || connect.IngressCountryCode() != "cn" {
		t.Fatalf("own region: %v %q", err, connect.IngressCountryCode())
	}
}

func TestRegionRecipients(t *testing.T) {
	s := resolverNotice("cn", false, "https://192.0.2.1/secret")
	for _, name := range []string{"AliDNS", "DNSPod", "Cloudflare", "Quad9", "DNS.SB", "192.0.2.1"} {
		if !strings.Contains(s, name) {
			t.Error(name)
		}
	}
	if strings.Contains(s, "secret") || strings.Contains(s, "Yandex") {
		t.Fatal(s)
	}
	if !strings.Contains(resolverNotice("ru", false, ""), "Yandex") || !strings.Contains(connectionNotice("connection-region", "cn"), "SOCKS5") || !strings.Contains(connectionNotice("extender-seed-mirrors", "https://example.org"), "even with recovery off") {
		t.Error("missing disclosure")
	}
}

func TestRegionToolsClaimKeys(t *testing.T) {
	dir := t.TempDir()
	p := Provider{StateDir: dir}
	path := filepath.Join(dir, "pending_overrides.claimed.00000000000000000001.0123456789abcdef0123456789abcdef")
	for _, tc := range []struct {
		data      string
		uncertain bool
	}{
		{`[{"key":"connection_\u0072egion","op":"set","value":"cn"}]`, true},
		{`[{"key":"connection_\u0072egion"`, true},
		{`[{"key":"node_name","op":"set","value":"connection_region"}]`, false},
	} {
		if err := os.WriteFile(path, []byte(tc.data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := checkConnectionClaims(p); (err != nil) != tc.uncertain {
			t.Fatalf("%s: %v", tc.data, err)
		}
	}
}
