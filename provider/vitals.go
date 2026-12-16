package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/metrics"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/urnetwork/connect"
)

// Vitals are bounded snapshots, containing no proxy identities or credentials.
const (
	vitalsFineCapacity   = 361
	vitalsCoarseCapacity = 1441
	vitalsVersion        = 1
	vitalsMaxFileBytes   = 2 << 20
)

type vitalsSample struct {
	Unix         int64               `json:"unix"`
	Goroutines   int                 `json:"goroutines"`
	HeapFraction float64             `json:"heap_fraction"`
	Proxies      connect.ProxyVitals `json:"proxies"`
	HeapObjects  uint64              `json:"heap_objects_bytes"`
	HeapStacks   uint64              `json:"heap_stacks_bytes"`
	HeapGoal     uint64              `json:"heap_goal_bytes"`
	AllocBytes   uint64              `json:"alloc_bytes"`
	GCCycles     uint64              `json:"gc_cycles"`
	Connections  int64               `json:"connections"`
	Streams      uint64              `json:"stream_sequences"`
	RSS          uint64              `json:"rss_bytes"`
	OpenFDs      uint64              `json:"open_fds"`
	Load1        float64             `json:"load1"`
	Load5        float64             `json:"load5"`
}
type vitalsRing struct {
	Values []vitalsSample `json:"values"`
	Next   int            `json:"next"`
	Count  int            `json:"count"`
}

func newVitalsRing(capacity int) vitalsRing {
	return vitalsRing{Values: make([]vitalsSample, capacity)}
}
func (r *vitalsRing) add(s vitalsSample) {
	r.Values[r.Next] = s
	r.Next = (r.Next + 1) % len(r.Values)
	if r.Count < len(r.Values) {
		r.Count++
	}
}
func (r *vitalsRing) read() []vitalsSample {
	out := make([]vitalsSample, r.Count)
	start := (r.Next - r.Count + len(r.Values)) % len(r.Values)
	for i := range out {
		out[i] = r.Values[(start+i)%len(r.Values)]
	}
	return out
}

type vitalsSnapshot struct {
	Version  int        `json:"version"`
	Fine     vitalsRing `json:"fine"`
	Coarse   vitalsRing `json:"coarse"`
	Sequence uint64     `json:"sequence"`
}
type vitalsRecorder struct {
	mu    sync.RWMutex
	state vitalsSnapshot
	path  string
}

func newVitalsRecorder(path string) *vitalsRecorder {
	return &vitalsRecorder{path: path, state: vitalsSnapshot{Version: vitalsVersion, Fine: newVitalsRing(vitalsFineCapacity), Coarse: newVitalsRing(vitalsCoarseCapacity)}}
}
func validVitalsRing(r vitalsRing, capacity int) bool {
	return len(r.Values) == capacity && r.Next >= 0 && r.Next < capacity && r.Count >= 0 && r.Count <= capacity
}
func (r *vitalsRecorder) load() error {
	f, err := os.Open(r.path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() > vitalsMaxFileBytes {
		return errors.New("vitals file too large")
	}
	z, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(z, vitalsMaxFileBytes+1))
	if err != nil {
		z.Close()
		return err
	}
	if err = z.Close(); err != nil {
		return err
	}
	if len(data) > vitalsMaxFileBytes {
		return errors.New("vitals content too large")
	}
	var s vitalsSnapshot
	if err = json.Unmarshal(data, &s); err != nil {
		return err
	}
	if s.Version != vitalsVersion || !validVitalsRing(s.Fine, vitalsFineCapacity) || !validVitalsRing(s.Coarse, vitalsCoarseCapacity) {
		return errors.New("invalid vitals snapshot")
	}
	r.mu.Lock()
	r.state = s
	r.mu.Unlock()
	return nil
}

