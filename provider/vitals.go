package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/urnetwork/connect"
)

// Vitals are bounded snapshots, containing no proxy identities or credentials.
const (
	vitalsFineCapacity   = 360
	vitalsCoarseCapacity = 1440
	vitalsVersion        = 1
	vitalsMaxFileBytes   = 2 << 20
)

type vitalsSample struct {
	Unix         int64               `json:"unix"`
	Goroutines   int                 `json:"goroutines"`
	HeapFraction float64             `json:"heap_fraction"`
	Proxies      connect.ProxyVitals `json:"proxies"`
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
	var s vitalsSnapshot
	if err = json.NewDecoder(f).Decode(&s); err != nil {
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
	if err = os.MkdirAll(filepath.Dir(r.path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(r.path), ".vitals-*.tmp")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(data); err != nil {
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
func (r *vitalsRecorder) observe(s incidentSample) {
	if r.record(vitalsSample{Unix: s.at.Unix(), Goroutines: s.goroutines, HeapFraction: s.heapFrac, Proxies: connect.ReadProxyVitals()}) {
		if err := r.save(); err != nil {
			critLog("[vitals] persist failed: %v\n", err)
		}
	}
}
