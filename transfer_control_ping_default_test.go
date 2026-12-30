package connect

import "testing"

// The control ping only costs idle proxy bytes, so it stays off by default.
func TestControlPingIsOffByDefault(t *testing.T) {
	if got := DefaultClientSettings().ControlPingTimeout; got != 0 {
		t.Fatalf("ControlPingTimeout default = %s, want 0", got)
	}
}
