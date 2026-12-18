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

func TestProfileDeltaOverfullWindowClampsIdle(t *testing.T) {
	samples := []Sample{{Stack: []string{"main.work"}, Nanos: 3e9}}
	d := profileDelta(samples, time.Second, 1)
	if d.IdleSec != 0 || d.TotalSec != 3 {
		t.Fatalf("delta %+v", d)
	}
}