// Coarse retention takes every sixth sample. It is independent of wall-clock
// changes and retains at least 24 hours when the loop runs at its normal rate.
func (r *vitalsRecorder) record(s vitalsSample) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state.Fine.add(s)
	r.state.Sequence++
	persist := r.state.Sequence%6 == 0
	if persist {
		r.state.Coarse.add(s)
	}
	return persist
}
func (r *vitalsRecorder) history() (fine, coarse []vitalsSample) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.state.Fine.read(), r.state.Coarse.read()
}
func (r *vitalsRecorder) save() error {
	r.mu.RLock()
	data, err := json.Marshal(r.state)
	r.mu.RUnlock()
	if err != nil {
		return err
	}
	if len(data) > vitalsMaxFileBytes {
		return errors.New("vitals snapshot too large")
	}
	var compressed bytes.Buffer
	z, err := gzip.NewWriterLevel(&compressed, gzip.BestSpeed)
	if err != nil {
		return err
	}
	if _, err = z.Write(data); err != nil {
		return err
	}
	if err = z.Close(); err != nil {
		return err
	}
	if compressed.Len() > vitalsMaxFileBytes {
		return errors.New("vitals compressed snapshot too large")
	}
	if err = os.MkdirAll(filepath.Dir(r.path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(r.path), ".vitals-*.tmp")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(compressed.Bytes()); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(name, r.path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(r.path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

var activeVitals atomic.Pointer[vitalsRecorder]

func vitalsGoroutines() int {
	samples := []metrics.Sample{{Name: "/sched/goroutines:goroutines"}}
	metrics.Read(samples)
	if samples[0].Value.Kind() == metrics.KindUint64 {
		return int(samples[0].Value.Uint64())
	}
	return 0
}

func collectVitals(s incidentSample) vitalsSample {
	samples := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}, {Name: "/memory/classes/heap/stacks:bytes"}, {Name: "/gc/heap/goal:bytes"}, {Name: "/gc/heap/allocs:bytes"}, {Name: "/gc/cycles/total:gc-cycles"}}
	metrics.Read(samples)
	value := func(i int) uint64 {
		if samples[i].Value.Kind() == metrics.KindUint64 {
			return samples[i].Value.Uint64()
		}
		return 0
	}
	var resources SnapshotResources
	readProcResources(&resources)
	load1, load5, _ := getSystemLoad()
	return vitalsSample{Unix: s.at.Unix(), Goroutines: s.goroutines, HeapFraction: s.heapFrac, Proxies: connect.ReadProxyVitals(), HeapObjects: value(0), HeapStacks: value(1), HeapGoal: value(2), AllocBytes: value(3), GCCycles: value(4), Connections: int64(connect.ActiveConnectionCount()), Streams: connect.StreamSequencesLive(), RSS: resources.RSSBytes, OpenFDs: resources.OpenFDs, Load1: load1, Load5: load5}
}
func (r *vitalsRecorder) latest() (vitalsSample, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.state.Fine.Count == 0 {
		return vitalsSample{}, false
	}
	return r.state.Fine.Values[(r.state.Fine.Next-1+vitalsFineCapacity)%vitalsFineCapacity], true
}
func (r *vitalsRecorder) observe(s incidentSample) {
	if r.record(collectVitals(s)) {
		refreshProxyStateMetrics()
		if err := r.save(); err != nil {
			critLog("[vitals] persist failed: %v\n", err)
		}
	}
}

func writeVitalsMetrics(b *strings.Builder) {
	r := activeVitals.Load()
	if r == nil {
		return
	}
	s, ok := r.latest()
	if !ok {
		return
	}
	fmt.Fprintf(b, "# HELP urnet_vitals_sample_timestamp_seconds Time of the latest vitals sample.\n# TYPE urnet_vitals_sample_timestamp_seconds gauge\nurnet_vitals_sample_timestamp_seconds %d\n", s.Unix)
	fmt.Fprintf(b, "# HELP urnet_vitals_proxies Proxy transition states in the latest sample.\n# TYPE urnet_vitals_proxies gauge\nurnet_vitals_proxies{state=\"up\"} %d\nurnet_vitals_proxies{state=\"connecting\"} %d\nurnet_vitals_proxies{state=\"parked\"} %d\nurnet_vitals_proxies{state=\"down\"} %d\n", s.Proxies.Up, s.Proxies.Connecting, s.Proxies.Parked, s.Proxies.Down)
	for _, v := range []struct {
		name  string
		value uint64
	}{
		{"goroutines", uint64(s.Goroutines)}, {"heap_objects_bytes", s.HeapObjects}, {"heap_stacks_bytes", s.HeapStacks}, {"heap_goal_bytes", s.HeapGoal}, {"alloc_bytes", s.AllocBytes}, {"gc_cycles", s.GCCycles}, {"connections", uint64(s.Connections)}, {"stream_sequences", s.Streams}, {"rss_bytes", s.RSS}, {"open_fds", s.OpenFDs}, {"moved_rx_bytes", s.Proxies.MovedRx}, {"moved_tx_bytes", s.Proxies.MovedTx}, {"billable_rx_bytes", s.Proxies.BillableRx}, {"billable_tx_bytes", s.Proxies.BillableTx}, {"auth_failures", s.Proxies.AuthFailures}, {"timeouts", s.Proxies.Timeouts}, {"rejections", s.Proxies.Rejections}, {"transport_drops", s.Proxies.TransportDrops},
	} {
		fmt.Fprintf(b, "# HELP urnet_vitals_%s Value at the latest vitals sample.\n# TYPE urnet_vitals_%s gauge\nurnet_vitals_%s %d\n", v.name, v.name, v.name, v.value)
	}
	fmt.Fprintf(b, "# HELP urnet_vitals_heap_fraction Heap fraction at the latest vitals sample.\n# TYPE urnet_vitals_heap_fraction gauge\nurnet_vitals_heap_fraction %g\n# HELP urnet_vitals_load1 One minute system load at the latest vitals sample.\n# TYPE urnet_vitals_load1 gauge\nurnet_vitals_load1 %g\n# HELP urnet_vitals_load5 Five minute system load at the latest vitals sample.\n# TYPE urnet_vitals_load5 gauge\nurnet_vitals_load5 %g\n", s.HeapFraction, s.Load1, s.Load5)

}

// The state file may also be changed by another process, so refresh this
// bounded summary periodically rather than caching a pointer to its proxy map.
var cachedProxyStateMetrics atomic.Pointer[string]

func refreshProxyStateMetrics() {
	state, err := readProxyState()
	if err != nil {
		return
	}
	rendered := renderProxyStateMetrics(state)
	cachedProxyStateMetrics.Store(&rendered)
}
func proxyStateMetricsForScrape() string {
	if activeVitals.Load() != nil {
		if p := cachedProxyStateMetrics.Load(); p != nil {
			return *p
		}
		return ""
	}
	state, err := readProxyState()
	if err != nil {
		return ""
	}
	return renderProxyStateMetrics(state)
}
