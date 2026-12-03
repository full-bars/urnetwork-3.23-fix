package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestLifetimeConcurrentWritersMergeDeltas(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	a, b := loadLifetimeMetrics(path), loadLifetimeMetrics(path)
	a.Add(1, 0, 0, 0, 0, 0, 10)
	a.AddMoved(100)
	b.Add(2, 0, 0, 0, 0, 0, 20)
	b.AddMoved(200)
	a.Flush()
	b.Flush()
	a.Add(4, 0, 0, 0, 0, 0, 40)
	a.AddMoved(400)
	a.Flush()
	got := loadLifetimeMetrics(path)
	pqe, _, _, _, _, _, billed := got.Snapshot()
	gotBill, gotMoved := got.TrafficTotals()
	if pqe != 7 || billed != 70 || gotBill != 70 || gotMoved != 700 {
		t.Fatalf("merged pqe=%d billed=%d/%d moved=%d", pqe, billed, gotBill, gotMoved)
	}
}

func TestLifetimeHotswapOverlapParentDrainAndSuccessorWrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lifetime.json")

	// Seed pre-hotswap persisted state.
	seed := loadLifetimeMetrics(path)
	seed.Add(10, 2, 3, 1, 4, 5, 1000)
	seed.AddMoved(2500)
	seed.Flush()

	// Both parent (draining) and successor (live) load the same store.
	parent := loadLifetimeMetrics(path)
	successor := loadLifetimeMetrics(path)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 25; i++ {
			parent.Add(1, 0, 0, 0, 0, 0, 100)
			parent.AddMoved(250)
			if i%5 == 0 {
				parent.Flush()
			}
		}
		parent.Flush()
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 25; i++ {
			successor.Add(0, 1, 0, 0, 0, 0, 200)
			successor.AddMoved(500)
			if i%4 == 0 {
				successor.Flush()
			}
		}
		successor.Flush()
	}()
	wg.Wait()

	// Verify exact sum on disk: seed + 25*parent + 25*successor.
	wantPQE := uint64(10 + 25)
	wantClas := uint64(2 + 25)
	wantBill := uint64(1000 + 25*100 + 25*200)
	wantMoved := uint64(2500 + 25*250 + 25*500)

	got := loadLifetimeMetrics(path)
	pqe, clas, _, _, _, _, billed := got.Snapshot()
	gotBill, gotMoved := got.TrafficTotals()
	if pqe != wantPQE || clas != wantClas || billed != wantBill || gotBill != wantBill || gotMoved != wantMoved {
		t.Fatalf("overlap totals = pqe:%d clas:%d bill:%d/%d moved:%d, want pqe:%d clas:%d bill:%d moved:%d",
			pqe, clas, billed, gotBill, gotMoved, wantPQE, wantClas, wantBill, wantMoved)
	}

	// Ensure atomic temp+rename left no stray temporary files behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".lifetime-metrics-") || strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("stray temp file left in state dir: %s", e.Name())
		}
	}
}

func TestLifetimeIdleSuccessorSyncsParentFinalDrain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	seed := loadLifetimeMetrics(path)
	seed.Add(1, 0, 0, 0, 0, 0, 100)
	seed.AddMoved(300)
	seed.Flush()

	parent := loadLifetimeMetrics(path)
	successor := loadLifetimeMetrics(path)

	// Parent drains final traffic and exits; successor has received no traffic yet.
	parent.Add(2, 0, 0, 0, 0, 0, 500)
	parent.AddMoved(900)
	parent.Flush()

	// Successor's periodic sync must pick up parent's drained totals even when idle.
	successor.trafficMu.Lock()
	successor.syncTrafficEpoch()
	successor.trafficMu.Unlock()

	bill, moved := successor.TrafficTotals()
	pqe, _, _, _, _, _, _ := successor.Snapshot()
	if pqe != 3 || bill != 600 || moved != 1200 {
		t.Fatalf("idle successor after parent drain: pqe=%d bill=%d moved=%d, want 3/600/1200", pqe, bill, moved)
	}
}

func TestLifetimeResetAddsUncommittedStaleTraffic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	a, b := loadLifetimeMetrics(path), loadLifetimeMetrics(path)
	a.Add(1, 0, 0, 0, 0, 0, 10)
	a.AddMoved(30)
	b.Add(2, 0, 0, 0, 0, 0, 20)
	b.AddMoved(60)
	a.Flush()
	if err := a.ResetTraffic(); err != nil {
		t.Fatal(err)
	}
	// Successor records post-reset traffic before stale parent flushes.
	a.Add(0, 0, 0, 0, 0, 0, 7)
	a.AddMoved(19)
	a.Flush()

	// Stale parent flushes pre-reset deltas: join the new epoch without clobbering post-reset bytes.
	b.Flush()
	got := loadLifetimeMetrics(path)
	pqe, _, _, _, _, _, billed := got.Snapshot()
	gotBill, gotMoved := got.TrafficTotals()
	if pqe != 3 || billed != 27 || gotBill != 27 || gotMoved != 79 {
		t.Fatalf("after reset pqe=%d billed=%d/%d moved=%d, want 3/27/79", pqe, billed, gotBill, gotMoved)
	}
}

// Committed traffic belongs to the old epoch and must not be restored by a stale writer.
func TestLifetimeResetDoesNotRestoreCommittedTraffic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	a := loadLifetimeMetrics(path)
	a.Add(0, 0, 0, 0, 0, 0, 100)
	a.AddMoved(200)
	a.Flush()
	b := loadLifetimeMetrics(path)
	if err := a.ResetTraffic(); err != nil {
		t.Fatal(err)
	}
	a.Add(0, 0, 0, 0, 0, 0, 7)
	a.AddMoved(19)
	a.Flush()
	b.Add(1, 0, 0, 0, 0, 0, 0)
	b.Flush()
	bill, moved := loadLifetimeMetrics(path).TrafficTotals()
	if bill != 7 || moved != 19 {
		t.Fatalf("traffic = %d/%d, want 7/19", bill, moved)
	}
}
