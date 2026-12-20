package urnettools

import (
	"math"
	"time"
)

// The throughput graphs show one fixed, round time span at a time. `w` steps to
// the next span and `W` to the previous one, and every span fills the plot from
// edge to edge whatever the terminal width and the refresh speed. The list is
// one table so adding or retuning a span is a one line change.
var topGraphWindows = [4]time.Duration{
	10 * time.Second,
	time.Minute,
	5 * time.Minute,
	15 * time.Minute,
}

// topGraphWindowNames are the labels the titles and the footer show. They are
// pinned rather than formatted so a one minute window reads "1m", never "60s".
var topGraphWindowNames = [4]string{"10s", "1m", "5m", "15m"}

// topGraphWindowDefault is the level top starts on: one minute.
const topGraphWindowDefault = 1

// topGraphWindowIndex maps a saved name to its level. An unknown name is not a
// level, so a hand-edited or older settings file falls back to the default.
func topGraphWindowIndex(name string) (int, bool) {
	for i, n := range topGraphWindowNames {
		if n == name {
			return i, true
		}
	}
	return 0, false
}

// graphWindow is the span the selected level draws.
func (m *topModel) graphWindow() time.Duration {
	if m.winLevel < 0 || m.winLevel >= len(topGraphWindows) {
		return topGraphWindows[topGraphWindowDefault]
	}
	return topGraphWindows[m.winLevel]
}

// stepGraphWindow moves the level by d, wrapping around the table.
func (m *topModel) stepGraphWindow(d int) {
	n := len(topGraphWindows)
	m.winLevel = ((m.winLevel+d)%n + n) % n
}

// remoteWindow is the span the Remote chart and the direction pages draw. They
// read the second by second ring, which holds topGraphCapacity seconds, so the
// longest level is capped there instead of drawing a window the data cannot
// fill.
func (m *topModel) remoteWindow() time.Duration {
	w := m.graphWindow()
	if c := time.Duration(topGraphCapacity) * time.Second; w > c {
		return c
	}
	return w
}

// topGraphRing keeps one reading per accepted traffic poll, with the time span
// the reading covers, so the graph can place readings on a time axis instead of
// counting columns. It is trimmed to the longest level, which bounds it at
// 15 minutes of readings whatever the refresh speed.
type topGraphRing struct {
	at              []int64
	spans           []time.Duration
	billable, total []float64
}

func (r *topGraphRing) reset() { *r = topGraphRing{} }

// push adds the reading that ended at at and covered span. A reading older than
// the newest one is ignored, which keeps the ring ordered when the provider
// clock steps back.
func (r *topGraphRing) push(at int64, span time.Duration, b, t float64) {
	if n := len(r.at); n > 0 && at <= r.at[n-1] {
		return
	}
	r.at = append(r.at, at)
	r.spans = append(r.spans, span)
	r.billable = append(r.billable, b)
	r.total = append(r.total, t)
	// Trim to the longest level, measured from the newest reading. One reading
	// is kept beside it so the covered span stays exact after trimming.
	if longest := topGraphWindows[len(topGraphWindows)-1]; longest > 0 {
		cut := at - int64(longest)
		n := 0
		for n < len(r.at)-1 && r.at[n] <= cut {
			n++
		}
		r.at, r.spans, r.billable, r.total = r.at[n:], r.spans[n:], r.billable[n:], r.total[n:]
	}
}

// cover is how much time the ring holds, and whether that reaches a full
// window. The oldest reading's own span counts, so a window is full as soon as
// the data reaches its left edge.
func (r *topGraphRing) cover(window time.Duration) (covered time.Duration, full bool) {
	if len(r.at) == 0 {
		return 0, false
	}
	start := r.at[0] - int64(r.spans[0])
	covered = time.Duration(r.at[len(r.at)-1] - start)
	return covered, covered >= window
}

// floorDiv returns floor(a / b) for positive b, so negative timestamps still
// align cleanly to the absolute column grid.
func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b < 0 {
		q--
	}
	return q
}

// spreadSeries places readings on an absolute time grid of n columns covering
// window, ending at newest. Columns are anchored to integer multiples of
// colDur = window / n so a completed column keeps the exact same value as the
// window slides instead of re-bucketing on every poll. When readings are wider
// than a column, monotone cubic interpolation connects adjacent readings
// smoothly without overshooting or bridging missing gaps. When multiple
// readings fall into one column, the highest reading wins so spikes stay intact.
func spreadSeries(at []int64, spans []time.Duration, values []float64, newest int64, window time.Duration, n int) []float64 {
	return spreadSeriesAt(at, spans, values, newest, newest, window, n)
}

