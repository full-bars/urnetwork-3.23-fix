package tui

import (
	"fmt"
	"math"
)

// Braille dot bits for one cell, listed bottom row first so a column of n dots
// fills upward. A braille cell is 2 columns by 4 rows of dots, which gives the
// graph twice the horizontal and four times the vertical resolution of one
// glyph per cell.
var (
	brailleLeft  = [4]rune{0x40, 0x04, 0x02, 0x01}
	brailleRight = [4]rune{0x80, 0x20, 0x10, 0x08}
)

// niceSteps are the mantissas an axis top may take. Ceiling to one of these
// keeps the scale from jumping to an unreadable value like 41.3.
var niceSteps = []float64{1, 1.2, 1.5, 2, 2.5, 3, 4, 5, 6, 8, 10}

func niceCeilDecimal(v float64) float64 {
	exp := math.Floor(math.Log10(v))
	scale := math.Pow(10, exp)
	f := v / scale
	for _, n := range niceSteps {
		// The tolerance absorbs Log10 landing a hair under an exact power.
		if n >= f*(1-1e-9) {
			return n * scale
		}
	}
	return 10 * scale
}

// niceCeil rounds v up to a round axis value. With binary set the rounding
// happens within the current power-of-1024 unit, so a byte axis tops out at
// 512 KiB or 2 MiB rather than 488.3 KiB.
func niceCeil(v float64, binary bool) float64 {
	if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	if !binary {
		return niceCeilDecimal(v)
	}
	unit := 1.0
	for v/unit >= 1024 {
		unit *= 1024
	}
	// The decimal steps run up to 10 * 10^k, which can overshoot the unit
	// boundary (1200 KiB rather than 1 MiB); stop at the boundary.
	return math.Min(niceCeilDecimal(v/unit), 1024) * unit
}

// NiceCeil is niceCeil for callers that hold an axis steady across frames and so
// need to pick the top themselves (see Graph.Max).
func NiceCeil(v float64, binary bool) float64 { return niceCeil(v, binary) }

// GraphSymbols picks the glyphs a graph is drawn with, like btop's graph
// styles. The zero value is braille.
type GraphSymbols uint8

const (
	// GraphBraille packs 2 samples by 4 levels into each cell: the most
	// resolution, the finest look, and it needs a font with braille glyphs.
	GraphBraille GraphSymbols = iota
	// GraphBlock uses one sample per cell and eight levels (the lower-block
	// glyphs), which stays sharp on fonts whose braille is thin or misaligned.
	GraphBlock
	// GraphTTY is plain ASCII, for terminals that cannot draw either.
	GraphTTY
)

// GraphSymbolNames are the names the settings and the menu use, in cycle order.
var GraphSymbolNames = []string{"braille", "block", "tty"}

func (s GraphSymbols) String() string {
	if int(s) < len(GraphSymbolNames) {
		return GraphSymbolNames[s]
	}
	return GraphSymbolNames[0]
}

// GraphSymbolsByName is the inverse of String; ok is false for an unknown name.
func GraphSymbolsByName(name string) (GraphSymbols, bool) {
	for i, n := range GraphSymbolNames {
		if n == name {
			return GraphSymbols(i), true
		}
	}
	return GraphBraille, false
}

