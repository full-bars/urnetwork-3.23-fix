package cpuwindow

import (
	"math"
	"testing"
	"time"
)

// With no GC in the window the runtime counters do not move, and the split
// comes from the profile: GC stacks count as GC, the rest as user time, and the
// unused capacity as idle.
func TestProfileDeltaFromSamplesOnly(t *testing.T) {
	samples := []Sample{
		{Stack: []string{"runtime.gcBgMarkWorker"}, Nanos: 200e6},
		{Stack: []string{"main.work"}, Nanos: 800e6},
	}
	d := profileDelta(samples, 5*time.Second, 4)
	if math.Abs(d.TotalSec-20) > 1e-9 || math.Abs(d.GCSec-0.2) > 1e-9 || math.Abs(d.UserSec-0.8) > 1e-9 || math.Abs(d.IdleSec-19) > 1e-9 {
		t.Fatalf("delta %+v", d)
	}
	if r := Aggregate(samples, d, 0, false); !r.Valid {
		t.Fatalf("aggregate rejected the profile-only delta: %+v", r)
	}
}

// A runtime delta that spans many windows or none is replaced by the profile
// figures. A delta close to one window is kept.
func TestWindowDeltaChecksTheSpan(t *testing.T) {
	samples := []Sample{{Stack: []string{"main.work"}, Nanos: 1e9}}
	window := 5 * time.Second
	long := RuntimeDelta{TotalSec: 400, IdleSec: 390, GCSec: 5, UserSec: 5}
	if d := windowDelta(long, samples, window, 4); d.TotalSec != 20 || d.UserSec != 1 {
		t.Fatalf("long span kept: %+v", d)
	}
	if d := windowDelta(RuntimeDelta{}, samples, window, 4); d.TotalSec != 20 {
		t.Fatalf("empty delta kept: %+v", d)
	}
	short := RuntimeDelta{TotalSec: 5, IdleSec: 4, UserSec: 1}
	if d := windowDelta(short, samples, window, 4); d.TotalSec != 20 {
		t.Fatalf("short span kept: %+v", d)
	}
	for _, total := range []float64{10, 20, 40} {
		in := RuntimeDelta{TotalSec: total, IdleSec: total - 1, UserSec: 1}
		if d := windowDelta(in, samples, window, 4); d != in {
			t.Fatalf("aligned span %v replaced: %+v", total, d)
		}
	}
}

// A runtime span of the right length that was taken from an earlier, idle
// interval does not match the busy profile, so the profile figures are used.
func TestWindowDeltaRejectsAShiftedSpan(t *testing.T) {
	samples := []Sample{{Stack: []string{"main.work"}, Nanos: 4e9}}
	shifted := RuntimeDelta{TotalSec: 5, IdleSec: 5}
	if d := windowDelta(shifted, samples, time.Second, 5); d.UserSec != 4 || d.TotalSec != 5 {
		t.Fatalf("shifted span kept: %+v", d)
	}
	matching := RuntimeDelta{TotalSec: 5, IdleSec: 1, UserSec: 4}
	if d := windowDelta(matching, samples, time.Second, 5); d != matching {
		t.Fatalf("matching span replaced: %+v", d)
	}
}

// Lost profile records are not user time and not idle time. Small losses stay
// unattributed. Large losses leave too little to split, so Aggregate refuses.
func TestProfileDeltaKeepsLostTimeUnattributed(t *testing.T) {
	lostStack := []string{"runtime/pprof.lostProfileEvent"}
	samples := []Sample{
		{Stack: []string{"main.work"}, Nanos: 2e9},
		{Stack: lostStack, Nanos: 1e9},
	}
	d := profileDelta(samples, time.Second, 5)
	if d.UserSec != 2 || d.GCSec != 0 || d.IdleSec != 2 || d.TotalSec != 5 {
		t.Fatalf("delta %+v", d)
	}
	if r := Aggregate(samples, d, 1, false); !r.Valid || r.Rows[Idle] != 500 {
		t.Fatalf("small loss: %+v", r)
	}
	heavy := []Sample{
		{Stack: []string{"main.work"}, Nanos: 1e9},
		{Stack: lostStack, Nanos: 4e9},
	}
	d = profileDelta(heavy, time.Second, 5)
	if d.UserSec != 1 || d.IdleSec != 0 {
		t.Fatalf("heavy delta %+v", d)
	}
	if r := Aggregate(heavy, d, 4, false); r.Valid {
		t.Fatalf("heavy loss accepted: %+v", r)
	}
}

// Equal busy time with a different user and GC split is a shifted span too.
// Scavenging counts with GC.
func TestWindowDeltaComparesUserAndGCSeparately(t *testing.T) {
	samples := []Sample{{Stack: []string{"main.work"}, Nanos: 4e9}}
	gcHeavy := RuntimeDelta{TotalSec: 5, IdleSec: 1, GCSec: 4}
	if d := windowDelta(gcHeavy, samples, time.Second, 5); d.UserSec != 4 || d.GCSec != 0 {
		t.Fatalf("shifted split kept: %+v", d)
	}
	scavenge := RuntimeDelta{TotalSec: 5, IdleSec: 1, ScavengeSec: 4}
	if d := windowDelta(scavenge, samples, time.Second, 5); d.UserSec != 4 || d.ScavengeSec != 0 {
		t.Fatalf("shifted scavenge kept: %+v", d)
	}
	gcSamples := []Sample{{Stack: []string{"runtime.gcBgMarkWorker"}, Nanos: 4e9}}
	gcWithScavenge := RuntimeDelta{TotalSec: 5, IdleSec: 1, GCSec: 3, ScavengeSec: 1}
	if d := windowDelta(gcWithScavenge, gcSamples, time.Second, 5); d != gcWithScavenge {
		t.Fatalf("matching GC and scavenge replaced: %+v", d)
	}
}

// Capacity uses the measured profiling time when the sleep ran late.
func TestMeasuredWindow(t *testing.T) {
	if got := measuredWindow(5*time.Second, 8*time.Second); got != 8*time.Second {
		t.Fatalf("late sleep: %v", got)
	}
	if got := measuredWindow(5*time.Second, 5*time.Second); got != 5*time.Second {
		t.Fatalf("exact: %v", got)
	}
	if got := measuredWindow(5*time.Second, -time.Second); got != 5*time.Second {
		t.Fatalf("clock back: %v", got)
	}
	samples := []Sample{{Stack: []string{"main.work"}, Nanos: 4e9}}
	d := profileDelta(samples, measuredWindow(5*time.Second, 8*time.Second), 1)
	if d.TotalSec != 8 || d.IdleSec != 4 {
		t.Fatalf("capacity not measured: %+v", d)
	}
}

// The window ends when sampling stops, not when the profile writer finishes.
func TestStopProfileMeasuresBeforeTheDrain(t *testing.T) {
	began := time.Unix(100, 0)
	now := began.Add(5 * time.Second)
	stopped := false
	got := stopProfile(began, func() time.Time { return now }, func() {
		stopped = true
		now = now.Add(time.Second)
	})
	if !stopped || got != 5*time.Second {
		t.Fatalf("stopped=%v elapsed=%v", stopped, got)
	}
}

func TestProfileDeltaOverfullWindowClampsIdle(t *testing.T) {
	samples := []Sample{{Stack: []string{"main.work"}, Nanos: 3e9}}
	d := profileDelta(samples, time.Second, 1)
	if d.IdleSec != 0 || d.TotalSec != 3 {
		t.Fatalf("delta %+v", d)
	}
}
