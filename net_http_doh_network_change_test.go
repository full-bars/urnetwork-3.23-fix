package connect

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// What a cache learned about silent default servers ends with the network, and a
// lookup that began on the old network does not bring it back.
func TestDohNetworkChangeForgetsSilentDefaults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := newDohTierTestNetwork(t, []string{"https://192.0.2.1/dns-query"}, nil)
		settings := network.use(DefaultDohSettings())
		settings.IpVersion = 4
		cache := NewDohCache(settings)
		defer cache.Close()
		query := func(name string) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cache.Query(ctx, "A", name)
		}

		query("first.example")
		if cache.primaryState.downUntil.Load() == 0 {
			t.Fatal("silent default servers were not marked as down")
		}
		cache.CloseIdleConnections()
		if cache.primaryState.downUntil.Load() != 0 {
			t.Error("the mark survived the network change")
		}

		ended := make(chan struct{})
		go func() {
			defer close(ended)
			query("second.example")
		}()
		time.Sleep(time.Second)
		cache.CloseIdleConnections()
		<-ended
		if cache.primaryState.downUntil.Load() != 0 {
			t.Error("a lookup of the old network marked the default servers as down")
		}
	})
}

// The same holds for the bootstrap lookups of an extender client.
func TestExtenderNetworkChangeForgetsSilentDefaults(t *testing.T) {
	directory, _ := newTestExtenderDirectory(t, newTestClock(), nil)
	client := newTestBareExtenderNetworkClient(t, directory)
	states := []*dohPrimaryState{&client.dohStates.dual, &client.dohStates.ipv4, &client.dohStates.ipv6}
	for _, state := range states {
		state.observe(time.Now(), false, true)
		if state.downUntil.Load() == 0 {
			t.Fatal("silent default servers were not marked as down")
		}
	}
	client.networkChanged()
	for i, state := range states {
		if state.downUntil.Load() != 0 {
			t.Errorf("state %d: the mark survived the network change", i)
		}
	}
}

// A network change reaches the DoH cache of a client strategy.
func TestClientStrategyNetworkChangeForgetsSilentDefaults(t *testing.T) {
	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
	settings.InternalDohDomains = []string{"space.example"}
	strategy := NewClientStrategy(t.Context(), settings)
	defer strategy.Close()
	state := &strategy.internalDohResolver.getCache().primaryState
	state.observe(time.Now(), false, true)
	if state.downUntil.Load() == 0 {
		t.Fatal("silent default servers were not marked as down")
	}
	NetworkChanged()
	func() {
		strategy.mutex.Lock()
		defer strategy.mutex.Unlock()
		strategy.applyNetworkChangeWithLock()
	}()
	if state.downUntil.Load() != 0 {
		t.Error("the mark survived the network change")
	}
}
