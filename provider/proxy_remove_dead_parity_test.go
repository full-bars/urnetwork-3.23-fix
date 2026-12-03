package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// TestLongDownProxyIsSavedAsInactive proves the 3.23 line's aging: the live
// health tier is derived from the down clock (degradedTierFromDuration), and
// the heartbeat saves that tier into proxy.state, so `proxy remove-dead`
// collects a proxy down for 7 days or more as inactive without --degraded.
func TestLongDownProxyIsSavedAsInactive(t *testing.T) {
	connect.ResetProxyHealthForTesting()
	t.Cleanup(connect.ResetProxyHealthForTesting)

	longAddr := "9.9.9.9:1080"
	youngAddr := "9.9.9.10:1080"
	longDown := time.Now().Add(-8 * 24 * time.Hour)
	youngDown := time.Now().Add(-6 * 24 * time.Hour)
	// NoteLiveProxyHealth is the same registry RegisterProxy feeds; the labels
	// here are the last degraded ones a running provider would have saved.
	connect.NoteLiveProxyHealth(longAddr, "long_offline", longDown)
	connect.NoteLiveProxyHealth(youngAddr, "long_offline", youngDown)

	live := connect.ProxyHealthByKey()
	if got := live[longAddr].Health; got != "inactive" {
		t.Fatalf("8-day down health = %q, want inactive", got)
	}
	if got := live[youngAddr].Health; got != "long_offline" {
		t.Fatalf("6-day down health = %q, want long_offline (below the 7 day rule)", got)
	}

	state := &ProxyState{Proxies: map[string]ProxyEntry{
		longAddr:  {ID: 1, Health: "long_offline", Source: "url", DownSince: longDown.Format(time.RFC3339)},
		youngAddr: {ID: 2, Health: "long_offline", Source: "url", DownSince: youngDown.Format(time.RFC3339)},
	}}
	if updated := applyLiveProxyHealth(state, live); updated != 2 {
		t.Fatalf("applyLiveProxyHealth updated %d entries, want 2", updated)
	}
	if err := writeProxyState(state); err != nil {
		t.Fatal(err)
	}
	saved, err := readProxyState()
	if err != nil {
		t.Fatal(err)
	}
	if got := saved.Proxies[longAddr].Health; got != "inactive" {
		t.Fatalf("saved health = %q, want inactive", got)
	}

	_, inactive, degraded, _ := collectRemoveDeadCandidates(saved, removeDeadOptions{}, 80*time.Minute)
	assertCandidatesEqual(t, inactive, longAddr)
	assertCandidatesEqual(t, degraded)

	// A restart starts an empty live registry. The aged label survives the next
	// save (no live entry invents one), so the file still reads inactive until
	// the proxy registers again; a proxy that never comes up then reads dead,
	// which the command collects unconditionally.
	connect.ResetProxyHealthForTesting()
	restart := &ProxyState{Proxies: map[string]ProxyEntry{
		longAddr: {ID: 1, Health: "inactive", Source: "url", DownSince: longDown.Format(time.RFC3339)},
	}}
	if updated := applyLiveProxyHealth(restart, connect.ProxyHealthByKey()); updated != 0 {
		t.Fatalf("a fresh registry updated %d entries, want 0", updated)
	}
	if got := restart.Proxies[longAddr].Health; got != "inactive" {
		t.Fatalf("aged label after restart = %q, want inactive", got)
	}
}

// TestRemoveDeadURLProxyLeavesProxyStateAfterReload covers a URL-sourced proxy
// whose goroutine has already exited (so it is not in the reloader's cancel
// map). removeDeadProxies takes it out of the URL cache and triggers a reload;
// the reload's state prune must drop its proxy.state entry, and must keep the
// entry of a still-cached proxy.
func TestRemoveDeadURLProxyLeavesProxyStateAfterReload(t *testing.T) {
	withTempHome(t)
	connect.ResetProxyHealthForTesting()
	t.Cleanup(connect.ResetProxyHealthForTesting)

	gone := "5.6.7.8:1080"
	kept := "6.7.8.9:1080"
	if err := writeProxyURLState(&ProxyURLState{Cache: map[string]ProxyURLEntry{
		gone: {},
		kept: {},
	}}); err != nil {
		t.Fatal(err)
	}
	state := &ProxyState{
		StartedAt: time.Now().Add(-80 * time.Minute),
		Proxies: map[string]ProxyEntry{
			gone: {ID: 7, Health: "inactive", Source: "url", DownSince: time.Now().Add(-8 * 24 * time.Hour).Format(time.RFC3339)},
			kept: {ID: 8, Health: "up", Source: "url"},
		},
	}
	if err := writeProxyState(state); err != nil {
		t.Fatal(err)
	}

	_, inactive, _, _ := collectRemoveDeadCandidates(state, removeDeadOptions{}, 80*time.Minute)
	assertCandidatesEqual(t, inactive, gone)

	if err := removeDeadProxies(state, map[string][]string{"url": {gone}}); err != nil {
		t.Fatal(err)
	}
	urlState, err := readProxyURLState()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := urlState.Cache[gone]; ok {
		t.Fatalf("%s is still in proxy_url.json after remove-dead", gone)
	}
	if _, ok := urlState.Cache[kept]; !ok {
		t.Fatalf("%s was removed from proxy_url.json by mistake", kept)
	}

	proxyWarmupDone.Store(true)
	t.Cleanup(func() { proxyWarmupDone.Store(false) })

	cancelMapMu := &sync.Mutex{}
	reloader := &ProxyReloader{
		cancelMap:   map[string]context.CancelFunc{},
		cancelMapMu: cancelMapMu,
		state:       state,
		sourcePath:  "",
		parentCtx:   context.Background(),
		wg:          &sync.WaitGroup{},
		spawnProxy: func(proxyCtx context.Context, settings *connect.ProxySettings, isNative bool, isURLSourced bool) {
			<-proxyCtx.Done()
		},
		drainingProxies: map[string]context.CancelFunc{},
	}

	cancelMapMu.Lock()
	_, runningBefore := reloader.cancelMap[gone]
	cancelMapMu.Unlock()
	if runningBefore {
		t.Fatal("test setup invalid: the dead proxy must not be in the reloader's cancel map")
	}

	reloader.reload()

	after, err := readProxyState()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := after.Proxies[gone]; ok {
		t.Fatalf("%s is still in proxy.state after the reload that follows remove-dead", gone)
	}
	if _, ok := after.Proxies[kept]; !ok {
		t.Fatalf("%s was pruned from proxy.state by mistake", kept)
	}
}
