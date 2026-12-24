package connect

import (
	"strings"
	"testing"
)

func TestProxyCredentialPastTheScanBoundIsRemoved(t *testing.T) {
	secret := strings.Repeat("s", proxyCredentialScanLimit+200)
	for line, want := range map[string]string{
		"dial user:" + secret + "@203.0.113.7:1080 failed":                          "dial 203.0.113.7:1080 failed",
		"dial socks5://user:" + secret + "@203.0.113.7:1080 failed":                 "dial socks5://203.0.113.7:1080 failed",
		"user:" + secret + "@203.0.113.7:1080,user:" + secret + "@203.0.113.8:1080": "203.0.113.7:1080,203.0.113.8:1080",
	} {
		if out := RedactProxyCredentials(line); out != want {
			t.Errorf("got %.80q (len %d), want %q", out, len(out), want)
		}
	}
}