// Graph is a time series drawn as a filled braille area chart with a value
// axis down the left edge.
type Graph struct {
	// Samples are oldest first; the last is the newest and is drawn at the
	// right edge.
	Samples []float64
	// Max fixes the axis top. Zero scales to the largest sample, rounded up to
	// a round value.
	Max float64
	// Binary rounds an automatic axis top to powers of 1024 instead of 10, for
	// byte quantities.
	Binary bool
	// Format renders the axis labels. Nil uses %g.
	Format    func(float64) string
	Style     Style
	AxisStyle Style
	// Anchor is the absolute time index (for example unix seconds) of the
	// newest sample. With it, a series longer than the plot is averaged into
	// buckets aligned to absolute time, so a completed column never changes and
	// the graph scrolls one column at a time. Zero (no time base) buckets from
	// the oldest sample instead, which re-averages every column whenever the
	// series shifts.
	Anchor int64
	// Capacity is how many samples a full series holds (the provider's ring).
	// With an Anchor it fixes the bucket width at Capacity/columns, so the
	// width does not change while a young series is still filling: it grows in
	// from the right instead of re-bucketing every few seconds. Zero uses the
	// length of the series.
	Capacity int
	// Tail, when HasTail is set, is drawn as its own newest column: the live
	// value, updated far faster than the series. It is not part of the
	// bucketed series, so it cannot change any column before it, and it does not
	// set the scale: a burst in the tail must not rescale the whole chart, so it
	// is clamped to the plot instead.
	Tail    float64
	HasTail bool
	// Symbols is the glyph style. A DrawGraph call with ascii set draws GraphTTY
	// whatever this says: the terminal cannot show anything else.
	Symbols GraphSymbols
	// Mirror draws the graph like btop's mirrored graphs: a thin line along the
	// middle row when idle, growing up and down from it as the value rises. The
	// axis shows the top value on both the first and the last row and zero on
	// the middle row. It needs the braille style and at least three rows,
	// otherwise the graph is drawn the usual way.
	Mirror bool
	// MirroredTrace draws the two edges of the series on a cube-root axis,
	// with peak markers and inline peak and live-edge labels. It supports all
	// symbol sets.
	MirroredTrace bool
	// PeakFormat formats inline peak and live-edge labels on a MirroredTrace.
	// Nil uses CompactRate.
	PeakFormat func(float64) string
	// PeakStyle styles the peak markers and their inline value labels. Zero
	// falls back to TraceColors.Peak, then Style.
	PeakStyle Style
	// LiveStyle styles the live tail and live-edge current value label. Zero
	// falls back to TraceColors.Live, then Style.
	LiveStyle Style
	// TraceColors optionally supplies the history-to-live gradient, peak accent
	// and quiet zero line for a MirroredTrace. Zero fields fall back to Style.
	TraceColors GraphSeriesColors
}

// DrawGraph draws g into b and returns the value at the top of the axis (zero
// when the series is empty or all zero and there is no scale). Each
// cell holds two samples, so the newest 2*width samples fit; a longer series is
// averaged down into that many columns so the whole window stays visible, and a
// shorter one is right-aligned with the newest sample at the right edge. A
// sample of zero still draws a one-dot baseline, which is what tells "measured
// zero" from "no sample yet". An empty or all-zero series draws the baseline
// with only a zero label on the axis, since there is no scale to speak of.
func DrawGraph(b *Buffer, g Graph, ascii bool) float64 {
	w, h := b.Width(), b.Height()
	if w <= 0 || h <= 0 {
		return 0
	}
	format := g.Format
	if format == nil {
		format = func(v float64) string { return fmt.Sprintf("%g", v) }
	}

	samples := make([]float64, len(g.Samples))
	peak := 0.0
	for i, v := range g.Samples {
		if math.IsNaN(v) {
			samples[i] = v
			continue
		}
		if math.IsInf(v, 0) || v < 0 {
			v = 0
		}
		samples[i] = v
		peak = math.Max(peak, v)
	}
	top := g.Max
	if top <= 0 {
		top = niceCeil(peak, g.Binary)
	}
	flat := top <= 0
	if flat {
		top = 1 // any scale will do for a baseline
	}
	shown := top
	if flat {
		shown = 0
	}
	if g.MirroredTrace {
		drawGraphTrace(b, g, samples, top, flat, format, ascii)
		return shown
	}

	mirror := g.Mirror && !ascii && g.Symbols == GraphBraille && h >= 3

	// Axis labels on the top and bottom rows, and the middle when tall enough.
	labels := map[int]string{h - 1: format(0)}
	if !flat {
		labels[0] = format(top)
		if h >= 5 {
			labels[(h-1)/2] = format(top / 2)
		}
	}
	if mirror {
		labels = map[int]string{(h - 1) / 2: format(0)}
		if !flat {
			labels[0] = format(top)
			labels[h-1] = format(top)
		}
	}
	axis := 0
	for _, l := range labels {
		axis = max(axis, StringWidth(l))
	}
	x0 := axis + 1
	if w-x0 < 1 {
		// No room for a plot beside the axis: drop the axis.
		axis, x0, labels = 0, 0, nil
	}
	if x0 != 0 {
		drawGraphAxis(b, axis, labels, g.AxisStyle, ascii)
	}

	plotW := w - x0
	// Braille and TTY hold two samples per cell, block holds one.
	perCell := 2
	if g.Symbols == GraphBlock && !ascii {
		perCell = 1
	}
	tailCols := 1
	if ascii || g.Symbols == GraphTTY {
		// TTY averages the two halves of a cell, so both belong to the tail.
		tailCols = 2
	}
	cols := graphColumnsWithTail(g, samples, perCell*plotW, tailCols, top)
	if ascii || g.Symbols == GraphTTY {
		drawGraphCells(b.Sub(Rect{X: x0, Y: 0, W: plotW, H: h}), cols, 2, top, g.Style, sparkASCII)
		return shown
	}
	if g.Symbols == GraphBlock {
		drawGraphCells(b.Sub(Rect{X: x0, Y: 0, W: plotW, H: h}), cols, 1, top, g.Style, sparkBlocks)
		return shown
	}
	if mirror {
		drawGraphMirrored(b.Sub(Rect{X: x0, Y: 0, W: plotW, H: h}), cols, top, g.Style)
		return shown
	}
	dots := 4 * h
	heights := make([]int, len(cols)) // dots per column, -1 for no sample
	for i, v := range cols {
		heights[i] = -1
		if !math.IsNaN(v) {
			heights[i] = min(max(int(math.Round(v/top*float64(dots))), 1), dots)
		}
	}
	for cx := 0; cx < plotW; cx++ {
		for row := 0; row < h; row++ {
			var mask rune
			base := (h - 1 - row) * 4 // dots below this cell row
			for k := 0; k < 4; k++ {
				if heights[2*cx] > base+k {
					mask |= brailleLeft[k]
				}
				if heights[2*cx+1] > base+k {
					mask |= brailleRight[k]
				}
			}
			if mask != 0 {
				b.Set(x0+cx, row, Cell{Rune: 0x2800 + mask, Style: g.Style})
			}
		}
	}
	return shown
}

