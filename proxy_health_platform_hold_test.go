package connect

import (
	"testing"
	"time"
)

func TestPlatformHoldHealthAndCleanup(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(1, "proxy:1", "proxy:1")
	markProxyUp(1)
	markProxyDown(1)
	b := NewClientLimitBackoff()
	SetProxyClientLimitBackoff(1, "proxy:1", b)
	b.status.Set(ClientLimitStatus{Exceeded: true, RetryTime: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)})
	_, _, degraded, _, _ := ProxyHealthSnapshot()
	if len(degraded) != 0 || len(DegradedProxies()) != 0 || IsDegraded("proxy:1") {
		t.Fatal("held proxy was degraded")
	}
	if got := ProxyHealthByKey()["proxy:1"].Health; got != "held" {
		t.Fatalf("health = %s", got)
	}
	if got := ProxyHealthHeartbeat(true); len(got.Held) != 1 || len(got.Degraded) != 0 {
		t.Fatalf("report = %+v", got)
	}
	b.status.Set(ClientLimitStatus{Exceeded: true, RetryTime: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)})
	_, _, degraded, _, _ = ProxyHealthSnapshot()
	if len(degraded) != 1 || len(DegradedProxies()) != 1 {
		t.Fatal("expired hold must be degraded")
	}
}

func TestPlatformHoldDoesNotFollowReplacedIdentity(t *testing.T) {
	resetProxyHealthForTest()
	b := NewClientLimitBackoff()
	b.status.Set(ClientLimitStatus{Exceeded: true, RetryTime: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)})
	RegisterProxy(1, "proxy:1", "old")
	SetProxyClientLimitBackoff(1, "old", b)
	RegisterProxy(1, "proxy:1", "new")
	SetProxyClientLimitBackoff(1, "old", b)
	if got := ProxyHealthByKey()["new"].Health; got == "held" {
		t.Fatal("replacement inherited the old identity's hold")
	}
}

// A platform hold is its own grid state. Coded as parked, the top legend would
// count it as parked and then add the snapshot's held count again.
func TestPlatformHoldIsItsOwnProxyCellState(t *testing.T) {
	resetProxyHealthForTest()
	t.Cleanup(resetProxyHealthForTest)
	RegisterProxy(1, "proxy:1", "proxy:1")
	b := NewClientLimitBackoff()
	SetProxyClientLimitBackoff(1, "proxy:1", b)
	b.status.Set(ClientLimitStatus{Exceeded: true, RetryTime: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)})
	cells := ProxyCells(time.Now())
	if len(cells) != 1 || cells[0].State != ProxyCellHeld {
		t.Fatalf("cells = %+v, want one held cell", cells)
	}
}
