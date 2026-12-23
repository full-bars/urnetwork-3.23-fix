package main

import "github.com/urnetwork/connect"

// pruneProxyIdentityStores drops what the process remembers about proxies that
// left the pool. keepAddrs holds the identity keys that are still wanted.
// Without this a pool fed from URL lists grows each store by every proxy it
// ever launched.
func pruneProxyIdentityStores(keepAddrs map[string]bool) {
	globalProxyFailureHistory.Prune(keepAddrs)
	globalProvenProxies.Prune(keepAddrs)
	pruneProxyLaunchRecords(keepAddrs)
}

// pruneProxyLaunchRecords drops the source tag and the h3 launch record of each
// proxy that is neither wanted nor registered. A registered proxy keeps both: a
// proxy that left its source still uses them while it drains.
//
// The records are listed before the registry is read, and a launch registers a
// proxy before it writes either record. A proxy launched during the prune is
// therefore not listed, or is found in the registry.
func pruneProxyLaunchRecords(keepAddrs map[string]bool) {
	var sources, launches []string
	scoutSources.Range(func(k, _ any) bool {
		if key, ok := k.(string); ok && !keepAddrs[key] {
			sources = append(sources, key)
		}
		return true
	})
	h3LaunchMutex.Lock()
	for key := range h3LaunchEligible {
		if !keepAddrs[key] {
			launches = append(launches, key)
		}
	}
	h3LaunchMutex.Unlock()
	if len(sources) == 0 && len(launches) == 0 {
		return
	}

	registered := connect.ProxyHealthByKey()
	for _, key := range sources {
		if _, ok := registered[key]; !ok {
			forgetScoutSource(key)
		}
	}
	for _, key := range launches {
		if _, ok := registered[key]; !ok {
			forgetH3Launch(key)
		}
	}
}
