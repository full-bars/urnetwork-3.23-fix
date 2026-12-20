package urnettools

import (
	"math"
	"testing"
	"time"
)

func TestTopGraphSubCellScrollPositions(t *testing.T) {
	// 10s window across 100 braille dot columns => 100ms per braille dot column
	// (half a terminal cell). With 1s polls, advancing the render clock by
	// 100ms between polls must shift the plotted series by 1 dot column per
	// tick instead of staying frozen for 1s and jumping 10 columns at once.
	const (
		n      = 100
		window = 10 * time.Second
		colDur = int64(window) / int64(n) // 100ms
	)
	base := int64(time.Hour)
	var at []int64
	var spans []time.Duration
	var vals []float64
	for i := 0; i < 10; i++ {
		at = append(at, base+int64(i+1)*int64(time.Second))
		spans = append(spans, time.Second)
		v := 10.0
		if i == 5 {
			v = 90.0 // distinct spike to track its exact dot-column position
		}
		vals = append(vals, v)
	}
	newest := at[len(at)-1]
	scale := &topScale{top: 100}
	clock := &fakeClock{t: topBase}

	peakCol := func(cols []float64) int {
		best, bestIdx := -1.0, -1
		for i, v := range cols {
			if !math.IsNaN(v) && v > best {
				best, bestIdx = v, i
			}
		}
		return bestIdx
	}

	view0 := smoothViewEnd(scale, newest, clock.Now(), time.Second)
	cols0 := spreadSeriesAt(at, spans, vals, newest, view0, window, n)
	pos0 := peakCol(cols0)

	// Advance render clock by 100ms (one braille dot column = half a cell)
	// without adding a new reading.
	clock.Advance(time.Duration(colDur))
	view1 := smoothViewEnd(scale, newest, clock.Now(), time.Second)
	cols1 := spreadSeriesAt(at, spans, vals, newest, view1, window, n)
	pos1 := peakCol(cols1)
	if pos1 != pos0-1 {
		t.Fatalf("after 1 sub-cell tick: spike moved from col %d to %d, want %d", pos0, pos1, pos0-1)
	}

	// Advance another 100ms: moves by 1 more dot column (now 1 full cell).
	clock.Advance(time.Duration(colDur))
	view2 := smoothViewEnd(scale, newest, clock.Now(), time.Second)
	cols2 := spreadSeriesAt(at, spans, vals, newest, view2, window, n)
	pos2 := peakCol(cols2)
	if pos2 != pos0-2 {
		t.Fatalf("after 2 sub-cell ticks: spike moved from col %d to %d, want %d", pos0, pos2, pos0-2)
	}

	// Lead is capped at maxLead so a paused feed does not scroll off screen.
	clock.Advance(10 * time.Second)
	viewCapped := smoothViewEnd(scale, newest, clock.Now(), time.Second)
	if viewCapped != newest+int64(time.Second) {
		t.Fatalf("capped viewEnd = %d, want %d", viewCapped, newest+int64(time.Second))
	}
}

func TestTopGraphColumnStabilityAcrossSlidingWindow(t *testing.T) {
	// Once a reading's column is complete on the absolute grid, its value must
	// never change as new readings arrive and the window slides left.
	for _, tc := range []struct {
		name   string
		window time.Duration
		cols   int
	}{
		{"1m_140cols", time.Minute, 140},
		{"15m_150cols", 15 * time.Minute, 150},
	} {
		t.Run(tc.name, func(t *testing.T) {
			colDur := int64(tc.window) / int64(tc.cols)
			base := int64(time.Hour)
			var at []int64
			var spans []time.Duration
			var vals []float64
			seen := map[int64]float64{}
			changes := 0

			for i := 0; i < 240; i++ {
				ts := base + int64(i+1)*int64(time.Second)
				at = append(at, ts)
				spans = append(spans, time.Second)
				vals = append(vals, burst(int64(i+100)))

				got := spreadSeries(at, spans, vals, ts, tc.window, tc.cols)
				endCol := floorDiv(ts-1, colDur)
				startCol := endCol - int64(tc.cols) + 1
				// Check every completed column (strictly before endCol so the
				// currently filling column is excluded).
				for c := 0; c < tc.cols-1; c++ {
					v := got[c]
					if math.IsNaN(v) {
						continue
					}
					absCol := startCol + int64(c)
					// Skip the oldest partial column if readings haven't fully
					// covered its left edge yet.
					if absCol*colDur < at[0]-int64(spans[0]) {
						continue
					}
					if prev, ok := seen[absCol]; ok && math.Abs(prev-v) > 1e-6 {
						changes++
						if changes <= 5 {
							t.Logf("step %d: absolute column %d changed %.1f -> %.1f", i, absCol, prev, v)
						}
					}
					seen[absCol] = v
				}
			}
			if len(seen) < 20 {
				t.Fatalf("only tracked %d completed columns", len(seen))
			}
			if changes > 0 {
				t.Fatalf("%d completed columns changed value as the window slid", changes)
			}
		})
	}
}
