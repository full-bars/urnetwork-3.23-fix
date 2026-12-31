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
		{"pending_overrides.claimed.broken", "{"},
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
