//go:build linux

package main

import (
	"context"
	"io"
	"os"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// TestDiagCost is opt-in because it allocates 512 MiB, starts 100k goroutines
// and records a 30 second CPU profile. Use TMPDIR=/tmp DIAG_COST=1 go test
// ./provider -run ^TestDiagCost$ -v -count=1.
func TestDiagCost(t *testing.T) {
	if os.Getenv("DIAG_COST") != "1" {
		t.Skip("set DIAG_COST=1 for the large capture")
	}
	heap := make([][]byte, 512)
	for i := range heap {
		heap[i] = make([]byte, 1<<20)
		for j := 0; j < len(heap[i]); j += 4096 {
			heap[i][j] = 1
		}
	}
	done := make(chan struct{})
	for i := 0; i < 100000; i++ {
		go func() { <-done }()
	}
	defer close(done)
	env := productionDiagEnv(t.TempDir(), true)
	measure := func(name string, f func()) {
		var a, b syscall.Rusage
		var m, n runtime.MemStats
		runtime.ReadMemStats(&m)
		syscall.Getrusage(syscall.RUSAGE_SELF, &a)
		start := time.Now()
		f()
		elapsed := time.Since(start)
		syscall.Getrusage(syscall.RUSAGE_SELF, &b)
		runtime.ReadMemStats(&n)
		cpu := time.Duration((b.Utime.Sec-a.Utime.Sec)*1e9 + (b.Utime.Usec-a.Utime.Usec)*1e3 + (b.Stime.Sec-a.Stime.Sec)*1e9 + (b.Stime.Usec-a.Stime.Usec)*1e3)
		t.Logf("%s wall=%s cpu=%s gc-pause=%s", name, elapsed, cpu, time.Duration(n.PauseTotalNs-m.PauseTotalNs))
	}
	stats := env.stats
	env.stats = func() (s diagStats) { measure("stats", func() { s = stats() }); return }
	gc := env.runGC
	env.runGC = func() { measure("forced GC", gc) }
	goroutines := env.writeGoroutines
	env.writeGoroutines = func(w io.Writer) (err error) { measure("goroutines grouped", func() { err = goroutines(w) }); return }
	heapProfile := env.writeHeap
	env.writeHeap = func(w io.Writer) (err error) { measure("heap profile", func() { err = heapProfile(w) }); return }
	measure("complete capture", func() {
		if _, err := runDiag(context.Background(), env); err != nil {
			t.Fatal(err)
		}
	})
	runtime.KeepAlive(heap)
}
