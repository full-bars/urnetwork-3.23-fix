package urnettools

import (
	"strings"
	"testing"
	"time"
)

func TestWireRatio(t *testing.T) {
	s := directionFixture(t)
	flat := func(v float64) []float64 { return []float64{v, v, v} }
	d := s.Traffic.Directions
	d.BillableTx.HistoryBps, d.BillableRx.HistoryBps = flat(1<<20), flat(1<<20)
	d.TotalTx.HistoryBps, d.TotalRx.HistoryBps = flat(2<<20), flat(1.6*(1<<20))
	m := &topModel{snap: s, now: time.Now}

	r, ok := m.wireRatio()
	if !ok || r < 1.79 || r > 1.81 {
		t.Fatalf("wire ratio = %v, %v; want 1.8", r, ok)
	}
	if got := m.withWireRatio("Total traffic", 80); !strings.HasSuffix(got, "wire 1.8× billable") {
		t.Errorf("title = %q", got)
	}
	if got := m.withWireRatio("Total traffic", 30); got != "Total traffic" {
		t.Errorf("narrow title = %q, want the ratio left out", got)
	}

	d.BillableTx.HistoryBps, d.BillableRx.HistoryBps = flat(10), flat(10)
	if _, ok := m.wireRatio(); ok {
		t.Error("a nearly idle provider shows a ratio")
	}
}
