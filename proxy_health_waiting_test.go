package connect

import "testing"

// A proxy that is still connecting, or waiting its turn to reconnect, is not up
// and not down. The heartbeat report has to name it, so a total built from the
// report covers the whole pool.
func TestProxyHealthHeartbeatReportsConnectingAndParked(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(0, "a:1", "a:1")
	RegisterProxy(1, "b:1", "b:1")
	RegisterProxy(2, "c:1", "c:1")
	markProxyUp(0)
	markProxyUp(2)
	markProxyDown(2)
	markProxyParked(2, true)

	r := ProxyHealthHeartbeat(false)
	if r.Up != 1 {
		t.Fatalf("Up = %d, want 1", r.Up)
	}
	if len(r.Connecting) != 1 || len(r.Parked) != 1 {
		t.Fatalf("Connecting = %v Parked = %v, want one of each", r.Connecting, r.Parked)
	}
	if len(r.Dead) != 0 || len(r.Degraded) != 0 {
		t.Fatalf("Dead = %v Degraded = %v, want none", r.Dead, r.Degraded)
	}
}
