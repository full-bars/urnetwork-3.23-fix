package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVitalsRetentionAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vitals.json")
	r := newVitalsRecorder(path)
	for i := 0; i < 9000; i++ {
		r.record(vitalsSample{Unix: int64(i), Goroutines: i})
	}
	fine, coarse := r.history()
	if len(fine) != 360 || fine[0].Unix != 8640 || fine[359].Unix != 8999 {
		t.Fatalf("fine retention: %d %+v %+v", len(fine), fine[0], fine[len(fine)-1])
	}
	if len(coarse) != 1440 || coarse[0].Unix != 365 || coarse[1439].Unix != 8999 {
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
	if len(f) != 360 {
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
	if len(f) != 360 || f[0].Unix != 360 || f[359].Unix != 1 {
		t.Fatal("clock change affected retention")
	}
}
