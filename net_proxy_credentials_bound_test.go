package connect

import (
	"strings"
	"testing"
)

func TestProxyCredentialPastTheScanBoundIsRemoved(t *testing.T) {
	secret := strings.Repeat("s", proxyCredentialScanLimit+200)
	for _, line := range []string{
		"dial user:" + secret + "@203.0.113.7:1080 failed",
		"dial socks5://user:" + secret + "@203.0.113.7:1080 failed",
	} {
		if out := RedactProxyCredentials(line); strings.Contains(out, "sss") || !strings.HasPrefix(out, "dial ") || !strings.Contains(out, "203.0.113.7:1080 failed") {
			t.Errorf("bad redaction: %.80q (len %d)", out, len(out))
		}
	}
}