func drawGraphAxis(b *Buffer, x int, labels map[int]string, style Style, ascii bool) {
	for y := 0; y < b.Height(); y++ {
		tick := '│'
		if ascii {
			tick = '|'
		}
		if label, ok := labels[y]; ok {
			tick = '┤'
			if ascii {
				tick = '+'
			}
			b.Put(label, x-StringWidth(label), y, style)
		}
		b.Set(x, y, Cell{Rune: tick, Style: style})
	}
}

func graphColumnsWithTail(g Graph, samples []float64, n, tailCols int, top float64) []float64 {
	if !g.HasTail {
		return plotColumnsAnchored(samples, n, g.Anchor, g.Capacity)
	}
	var cols []float64
	if n > tailCols {
		cols = plotColumnsAnchored(samples, n-tailCols, g.Anchor, g.Capacity)
	}
	tail := g.Tail
	if math.IsNaN(tail) || math.IsInf(tail, 0) || tail < 0 {
		tail = 0
	}
	for i := 0; i < tailCols; i++ {
		cols = append(cols, math.Min(tail, top))
	}
	return cols
}

// drawGraphMirrored draws braille columns that grow from the middle of the plot
// both up and down. A column of value v fills v/top of the room on each side of
// the middle row. A zero still draws the baseline (two dots in the middle row),
// so an idle graph reads as a line and "no sample yet" stays blank.
func drawGraphMirrored(b *Buffer, cols []float64, top float64, st Style) {
	w, h := b.Width(), b.Height()
	dots := 4 * h
	// The baseline is the two middle dot rows of the labelled middle cell row,
	// which is row (h-1)/2. At an odd height that is the exact centre. At an
	// even height the centre falls between two cell rows, so the baseline sits
	// in the upper one and the lower side has one cell row more room.
	mid := (h - 1) / 2
	baseTop, baseBot := 4*mid+1, 4*mid+3
	up, down := baseTop, dots-baseBot
	lo := make([]int, len(cols)) // first filled dot row from the top, -1 for no sample
	hi := make([]int, len(cols)) // one past the last filled dot row
	for i, v := range cols {
		lo[i], hi[i] = -1, -1
		if math.IsNaN(v) {
			continue
		}
		f := min(max(v/top, 0), 1)
		lo[i] = baseTop - int(math.Round(f*float64(up)))
		hi[i] = baseBot + int(math.Round(f*float64(down)))
	}
	for cx := 0; cx < w && 2*cx+1 < len(cols); cx++ {
		for row := 0; row < h; row++ {
			var mask rune
			for k := 0; k < 4; k++ {
				d := row*4 + k // dot row from the top
				bit := 3 - k   // brailleLeft is listed bottom row first
				if d >= lo[2*cx] && d < hi[2*cx] {
					mask |= brailleLeft[bit]
				}
				if d >= lo[2*cx+1] && d < hi[2*cx+1] {
					mask |= brailleRight[bit]
				}
			}
			if mask != 0 {
				b.Set(cx, row, Cell{Rune: 0x2800 + mask, Style: st})
			}
		}
	}
}

