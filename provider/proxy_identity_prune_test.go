package main

import (
	"fmt"
	"sync"
	"testing"

	"github.com/urnetwork/connect"
)

func scoutSourceCount() int {
	n := 0
	scoutSources.Range(func(_, _ any) bool {
		n++
		return true
	})
	return n
}

func h3LaunchRecordCount() int {
	h3LaunchMutex.Lock()
	defer h3LaunchMutex.Unlock()
	return len(h3LaunchEligible)
}

func resetProxyIdentityStoresForTest(t *testing.T) {
	t.Helper()
	reset := func() {
		connect.ResetProxyHealthForTesting()
		resetScoutSourcesForTest()
		h3LaunchMutex.Lock()
		h3LaunchEligible = map[string]bool{}
		h3LaunchMutex.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// A pool fed from URL lists replaces its proxies all the time. What the process
// remembers per proxy must follow the pool, not every proxy it ever launched.
func TestPruneProxyIdentityStoresFollowsThePool(t *testing.T) {
	resetProxyIdentityStoresForTest(t)

	const generations, poolSize = 20, 10
	for g := 0; g < generations; g++ {
		keep := map[string]bool{}
		state := &ProxyState{Proxies: map[string]ProxyEntry{}}
		for i := 0; i < poolSize; i++ {
			key := fmt.Sprintf("10.0.%d.%d:1080", g, i)
			keep[key] = true
			connect.RegisterProxy(i+1, key, key)
			tagProxySourceIfUnset(state, key, "url")
			configureH3Slot(h3Setting{Mode: h3ModeDirect}, key, nil)
		}
		pruneProxyIdentityStores(keep)
		for i := 0; i < poolSize; i++ {
			connect.UnregisterProxy(i + 1)
		}
	}

	if got := scoutSourceCount(); got != poolSize {
		t.Errorf("source tags = %d, want %d for the current pool", got, poolSize)
	}
	if got := h3LaunchRecordCount(); got != poolSize {
		t.Errorf("h3 launch records = %d, want %d for the current pool", got, poolSize)
	}
}

// A proxy that left its source keeps its records while it still drains clients.
func TestPruneProxyIdentityStoresKeepsADrainingProxy(t *testing.T) {
	resetProxyIdentityStoresForTest(t)
	const key = "10.1.0.1:1080"
	connect.RegisterProxy(7, key, key)
	tagProxySourceIfUnset(&ProxyState{Proxies: map[string]ProxyEntry{}}, key, "file")
	configureH3Slot(h3Setting{Mode: h3ModeDirect}, key, nil)

	pruneProxyIdentityStores(map[string]bool{})
	if got := scoutSourceOf(key); got != "file" {
		t.Fatalf("a draining proxy lost its source: %q", got)
	}
	if got := h3LaunchRecordCount(); got != 1 {
		t.Fatalf("h3 launch records of a draining proxy = %d, want 1", got)
	}

	connect.UnregisterProxy(7)
	pruneProxyIdentityStores(map[string]bool{})
	if got := scoutSourceOf(key); got != "" {
		t.Fatalf("a gone proxy kept its source: %q", got)
	}
	if got := h3LaunchRecordCount(); got != 0 {
		t.Fatalf("h3 launch records of a gone proxy = %d, want 0", got)
	}
}

// The heartbeat prunes while a reload registers and tags new proxies. The
// desired set it holds can predate them.
func TestPruneProxyIdentityStoresKeepsAProxyLaunchedMeanwhile(t *testing.T) {
	resetProxyIdentityStoresForTest(t)
	const n = 200
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			pruneProxyIdentityStores(map[string]bool{})
		}
	}()
	state := &ProxyState{Proxies: map[string]ProxyEntry{}}
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("10.2.0.%d:1080", i)
		connect.RegisterProxy(i+1, key, key)
		tagProxySourceIfUnset(state, key, "url")
	}
	wg.Wait()
	if got := scoutSourceCount(); got != n {
		t.Fatalf("registered proxies with a source = %d, want %d", got, n)
	}
}
