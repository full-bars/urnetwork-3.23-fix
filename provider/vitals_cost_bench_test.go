package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func BenchmarkVitalsExistingPaths(b *testing.B) {
	home := b.TempDir()
	b.Setenv("HOME", home)
	dir := filepath.Join(home, ".urnetwork")
	if err := os.Mkdir(dir, 0700); err != nil {
		b.Fatal(err)
	}
	state := ProxyState{Proxies: make(map[string]ProxyEntry, 4000)}
	connect.ResetProxyHealthForTesting()
	defer connect.ResetProxyHealthForTesting()
	for i := 0; i < 4000; i++ {
		name := fmt.Sprintf("proxy-%d.example:1234", i)
		state.Proxies[name] = ProxyEntry{}
		connect.RegisterProxy(i, name, name)
		connect.RegisterProxyBandwidth(i)
	}
	data, err := json.Marshal(state)
	if err != nil {
		b.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "proxy.state"), data, 0600); err != nil {
		b.Fatal(err)
	}
	// Approximate the descriptor pressure of a large proxy pool without network I/O.
	files := make([]*os.File, 0, 4000)
	for i := 0; i < 2000; i++ {
		r, w, err := os.Pipe()
		if err != nil {
			b.Fatal(err)
		}
		files = append(files, r, w)
	}
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	stop := make(chan struct{})
	var ready sync.WaitGroup
	ready.Add(100000)
	for i := 0; i < 100000; i++ {
		go func() { ready.Done(); <-stop }()
	}
	ready.Wait()
	defer close(stop)
	r := newVitalsRecorder(filepath.Join(dir, "vitals.json"))
	for i := 0; i < 9000; i++ {
		r.record(vitalsSample{Unix: int64(i), Goroutines: 100000, Proxies: connect.ReadProxyVitals()})
	}
	if err := r.save(); err != nil {
		b.Fatal(err)
	}
	info, err := os.Stat(r.path)
	if err != nil {
		b.Fatal(err)
	}
	b.Logf("snapshot bytes: %d", info.Size())
	activeVitals.Store(r)
	defer activeVitals.CompareAndSwap(r, nil)
	refreshProxyStateMetrics()
	connect.SetExtraMetricsProvider(providerExtraMetrics)
	connect.SetMetricsCacheTTLFunc(func() time.Duration { return 0 })
	defer connect.SetExtraMetricsProvider(nil)
	defer connect.SetMetricsCacheTTLFunc(nil)
	b.Run("sample", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			r.record(collectVitals(incidentSample{at: time.Now(), goroutines: vitalsGoroutines(), heapFrac: heapFracFn()}))
		}
	})
	b.Run("history", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			r.history()
		}
	})
	b.Run("persist_and_refresh", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			refreshProxyStateMetrics()
			if err := r.save(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("metrics_http_render", func(b *testing.B) {
		h := connect.PrometheusHandler()
		req := httptest.NewRequest("GET", "/metrics", nil)
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
		}
	})
	b.Run("provider_extra_cached", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = providerExtraMetrics()
		}
	})
	b.Run("provider_extra_uncached_state", func(b *testing.B) {
		activeVitals.Store(nil)
		defer activeVitals.Store(r)
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = providerExtraMetrics()
		}
	})
	b.Run("internals_uncached", func(b *testing.B) {
		c := &internalsCollector{}
		now := time.Now()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = c.Get(now.Add(time.Duration(i) * time.Second))
		}
	})
}