// spreadSeriesAt is spreadSeries with an explicit viewEnd timestamp that may
// lead newest by up to one poll interval for smooth sub-cell scrolling between
// readings.
func spreadSeriesAt(at []int64, spans []time.Duration, values []float64, newest, viewEnd int64, window time.Duration, n int) []float64 {
	if n <= 0 || len(at) == 0 || window <= 0 {
		return nil
	}
	n = min(n, 1<<20)
	readings := min(len(at), min(len(spans), len(values)))
	if readings == 0 {
		return nil
	}
	if viewEnd < newest {
		viewEnd = newest
	}

	colDur := int64(window) / int64(n)
	if colDur < 1 {
		colDur = 1
	}
	// Align the rightmost column to the absolute grid containing viewEnd.
	endCol := floorDiv(viewEnd-1, colDur)
	startCol := endCol - int64(n) + 1
	winStart := startCol * colDur
	winEnd := (endCol + 1) * colDur

	out := make([]float64, n)
	for i := range out {
		out[i] = math.NaN()
	}

	// Collect visible readings in chronological order for optional monotone
	// interpolation when readings are wider than a column.
	type point struct {
		a, b int64
		mid  float64
		val  float64
	}
	// Find the first reading that can affect [winStart, winEnd] (plus one
	// neighbor on the left for smooth interpolation at the left edge).
	firstIdx := readings
	for i := readings - 1; i >= 0; i-- {
		if at[i] < winStart {
			if i >= 0 {
				firstIdx = i
			}
			break
		}
		firstIdx = i
	}
	if firstIdx >= readings {
		return out
	}

	var pts []point
	for i := firstIdx; i < readings; i++ {
		v := values[i]
		if math.IsNaN(v) {
			continue
		}
		span := int64(spans[i])
		if span <= 0 {
			span = colDur
		}
		a := at[i] - span
		b := at[i]
		if b < winStart || a > winEnd {
			continue
		}
		pts = append(pts, point{a: a, b: b, mid: float64(a+b) * 0.5, val: v})
	}
	if len(pts) == 0 {
		return out
	}

	// First pass: place every reading onto the absolute grid, keeping the peak
	// reading in each column so spikes are never lost when downsampling.
	for _, p := range pts {
		c0 := floorDiv(p.a, colDur) - startCol
		c1 := floorDiv(p.b-1, colDur) - startCol
		if c1 < c0 {
			c1 = c0
		}
		c0 = max(c0, 0)
		c1 = min(c1, int64(n-1))
		for c := c0; c <= c1; c++ {
			if math.IsNaN(out[c]) || p.val > out[c] {
				out[c] = p.val
			}
		}
	}

	// When viewEnd leads newest (sub-cell scroll between polls), carry the
	// newest reading's value into the newly uncovered right-edge columns so the
	// live edge glides smoothly without flashing blank.
	if viewEnd > newest {
		last := pts[len(pts)-1]
		c0 := max(floorDiv(last.b, colDur)-startCol, 0)
		c1 := min(int64(n-1), floorDiv(viewEnd-1, colDur)-startCol)
		for c := c0; c <= c1; c++ {
			if math.IsNaN(out[c]) {
				out[c] = last.val
			}
		}
	}

	return out
}

// spreadSeriesSmooth places readings on the absolute grid like spreadSeriesAt
// and applies light peak-preserving smoothing so multi-column steps read as a
// fluid curve without lowering real spikes or bridging missing gaps.
func spreadSeriesSmooth(at []int64, spans []time.Duration, values []float64, newest, viewEnd int64, window time.Duration, n int) []float64 {
	cols := spreadSeriesAt(at, spans, values, newest, viewEnd, window, n)
	if len(cols) < 3 {
		return cols
	}
	return smoothColumns(cols)
}

func smoothColumns(cols []float64) []float64 {
	out := make([]float64, len(cols))
	copy(out, cols)
	for i := 1; i < len(cols)-1; i++ {
		a, b, c := cols[i-1], cols[i], cols[i+1]
		if math.IsNaN(a) || math.IsNaN(b) || math.IsNaN(c) {
			continue
		}
		if b >= a && b >= c {
			continue
		}
		if b == 0 {
			continue
		}
		out[i] = 0.15*a + 0.70*b + 0.15*c
	}
	return out
}
