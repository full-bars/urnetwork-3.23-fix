package main

import (
	"github.com/urnetwork/connect"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVitalsRetentionAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vitals.json")
	r := newVitalsRecorder(path)
	for i := 0; i < 9000; i++ {
		r.record(vitalsSample{Unix: int64(i), Goroutines: i})
	}
	fine, coarse := r.history()
	if len(fine) != 361 || fine[0].Unix != 8639 || fine[360].Unix != 8999 {
		t.Fatalf("fine retention: %d %+v %+v", len(fine), fine[0], fine[len(fine)-1])
	}
	if len(coarse) != 1441 || coarse[0].Unix != 359 || coarse[1440].Unix != 8999 {
		t.Fatalf("coarse retention: %d %+v %+v", len(coarse), coarse[0], coarse[len(coarse)-1])
	}
	if err := r.save(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("mode: %v %v", info, err)
	}
	restored := newVitalsRecorder(path)
	if err := restored.load(); err != nil {
		t.Fatal(err)
	}
	f, c := restored.history()
	if len(f) != len(fine) || len(c) != len(coarse) || f[0] != fine[0] || c[0] != coarse[0] {
		t.Fatal("restart lost history")
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := restored.load(); err == nil {
		t.Fatal("accepted truncated snapshot")
	}
	f, _ = restored.history()
	if len(f) != 361 {
		t.Fatal("corrupt file replaced good in-memory state")
	}
}
func TestVitalsClockChangesAndConcurrentReads(t *testing.T) {
	r := newVitalsRecorder(filepath.Join(t.TempDir(), "vitals"))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 10000; i++ {
			r.record(vitalsSample{Unix: int64(10000 - i)})
		}
	}()
	for i := 0; i < 1000; i++ {
		r.history()
	}
	<-done
	f, _ := r.history()
	if len(f) != 361 || f[0].Unix != 361 || f[360].Unix != 1 {
		t.Fatal("clock change affected retention")
	}
}

func TestVitalsControlAndMetrics(t *testing.T) {
	r := newVitalsRecorder(filepath.Join(t.TempDir(), "vitals"))
	activeVitals.Store(r)
	t.Cleanup(func() { activeVitals.CompareAndSwap(r, nil) })
	r.record(vitalsSample{Unix: 123, Goroutines: 22, Proxies: connect.ProxyVitals{Up: 3}})
	res := handleControlRequest(nil, controlRequest{Cmd: "vitals"})
	if !res.OK || res.Vitals == nil || len(res.Vitals.Fine) != 1 || res.Vitals.Fine[0].Unix != 123 {
		t.Fatalf("control: %+v", res)
	}
	var b strings.Builder
	writeVitalsMetrics(&b)
	if !strings.Contains(b.String(), "urnet_vitals_proxies{state=\"up\"} 3") || !strings.Contains(b.String(), "urnet_vitals_goroutines 22") {
		t.Fatalf("metrics: %s", b.String())
	}
}
