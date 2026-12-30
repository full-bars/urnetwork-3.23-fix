package connect

import (
	"testing"
	"time"
)

// Drops that recover between two heartbeats count, and a first connection or a
// client limit hold does not.
func TestProxyRecoveryEvents(t *testing.T) {
	resetProxyHealthForTest()
	RegisterProxy(1, "proxy:1", "proxy:1")
	RegisterProxy(0, "direct", "direct")
	want := func(step string, recovered, lost int) {
		t.Helper()
		if r, l := ProxyRecoveryEvents(); r != recovered || l != lost {
			t.Fatalf("%s: recovered %d lost %d, want %d %d", step, r, l, recovered, lost)
		}
	}

	markProxyUp(1)
	markProxyUp(0)
	markProxyDown(0)
	markProxyUp(0)
	want("first connections and direct", 0, 0)

	for range 3 {
		markProxyDown(1)
		markProxyUp(1)
	}
	want("three flaps with no heartbeat", 3, 3)

	backoff := NewClientLimitBackoff()
	SetProxyClientLimitBackoff(1, "proxy:1", backoff)
	backoff.status.Set(ClientLimitStatus{Exceeded: true, RetryTime: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)})
	markProxyDown(1)
	backoff.status.Set(ClientLimitStatus{})
	markProxyUp(1)
	want("a hold and its end", 3, 3)

	markProxyDown(1)
	markProxyUp(1)
	want("a drop after the hold", 4, 4)
}
