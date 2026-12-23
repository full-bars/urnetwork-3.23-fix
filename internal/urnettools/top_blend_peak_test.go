package urnettools

import (
	"testing"
	"time"
)

func TestBlendCurrentRatePeakExpiresWithStall(t *testing.T) {
	now := time.Unix(1_790_000_000, 0)
	stalled := blendSeriesData{
		intervalSec: 1,
		nowTotal:    50,
		histTotal:   []float64{100, 50},
		histNewest:  now.Add(-181 * time.Second),
	}
	computeBlendStats(&stalled, 180, now)
	if stalled.peak != 0 || stalled.peakAgeSec != 0 {
		t.Fatalf("stalled current-rate peak = %v age %ds, want zero", stalled.peak, stalled.peakAgeSec)
	}

	// A current rate inside the window remains a peak, dated from the sample
	// clock. The same applies when there is no history at all.
	within := blendSeriesData{
		intervalSec: 1,
		nowTotal:    50,
		histTotal:   []float64{10, 20},
		histNewest:  now.Add(-10 * time.Second),
	}
	computeBlendStats(&within, 180, now)
	if within.peak != 50 || within.peakAgeSec != 10 {
		t.Fatalf("in-window current-rate peak = %v age %ds, want 50 age 10", within.peak, within.peakAgeSec)
	}
	freshOnly := blendSeriesData{
		intervalSec: 1,
		nowTotal:    50,
		histNewest:  now,
	}
	computeBlendStats(&freshOnly, 180, now)
	if freshOnly.peak != 50 || freshOnly.peakAgeSec != 0 {
		t.Fatalf("fresh current-rate peak = %v age %ds, want 50 age 0", freshOnly.peak, freshOnly.peakAgeSec)
	}
	staleOnly := blendSeriesData{
		intervalSec: 1,
		nowTotal:    50,
		histNewest:  now.Add(-181 * time.Second),
	}
	computeBlendStats(&staleOnly, 180, now)
	if staleOnly.peak != 0 || staleOnly.peakAgeSec != 0 {
		t.Fatalf("stale-only current-rate peak = %v age %ds, want zero", staleOnly.peak, staleOnly.peakAgeSec)
	}
}
