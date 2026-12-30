package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func writeInternalProxyConfigForTest(t *testing.T, home string, addrs []string) {
	t.Helper()
	dir := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir .urnetwork: %v", err)
	}
	cfg := ProxyConfig{
		Auths:   map[string]*ProxyAuth{},
		Servers: make(map[string]string, len(addrs)),
	}
	for _, a := range addrs {
		cfg.Servers[a] = ""
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal proxy config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "proxy"), b, 0o600); err != nil {
		t.Fatalf("write internal proxy config: %v", err)
	}
}

func TestRegisterAndPersistStartupProxiesInlineReload(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("DISABLE_DIRECT_IP", "1")

	prevCounter := atomic.SwapInt64(&proxyIDCounter, 0)
	t.Cleanup(func() { atomic.StoreInt64(&proxyIDCounter, prevCounter) })
	initProxyIDCounter(-1)

	addrs := make([]string, 7)
	for i := range addrs {
		addrs[i] = fmt.Sprintf("198.51.100.%d:1080", i+1)
	}
	writeInternalProxyConfigForTest(t, home, addrs)

	launchSettings := readProxySettings()
	if len(launchSettings) != 7 {
		t.Fatalf("readProxySettings returned %d proxies, want 7", len(launchSettings))
	}
	sourceOf := make(map[string]string, len(launchSettings))
	for _, s := range launchSettings {
		sourceOf[s.Key()] = "internal"
	}

	state := &ProxyState{
		Source:    "",
		StartedAt: time.Now().UTC(),
		Proxies:   map[string]ProxyEntry{},
	}
	if err := registerAndPersistStartupProxies(state, launchSettings, sourceOf, nil); err != nil {
		t.Fatalf("registerAndPersistStartupProxies: %v", err)
	}
	t.Cleanup(func() {
		for _, s := range launchSettings {
			connect.UnregisterProxy(s.Index)
		}
	})

	disk, err := readProxyState()
	if err != nil {
		t.Fatalf("readProxyState after startup: %v", err)
	}
	if len(disk.Proxies) != 7 {
		t.Fatalf("startup proxy.state has %d entries, want 7 (next_id=%d)", len(disk.Proxies), disk.NextID)
	}
	if disk.NextID != 8 {
		t.Fatalf("startup proxy.state next_id=%d, want 8", disk.NextID)
	}

	// Mirror provide(): populate cancelMap and runningAuth, then run the
	// immediate startup reload().
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelMap := make(map[string]context.CancelFunc, len(launchSettings))
	var cancelMu sync.Mutex
	var wg sync.WaitGroup
	for _, s := range launchSettings {
		_, c := context.WithCancel(ctx)
		cancelMap[s.Key()] = c
		defer c()
	}

	reloader := &ProxyReloader{
		cancelMap:       cancelMap,
		cancelMapMu:     &cancelMu,
		runningAuth:     make(map[string]*connect.ProxySettings),
		state:           state,
		sourcePath:      "",
		parentCtx:       ctx,
		wg:              &wg,
		spawnProxy:      func(context.Context, *connect.ProxySettings, bool, bool) {},
		drainingProxies: make(map[string]context.CancelFunc),
	}
	reloader.seedRunningAuth(launchSettings)
	reloader.reload()

	afterReload, err := readProxyState()
	if err != nil {
		t.Fatalf("readProxyState after reload: %v", err)
	}
	if len(afterReload.Proxies) != 7 {
		t.Fatalf("post-reload proxy.state has %d entries, want 7 (next_id=%d)", len(afterReload.Proxies), afterReload.NextID)
	}
	if afterReload.NextID != 8 {
		t.Fatalf("post-reload proxy.state next_id=%d, want 8", afterReload.NextID)
	}
	for _, s := range launchSettings {
		entry, ok := afterReload.Proxies[s.Key()]
		if !ok {
			t.Fatalf("missing proxy.state entry for %s after reload", s.Key())
		}
		if entry.ID != s.Index || entry.ID <= 0 {
			t.Fatalf("entry %s ID=%d, want %d", s.Key(), entry.ID, s.Index)
		}
		if entry.Source != "internal" {
			t.Fatalf("entry %s source=%q, want %q", s.Key(), entry.Source, "internal")
		}
	}

	// Simulate heartbeat health write: all 7 entries should receive "up".
	liveHealth := make(map[string]connect.ProxyHealthStatus, len(launchSettings))
	for _, s := range launchSettings {
		liveHealth[s.Key()] = connect.ProxyHealthStatus{Health: "up"}
	}
	if updated := applyLiveProxyHealth(afterReload, liveHealth); updated != 7 {
		t.Fatalf("applyLiveProxyHealth updated %d entries, want 7", updated)
	}
}

func TestReloadReconcilesMissingRunningProxyState(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("DISABLE_DIRECT_IP", "1")

	prevCounter := atomic.SwapInt64(&proxyIDCounter, 0)
	t.Cleanup(func() { atomic.StoreInt64(&proxyIDCounter, prevCounter) })
	initProxyIDCounter(-1)

	addrs := []string{
		"198.51.100.11:1080",
		"198.51.100.12:1080",
		"198.51.100.13:1080",
	}
	writeInternalProxyConfigForTest(t, home, addrs)

	// Simulate the broken on-disk state: proxies are already running in
	// cancelMap with IDs 1..3, while proxy.state on disk has Proxies: {}.
	if err := writeProxyState(&ProxyState{
		Source:    "",
		StartedAt: time.Now().UTC(),
		NextID:    4,
		Proxies:   map[string]ProxyEntry{},
	}); err != nil {
		t.Fatalf("write empty proxy.state: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	launchSettings := readProxySettings()
	cancelMap := make(map[string]context.CancelFunc, len(launchSettings)+1)
	var cancelMu sync.Mutex
	var wg sync.WaitGroup
	for i, s := range launchSettings {
		s.Index = i + 1
		_, c := context.WithCancel(ctx)
		cancelMap[s.Key()] = c
		defer c()
	}
	_, directCancel := context.WithCancel(ctx)
	cancelMap[directProxyKey] = directCancel
	defer directCancel()

	reloader := &ProxyReloader{
		cancelMap:       cancelMap,
		cancelMapMu:     &cancelMu,
		runningAuth:     make(map[string]*connect.ProxySettings),
		state:           &ProxyState{Proxies: map[string]ProxyEntry{}},
		sourcePath:      "",
		parentCtx:       ctx,
		wg:              &wg,
		spawnProxy:      func(context.Context, *connect.ProxySettings, bool, bool) {},
		drainingProxies: make(map[string]context.CancelFunc),
	}
	reloader.seedRunningAuth(launchSettings)
	reloader.reload()

	repaired, err := readProxyState()
	if err != nil {
		t.Fatalf("readProxyState after reconcile: %v", err)
	}
	if len(repaired.Proxies) != 3 {
		t.Fatalf("reconciled proxy.state has %d entries, want 3", len(repaired.Proxies))
	}
	if _, hasDirect := repaired.Proxies[directProxyKey]; hasDirect {
		t.Fatal("proxy.state must not include direct key")
	}
	for _, s := range launchSettings {
		entry, ok := repaired.Proxies[s.Key()]
		if !ok {
			t.Fatalf("missing reconciled entry for %s", s.Key())
		}
		if entry.ID != s.Index {
			t.Fatalf("reconciled %s ID=%d, want %d", s.Key(), entry.ID, s.Index)
		}
		if entry.Source != "internal" {
			t.Fatalf("reconciled %s source=%q, want %q", s.Key(), entry.Source, "internal")
		}
	}
}
