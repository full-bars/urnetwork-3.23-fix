package connect

import "testing"

// TestActiveProxyConnectionsExcludesDirect pins the count that feeds the
// [health] line naming live proxies and the direct connection separately.
func TestActiveProxyConnectionsExcludesDirect(t *testing.T) {
	ResetProxyHealthForTesting()
	liveTransportsMu.Lock()
	saved := liveTransportsByProxy
	liveTransportsByProxy = map[int]int{}
	liveTransportsMu.Unlock()
	t.Cleanup(func() {
		liveTransportsMu.Lock()
		liveTransportsByProxy = saved
		liveTransportsMu.Unlock()
		ResetProxyHealthForTesting()
	})

	RegisterProxy(0, "direct", "direct")
	RegisterProxy(1, "1.2.3.4:1080", "1.2.3.4:1080")

	// Two live identities: direct (index 0) and one proxy (index 1).
	liveTransportsMu.Lock()
	liveTransportsByProxy[0] = 1
	liveTransportsByProxy[1] = 2
	liveTransportsMu.Unlock()

	if got := ActiveProxyConnectionsExcludingDirect(); got != 1 {
		t.Fatalf("with direct and one proxy live: count = %d, want 1", got)
	}
	if !DirectTransportActive() {
		t.Fatal("direct transport reported inactive while index 0 is live")
	}

	// Direct drops; the proxy stays up.
	liveTransportsMu.Lock()
	delete(liveTransportsByProxy, 0)
	liveTransportsMu.Unlock()

	if got := ActiveProxyConnectionsExcludingDirect(); got != 1 {
		t.Fatalf("after direct dropped: count = %d, want 1", got)
	}
	if DirectTransportActive() {
		t.Fatal("direct transport reported active after index 0 dropped")
	}

	// Proxy drops too; direct stays down.
	liveTransportsMu.Lock()
	delete(liveTransportsByProxy, 1)
	liveTransportsMu.Unlock()

	if got := ActiveProxyConnectionsExcludingDirect(); got != 0 {
		t.Fatalf("with nothing live: count = %d, want 0", got)
	}
	if DirectTransportActive() {
		t.Fatal("direct transport reported active with no live transports")
	}
}

// TestActiveProxyConnectionsDirectOnlyWhenIndexZeroIsNotDirect keeps a real
// proxy registered at index 0 counted, matching the key-based direct check.
func TestActiveProxyConnectionsDirectOnlyWhenIndexZeroIsNotDirect(t *testing.T) {
	ResetProxyHealthForTesting()
	liveTransportsMu.Lock()
	saved := liveTransportsByProxy
	liveTransportsByProxy = map[int]int{}
	liveTransportsMu.Unlock()
	t.Cleanup(func() {
		liveTransportsMu.Lock()
		liveTransportsByProxy = saved
		liveTransportsMu.Unlock()
		ResetProxyHealthForTesting()
	})

	RegisterProxy(0, "1.1.1.1:1081", "1.1.1.1:1081")
	liveTransportsMu.Lock()
	liveTransportsByProxy[0] = 1
	liveTransportsMu.Unlock()

	if got := ActiveProxyConnectionsExcludingDirect(); got != 1 {
		t.Fatalf("index 0 with a non-direct key: count = %d, want 1", got)
	}
	if DirectTransportActive() {
		t.Fatal("index 0 with a non-direct key reported as direct")
	}
}
