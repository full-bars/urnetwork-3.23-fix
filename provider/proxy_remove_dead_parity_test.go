package main

import (
	"context"
	"os"
	"path/filepath"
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
	parentCtx, cancelParent := context.WithCancel(context.Background())
	reloader := &ProxyReloader{
		cancelMap:   map[string]context.CancelFunc{},
		cancelMapMu: cancelMapMu,
		state:       state,
		sourcePath:  "",
		parentCtx:   parentCtx,
		wg:          &sync.WaitGroup{},
		spawnProxy: func(proxyCtx context.Context, settings *connect.ProxySettings, isNative bool, isURLSourced bool) {
			<-proxyCtx.Done()
		},
		drainingProxies: map[string]context.CancelFunc{},
	}
	// The reload launches its workers against the parent context. Cancel it
	// and join them before the registry cleanup runs, so no worker outlives
	// the test or registers health after the reset.
	t.Cleanup(func() {
		cancelParent()
		done := make(chan struct{})
		go func() {
			reloader.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("proxy workers did not stop during cleanup")
		}
	})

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

	// Nothing else cancels the workers the reload launched. Releasing the
	// parent context must be enough to join them; a worker that outlives the
	// test can register health after the registry reset.
	cancelParent()
	joined := make(chan struct{})
	go func() {
		reloader.wg.Wait()
		close(joined)
	}()
	select {
	case <-joined:
	case <-time.After(2 * time.Second):
		t.Fatal("proxy workers launched by the reload outlived the test's parent context")
	}
}

// TestRemoveDeadDropsProxyStateWithoutReload covers the removal itself: the
// command must take the removed identities out of proxy.state, not wait for a
// reload. With the provider stopped no reload runs, and a cycle whose
// proxy_url.json cannot be read skips the prune by design, so before this the
// removed proxy kept showing in `proxy refresh`. A file entry is only dropped
// when there is a file source to remove it from, and pressure shedding (which
// keeps a proxy's ID and history for its return) goes through its own path.
func TestRemoveDeadDropsProxyStateWithoutReload(t *testing.T) {
	withTempHome(t)

	goneURL := "4.4.4.4:1080"
	goneInternal := "3.3.3.3:1080"
	fileNoSource := "6.6.6.6:1080"
	kept := "5.5.5.5:1080"
	if err := writeProxyURLState(&ProxyURLState{Cache: map[string]ProxyURLEntry{goneURL: {}, kept: {}}}); err != nil {
		t.Fatal(err)
	}
	if err := writeProxyState(&ProxyState{Proxies: map[string]ProxyEntry{
		goneURL:      {ID: 1, Health: "inactive", Source: "url"},
		goneInternal: {ID: 2, Health: "inactive", Source: "internal"},
		fileNoSource: {ID: 3, Health: "inactive", Source: "file"},
		kept:         {ID: 4, Health: "up", Source: "url"},
	}}); err != nil {
		t.Fatal(err)
	}

	state, err := readProxyState()
	if err != nil {
		t.Fatal(err)
	}
	// No reload follows this call: that is the whole point.
	if err := removeDeadProxies(state, map[string][]string{
		"url":      {goneURL},
		"internal": {goneInternal},
		"file":     {fileNoSource},
	}); err != nil {
		t.Fatal(err)
	}

	after, err := readProxyState()
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{goneURL, goneInternal} {
		if _, ok := after.Proxies[gone]; ok {
			t.Errorf("%s is still in proxy.state after remove-dead (no reload ran)", gone)
		}
	}
	if _, ok := after.Proxies[fileNoSource]; !ok {
		t.Errorf("%s (source=file, no file source configured) was dropped from proxy.state", fileNoSource)
	}
	if _, ok := after.Proxies[kept]; !ok {
		t.Errorf("%s was dropped from proxy.state", kept)
	}
}

