package tui

import (
	"math"
	"time"
)

const (
	// graphAxisHeadroom puts the target axis slightly above the visible peak so
	// small fluctuations do not trigger constant rescaling.
	graphAxisHeadroom = 1.25
	// graphAxisLowFrac is the fraction of the current target below which the
	// peak must stay before the axis begins easing down.
	graphAxisLowFrac = 0.60
	// graphAxisRiseAlpha is the fraction of the remaining upward gap closed per
	// frame. Fast upward easing keeps sudden spikes visible quickly without a
	// single-frame snap.
	graphAxisRiseAlpha = 0.45
	// graphAxisFallAlpha is the fraction of the remaining downward gap closed
	// per frame. Slow downward easing lets the plot settle smoothly.
	graphAxisFallAlpha = 0.12
	// graphAxisSnapEps snaps Current to Target once within 0.5% so easing
	// converges in a finite number of frames.
	graphAxisSnapEps = 0.005
)

// GraphAxisEase eases a graph's axis ceiling toward a nice target with bounded
// per-frame steps: fast when rising, slow when falling. It is driven only by
// its inputs (peak and now), so tests with a fake clock are deterministic.
type GraphAxisEase struct {
	Current  float64
	Target   float64
	LowSince time.Time
}

// Reset clears the easing state so the next non-zero peak snaps immediately.
func (e *GraphAxisEase) Reset() { *e = GraphAxisEase{} }

// Step advances the axis ceiling by one frame toward the target for peak and
// returns the ceiling to draw with. The first non-zero peak initializes
// Current directly so a newly opened chart does not ramp up from zero.
func (e *GraphAxisEase) Step(peak float64, now time.Time, binary bool, hold time.Duration) float64 {
	if math.IsNaN(peak) || math.IsInf(peak, 0) || peak < 0 {
		peak = 0
	}
	want := NiceCeil(peak*graphAxisHeadroom, binary)
	if peak == 0 {
		want = 0
	}

	// First non-zero reading: initialize directly so single-frame renders and
	// fresh views start at the right scale.
	if e.Current <= 0 {
		e.Current = want
		e.Target = want
		e.LowSince = time.Time{}
		return e.Current
	}

	// Update target: raise immediately when the peak outgrows the target, lower
	// only after the peak has stayed low for the hold duration.
	switch {
	case peak > e.Target || want > e.Target:
		e.Target = want
		e.LowSince = time.Time{}
	case e.Target > 0 && want <= e.Target*graphAxisLowFrac:
		if e.LowSince.IsZero() {
			e.LowSince = now
		} else if now.Sub(e.LowSince) >= hold {
			e.Target = want
			e.LowSince = time.Time{}
		}
	default:
		e.LowSince = time.Time{}
	}

	// Ease Current toward Target with a bounded per-frame step.
	if e.Current < e.Target {
		gap := e.Target - e.Current
		if gap <= e.Target*graphAxisSnapEps {
			e.Current = e.Target
		} else {
			e.Current += gap * graphAxisRiseAlpha
		}
	} else if e.Current > e.Target {
		gap := e.Current - e.Target
		if e.Target == 0 {
			if e.Current <= 1e-6 {
				e.Current = 0
			} else {
				e.Current -= gap * graphAxisFallAlpha
			}
		} else if gap <= e.Target*graphAxisSnapEps {
			e.Current = e.Target
		} else {
			e.Current -= gap * graphAxisFallAlpha
		}
	}
	return e.Current
}

// SmoothTraceValues applies a light peak-preserving centered smoothing pass to
// plotted column values. Local maxima and columns adjacent to NaN gaps are
// kept exact so spikes never shrink and gaps never smear.
func SmoothTraceValues(cols []float64) []float64 {
	n := len(cols)
	if n < 3 {
		return cols
	}
	out := make([]float64, n)
	copy(out, cols)
	for i := 1; i < n-1; i++ {
		a, b, c := cols[i-1], cols[i], cols[i+1]
		if math.IsNaN(a) || math.IsNaN(b) || math.IsNaN(c) {
			continue
		}
		// Keep local peaks intact so real spikes are never flattened.
		if b >= a && b >= c {
			continue
		}
		// Keep exact zeros so idle stretches stay on the zero line.
		if b == 0 {
			continue
		}
		out[i] = 0.15*a + 0.70*b + 0.15*c
	}
	return out
}