// plotColumns lays samples onto exactly n columns: averaged into buckets when
// there are more samples than columns, right-aligned when fewer. Columns with
// no sample are NaN.
func plotColumns(samples []float64, n int) []float64 {
	cols := make([]float64, n)
	for i := range cols {
		cols[i] = math.NaN()
	}
	if len(samples) <= n {
		copy(cols[n-len(samples):], samples)
		return cols
	}
	for i := 0; i < n; i++ {
		lo := i * len(samples) / n
		hi := max((i+1)*len(samples)/n, lo+1)
		sum, count := 0.0, 0
		for _, v := range samples[lo:hi] {
			if !math.IsNaN(v) {
				sum += v
				count++
			}
		}
		if count > 0 {
			cols[i] = sum / float64(count)
		}
	}
	return cols
}

// plotColumnsAnchored is plotColumns with buckets aligned to absolute time when
// there is a time base (anchor is the absolute index of the newest sample) and
// the samples are wider than a column. Otherwise it is plotColumns.
func plotColumnsAnchored(samples []float64, n int, anchor int64, capacity int) []float64 {
	if anchor == 0 || n < 2 || bucketWidth(len(samples), n, capacity) <= 1 {
		return plotColumns(samples, n)
	}
	_, vals := bucketColumns(samples, n, anchor, capacity)
	cols := make([]float64, n)
	for i := range cols {
		cols[i] = math.NaN()
	}
	copy(cols[n-len(vals):], vals)
	return cols
}

// bucketWidth is how many samples one column covers: capacity (or the series
// length when that is larger or unknown) over the columns.
func bucketWidth(length, n, capacity int) float64 {
	return float64(max(capacity, length)) / float64(n)
}

// bucketColumns averages samples into buckets aligned to absolute time: sample
// i sits at time anchor-(len-1-i) and belongs to bucket floor(time/width), where
// width is a constant number of samples per column. A sample's bucket depends
// only on its own time and the width, so a bucket the newest sample has passed
// never changes: as the series slides only the newest, still-filling bucket
// moves and the rest scroll left a column at a time. The width is
// capacity/columns, so it stays put while the series fills, and the buckets
// fill the plot to within a column (they are a little uneven: 4 and 5 samples
// for a width of 4.85). The oldest bucket is dropped when partial, since it
// would otherwise shimmer as samples fall off the left edge. ids are bucket
// numbers, oldest first; vals are the averages. At most n buckets are returned.
func bucketColumns(samples []float64, n int, anchor int64, capacity int) (ids []int64, vals []float64) {
	width := bucketWidth(len(samples), n, capacity)
	if width < 1 {
		width = 1
	}
	bucketOf := func(a int64) int64 { return int64(math.Floor(float64(a) / width)) }
	first := anchor - int64(len(samples)-1)
	for i := 0; i < len(samples); {
		id := bucketOf(first + int64(i))
		j, sum, count := i, 0.0, 0
		for j < len(samples) && bucketOf(first+int64(j)) == id {
			if !math.IsNaN(samples[j]) {
				sum += samples[j]
				count++
			}
			j++
		}
		partialOldest := i == 0 && bucketOf(first-1) == id
		if !partialOldest {
			ids = append(ids, id)
			value := math.NaN()
			if count > 0 {
				value = sum / float64(count)
			}
			vals = append(vals, value)
		}
		i = j
	}
	if len(ids) > n {
		ids, vals = ids[len(ids)-n:], vals[len(vals)-n:]
	}
	return ids, vals
}

// drawGraphCells draws a graph one cell wide per perCell samples, eight levels
// a cell: full cells stacked from the baseline and the top one graded by the
// glyph ramp. A cell holding several samples shows their average. A sample of
// zero still draws the ramp's lowest glyph so "measured zero" reads apart from
// "no sample yet". Used for both the block style and the ASCII fallback.
func drawGraphCells(b *Buffer, cols []float64, perCell int, top float64, st Style, ramp []rune) {
	h := b.Height()
	for cx := 0; cx < b.Width(); cx++ {
		sum, n := 0.0, 0
		for _, v := range cols[perCell*cx : perCell*cx+perCell] {
			if !math.IsNaN(v) {
				sum += v
				n++
			}
		}
		if n == 0 {
			continue
		}
		rem := min(max(int(math.Round(sum/float64(n)/top*float64(h*8))), 1), h*8)
		for row := h - 1; row >= 0 && rem > 0; row-- {
			take := min(rem, 8)
			b.Set(cx, row, Cell{Rune: ramp[take-1], Style: st})
			rem -= take
		}
	}
}

// GraphBuckets exposes the bucketing DrawGraph uses, so a caller can check the
// stability of what it feeds the graph without rendering it. See bucketColumns.
func GraphBuckets(samples []float64, n int, anchor int64, capacity int) (ids []int64, vals []float64) {
	return bucketColumns(samples, n, anchor, capacity)
}
