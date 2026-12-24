package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// shareLogs builds a share archive from one logs.txt and returns the copy.
func shareLogs(t *testing.T, logs string) string {
	t.Helper()
	bundle := filepath.Join(t.TempDir(), "diag", "20261215T120000Z")
	if err := os.MkdirAll(bundle, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "logs.txt"), []byte(logs), 0o600); err != nil {
		t.Fatal(err)
	}
	archive, err := buildTestShareArchive(bundle)
	if err != nil {
		t.Fatalf("buildShareArchive: %v", err)
	}
	return readShareArchive(t, archive)["logs.txt"]
}

// A host whose extender never activated has no line that names its public
// address as its own. The platform's refusal still quotes the address it dialed.
func TestDiagShareRedactsAddressInRefusals(t *testing.T) {
	const v4, v6 = "203.0.113.9", "2001:db8::9"
	for name, c := range map[string]struct{ line, address string }{
		"refused post v4": {"🌉 [extender] activate v4 refused carriers=tcp api=api.example last_remote=198.51.100.80:443 elapsed=1s attempts=1 retry_after=0s error=the tcp carrier failed after 0.05 s: dial tcp " + v4 + ":443: connect: no route to host", v4},
		"refused post v6": {"🌉 [extender] activate v6 refused carriers=tcp api=api.example last_remote=198.51.100.80:443 elapsed=1s attempts=1 retry_after=0s error=the tcp carrier failed after 0.05 s: dial tcp [" + v6 + "]:443: connect: connection refused", v6},
		"reset by peer":   {"🌉 [extender] activate v4 refused error=the forward failed after 0.05 s: read tcp 10.0.0.2:51000->" + v4 + ":443: read: connection reset by peer", v4},
		"refused try":     {"🌉⛔ [extender] IPv4 activation try 3 failed after 0.1s: the tcp carrier failed after 0.05 s: dial tcp " + v4 + ":443: connect: no route to host", v4},
		"health line":     {"🌉❤️ [health][extender] serving | tcp 443 bound | IPv4 not active (refused): the tcp carrier failed after 0.05 s: dial tcp " + v4 + ":443: connect: no route to host, next try 15:04 | clients now 0", v4},
		"periodic v4":     {"🌉 [extender] IPv4 ⛔ IPv6 ❌  IPv4 not activated: 3 tries, 0 worked, 3 failed; next try in 10m at 15:04; last failure 3m ago: the tcp carrier failed after 0.05 s: dial tcp " + v4 + ":443: connect: no route to host | IPv6 not activated: 1 tries, 0 worked, 1 failed; next try at once; last failure 3m ago: the platform did not answer in time", v4},
		"periodic v6":     {"🌉 [extender] IPv4 ✅ IPv6 ⛔  IPv6 not activated: 3 tries, 0 worked, 3 failed; next try in 10m at 15:04; last failure 3m ago: the tcp carrier failed after 0.05 s: dial tcp [" + v6 + "]:443: connect: no route to host", v6},
		"left out":        {"🌉⚠️ [extender] IPv4 is active, but the platform left out quic:443 after its probes. Probe details: quic:443 after 3s: read udp 10.0.0.2:51000->" + v4 + ":443: i/o timeout", v4},
	} {
		t.Run(name, func(t *testing.T) {
			got := shareLogs(t, c.line+"\nlater: "+c.address+" again\nproxy 198.51.100.23:3128 unreachable\n")
			if strings.Contains(got, c.address) {
				t.Errorf("share archive leaks the server's public address:\n%s", got)
			}
			if !strings.Contains(got, "server-ip-") {
				t.Errorf("share archive lacks a server address stand-in:\n%s", got)
			}
			if !strings.Contains(got, "198.51.100.23:3128") {
				t.Errorf("share archive lost the proxy address:\n%s", got)
			}
		})
	}
}

// Only the platform's words about this host name its address. The address of
// the platform in a failed post, and in last_remote, is evidence and stays.
func TestDiagShareKeepsPlatformAddressOfFailedPosts(t *testing.T) {
	got := shareLogs(t, "🌉 [extender] activate v4 failed carriers=tcp api=api.example last_remote=198.51.100.80:443 error=dial tcp 198.51.100.80:443: i/o timeout\n"+
		"🌉❌ [extender] IPv4 activation try 1 failed after 5.0s: dial tcp 198.51.100.80:443: connect: network is unreachable\n"+
		"🌉 [extender] IPv4 ❌ IPv6 ⛔  IPv4 not activated: 1 tries, 0 worked, 1 failed; next try at once; last failure 3m ago: dial tcp 198.51.100.80:443: connect: network is unreachable | IPv6 not activated: 1 tries, 0 worked, 1 failed; next try at once; last failure 3m ago: the platform did not answer in time\n"+
		"🌉 [extender] activate v4 refused last_remote=198.51.100.80:443 error=the tcp carrier failed after 0.05 s: dial tcp 203.0.113.9:443: connect: no route to host\n")
	if n := strings.Count(got, "198.51.100.80:443"); n != 5 {
		t.Errorf("platform address kept %d times, want 5:\n%s", n, got)
	}
	if strings.Contains(got, "203.0.113.9") {
		t.Errorf("share archive leaks the server's public address:\n%s", got)
	}
}
