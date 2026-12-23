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
	r := newVitalsRecorder(filepath.Join(dir, "vitals"))
	for i := 0; i < 9000; i++ {
		v := connect.ReadProxyVitals()
		v.MovedRx = uint64(i) * 1337101
		v.MovedTx = uint64(i) * 531234
		v.BillableRx = uint64(i) * 41117
		v.BillableTx = uint64(i) * 31119
		r.record(vitalsSample{Unix: int64(i) * 10, Goroutines: 100000 + i%521, HeapFraction: float64(i%1000) / 1000, Proxies: v, HeapObjects: uint64(2000000000 + i*12345), HeapStacks: uint64(300000000 + i*987), HeapGoal: uint64(4000000000 + i*8765), AllocBytes: uint64(i) * 901211, GCCycles: uint64(i / 7), Streams: uint64(i % 1000), RSS: uint64(4000000000 + i*5432), OpenFDs: uint64(4000 + i%19), Load1: float64(i%900) / 100, Load5: float64(i%800) / 100})
	}
	if err := r.persist(); err != nil {
		b.Fatal(err)
	}
	segs, err := vitalsSegmentFiles(r.dir)
	if err != nil {
		b.Fatal(err)
	}
	var segBytes int64
	for _, seg := range segs {
		info, err := os.Stat(filepath.Join(r.dir, seg.name))
		if err != nil {
			b.Fatal(err)
		}
		segBytes += info.Size()
	}
	_, coarseHist := r.history()
	entryBytes := 0
	if len(coarseHist) > 0 {
		line, err := json.Marshal(coarseHist[0])
		if err != nil {
			b.Fatal(err)
		}
		entryBytes = len(line) + 1
	}
	b.Logf("segments: %d files, %d bytes on disk; coarse entry %d bytes (%.2f MB/day at one append per minute)", len(segs), segBytes, entryBytes, float64(entryBytes)*1440/1e6)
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
			// One simulated minute: six cheap synthetic samples complete a
			// coarse bucket, then the once-a-minute disk work runs.
			for j := 0; j < vitalsCoarsePerBucket; j++ {
				r.record(vitalsSample{Unix: int64(i*vitalsCoarsePerBucket + j), Goroutines: 100000})
			}
			refreshProxyStateMetrics()
			if err := r.persist(); err != nil {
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
