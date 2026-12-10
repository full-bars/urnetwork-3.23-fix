package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestRemoveDeadRechecksPersistedPlatformHold(t *testing.T) {
	home := withTempHome(t)
	file := filepath.Join(home, "proxies.txt")
	contents := []byte("1.1.1.1:1080:u:p\n2.2.2.2:1080:u:p\n")
	if err := os.WriteFile(file, contents, 0600); err != nil {
		t.Fatal(err)
	}
	heldKey := identityKey("1.1.1.1:1080", "u")
	deadKey := identityKey("2.2.2.2:1080", "u")
	state := &ProxyState{Source: file, Proxies: map[string]ProxyEntry{
		heldKey: {Health: "dead", Source: "file"},
		deadKey: {Health: "dead", Source: "file"},
	}}
	candidates, _, _, _ := collectRemoveDeadCandidates(state, removeDeadOptions{}, 2*time.Hour)
	assertCandidatesEqual(t, candidates, heldKey, deadKey)
	// The hold starts after selection while proxy.state still says dead.
	now := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	status := connect.ClientLimitStatus{Exceeded: true, RetryTime: now.Add(time.Hour)}
	if err := persistClientLimitHold(connect.NewId().String(), status, now, heldKey); err != nil {
		t.Fatal(err)
	}
	if err := removeDeadProxies(state, map[string][]string{"file": {heldKey, deadKey}}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "1.1.1.1:1080:u:p\n" {
		t.Fatalf("file after cleanup = %q, want only the held identity", got)
	}
}

func TestURLCleanupRechecksPlatformHoldAfterLiveSnapshot(t *testing.T) {
	withTempHome(t)
	const addr = "4.4.4.4:1080"
	if err := writeProxyURLState(&ProxyURLState{Cache: map[string]ProxyURLEntry{addr: {}}}); err != nil {
		t.Fatal(err)
	}
	state := &ProxyState{Proxies: map[string]ProxyEntry{
		addr: {Health: "inactive", Source: "url"},
	}}
	if err := writeProxyState(state); err != nil {
		t.Fatal(err)
	}

	previous := liveProxyHealthByKey
	t.Cleanup(func() { liveProxyHealthByKey = previous })
	liveProxyHealthByKey = func() map[string]connect.ProxyHealthStatus {
		now := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
		status := connect.ClientLimitStatus{Exceeded: true, RetryTime: now.Add(time.Hour)}
		if err := persistClientLimitHold(connect.NewId().String(), status, now, addr); err != nil {
			t.Fatal(err)
		}
		return nil
	}
	if removed := runProxyURLCleanupOnce("url"); removed != 0 {
		t.Fatalf("cleanup removed %d proxies after a hold began, want 0", removed)
	}
	urlState, err := readProxyURLState()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := urlState.Cache[addr]; !ok {
		t.Fatal("held address was removed from URL cache")
	}
}

func TestURLRemovalProtectsAnyHeldIdentityAtAddress(t *testing.T) {
	withTempHome(t)
	const addr = "4.4.4.4:1080"
	const other = "5.5.5.5:1080"
	if err := writeProxyURLState(&ProxyURLState{Cache: map[string]ProxyURLEntry{addr: {}, other: {}}}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	status := connect.ClientLimitStatus{Exceeded: true, RetryTime: now.Add(time.Hour)}
	if err := persistClientLimitHold(connect.NewId().String(), status, now, identityKey(addr, "held")); err != nil {
		t.Fatal(err)
	}
	candidates := map[string][]string{"url": {identityKey(addr, "dead"), other}}
	if err := removeDeadProxies(&ProxyState{}, candidates); err != nil {
		t.Fatal(err)
	}
	state, err := readProxyURLState()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := state.Cache[addr]; !ok {
		t.Fatal("cleanup removed the address of a different held identity")
	}
	if _, ok := state.Cache[other]; ok {
		t.Fatal("cleanup kept the unrelated dead address")
	}
}