// TestShedProxiesKeepProxyState pins the pressure-shed path: a shed proxy may
// come back through a later fetch, so shedding must not drop its ID/history
// the way remove-dead drops a removed proxy's.
func TestShedProxiesKeepProxyState(t *testing.T) {
	withTempHome(t)

	addr := "7.7.7.7:1080"
	if err := writeProxyURLState(&ProxyURLState{Cache: map[string]ProxyURLEntry{addr: {}}}); err != nil {
		t.Fatal(err)
	}
	if err := writeProxyState(&ProxyState{Proxies: map[string]ProxyEntry{
		addr: {ID: 9, Health: "up", Source: "url"},
	}}); err != nil {
		t.Fatal(err)
	}

	state, err := readProxyState()
	if err != nil {
		t.Fatal(err)
	}
	if err := shedProxiesFromSources(state, map[string][]string{"url": {addr}}); err != nil {
		t.Fatal(err)
	}

	after, err := readProxyState()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := after.Proxies[addr]; !ok {
		t.Fatalf("%s lost its proxy.state entry when it was shed; a shed proxy keeps its ID and history", addr)
	}
}

// TestRemoveDeadProxiesKeepsStateWhenReloadTriggerFails covers a removal whose
// reload trigger cannot be written. The running provider is then never told,
// and with the provider stopped nothing else picks the removal up, so the
// removed proxy.state entries come back and running the command again retries
// the whole removal.
func TestRemoveDeadProxiesKeepsStateWhenReloadTriggerFails(t *testing.T) {
	withTempHome(t)

	addr := "4.4.4.4:1080"
	if err := writeProxyURLState(&ProxyURLState{Cache: map[string]ProxyURLEntry{addr: {}}}); err != nil {
		t.Fatal(err)
	}
	if err := writeProxyState(&ProxyState{Proxies: map[string]ProxyEntry{
		addr: {ID: 2, Health: "inactive", Source: "url"},
	}}); err != nil {
		t.Fatal(err)
	}
	state, err := readProxyState()
	if err != nil {
		t.Fatal(err)
	}

	reloadPath, err := proxyReloadPath()
	if err != nil {
		t.Fatal(err)
	}
	blockedBy := func() {
		// A non-empty directory where the trigger file belongs makes the
		// final rename fail, which is what a full or read-only state
		// directory does in production.
		if err := os.MkdirAll(filepath.Join(reloadPath, "block"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	resetTriggerDebounce := func() {
		lastReloadTriggerTime.Lock()
		lastReloadTriggerTime.ts = time.Time{}
		lastReloadTriggerTime.Unlock()
	}
	blockedBy()
	resetTriggerDebounce()

	if err := removeDeadProxies(state, map[string][]string{"url": {addr}}); err == nil {
		t.Fatal("the failed reload trigger was not reported")
	}
	after, err := readProxyState()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := after.Proxies[addr]; !ok {
		t.Fatalf("%s lost its proxy.state entry with the trigger unwritten, so a rerun has nothing to remove", addr)
	}

	// Clear the blockage and run the command again: the restored entry is
	// collected once more and this time the trigger is written.
	if err := os.RemoveAll(reloadPath); err != nil {
		t.Fatal(err)
	}
	resetTriggerDebounce()
	state, err = readProxyState()
	if err != nil {
		t.Fatal(err)
	}
	if err := removeDeadProxies(state, map[string][]string{"url": {addr}}); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	after, err = readProxyState()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := after.Proxies[addr]; ok {
		t.Fatalf("%s is still in proxy.state after the retry", addr)
	}
	if seq, err := readReloadSeq(reloadPath); err != nil || seq == 0 {
		t.Fatalf("the retry did not write the reload trigger: seq %d, %v", seq, err)
	}
}

func TestRemoveDeadProxiesKeepsStateWhenConfigWriteFails(t *testing.T) {
	withTempHome(t)

	addr := "5.5.5.5:1080"
	if err := writeProxyState(&ProxyState{Proxies: map[string]ProxyEntry{
		addr: {ID: 3, Health: "inactive", Source: "internal"},
	}}); err != nil {
		t.Fatal(err)
	}
	state, err := readProxyState()
	if err != nil {
		t.Fatal(err)
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	// a non-empty directory where the config file belongs makes the write fail
	if err := os.MkdirAll(filepath.Join(userHome, ".urnetwork", "proxy", "block"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := removeDeadProxies(state, map[string][]string{"internal": {addr}}); err == nil {
		t.Fatal("removal reported success although the proxy config was not written")
	}
	after, err := readProxyState()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := after.Proxies[addr]; !ok {
		t.Fatal("state entry was forgotten although the proxy is still configured")
	}
}
