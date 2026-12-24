package urnettools

import "testing"

// This server's name inside a proxy host must not rewrite the proxy host.
func TestDiagShareKeepsProxyHostHoldingServerName(t *testing.T) {
	repl := diagServerReplacementsFor(map[string]bool{"node.example": true}, "node", "", nil)
	got := diagRedactShareTextWithHosts("on node via node.example:1080", repl, nil, nil)
	if want := "on this-host via node.example:1080"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// a server name that is a digit must not rewrite the placeholder
	repl = diagServerReplacementsFor(map[string]bool{"0.example": true}, "0", "", nil)
	if got := diagRedactShareTextWithHosts("on 0 via 0.example:1080", repl, nil, nil); got != "on this-host via 0.example:1080" {
		t.Fatalf("got %q", got)
	}
}
