package tui

import "math"

// traceGeometry keeps the time grid the same width when the rate labels change
// units. The gutter fits labels up to "1023.9 MiB/s" and leaves room to plot
// on narrow panels.
func (g Graph) traceGeometry(width int, ascii bool) (gutter, horizontal, vertical int) {
	if width >= 24 {
		gutter = 13
	}
	switch {
	case ascii || g.Symbols == GraphTTY:
		return gutter, 1, 1
	case g.Symbols == GraphBlock:
		return gutter, 1, 8
	default:
		return gutter, 2, 4
	}
}

// TraceColumns returns the number of sample columns in a mirrored trace.
func (g Graph) TraceColumns(width int, ascii bool) int {
	gutter, horizontal, _ := g.traceGeometry(width, ascii)
	return max(0, width-gutter) * horizontal
}

func drawGraphTrace(b *Buffer, g Graph, samples []float64, top float64, flat bool, format func(float64) string, ascii bool) {
	w, h := b.Width(), b.Height()
	gutter, horizontal, vertical := g.traceGeometry(w, ascii)
	last := h*vertical - 1
	center := last / 2
	if gutter > 0 {
		middle := center / vertical
		labels := map[int]string{middle: format(0)}
		if !flat && h >= 3 {
			labels[0], labels[h-1] = format(top), format(top)
			if h >= 9 {
				for _, y := range []int{middle / 2, (middle + h) / 2} {
					dot := y*vertical + (vertical-1)/2
					side := center
					if dot > center {
						side = last - center
					}
					f := math.Abs(float64(dot-center)) / float64(side)
					labels[y] = format(top * f * f * f)
				}
			}
		}
		for y, label := range labels {
			labels[y] = Truncate(label, gutter-1, ascii)
		}
		drawGraphAxis(b, gutter-1, labels, g.AxisStyle, ascii || g.Symbols == GraphTTY)
	}

	cols := graphColumnsWithTail(g, samples, (w-gutter)*horizontal, 1, top)
	// The live tail is the last column. It joins to the history before it,
	// but the history never reaches toward it, so a changing tail cannot
	// redraw a column that is already complete.
	tailCol := -1
	if g.HasTail && len(cols) > 0 {
		tailCol = len(cols) - 1
	}
	upper, lower := make([]int, len(cols)), make([]int, len(cols))
	for x, v := range cols {
		if math.IsNaN(v) {
			continue
		}
		f := math.Cbrt(min(v/top, 1))
		upper[x] = center - traceOffset(f, center)
		lower[x] = center + traceOffset(f, last-center)
	}

	liveStart := len(cols) - max(horizontal, len(cols)/24)
	if tailCol >= 0 && tailCol < liveStart {
		liveStart = tailCol
	}
	for x, v := range cols {
		if math.IsNaN(v) {
			continue
		}
		cellX := gutter + x/horizontal
		colStyle := traceColumnStyle(g, x, len(cols), liveStart, v)
		// Join the ends halfway between readings. This keeps the trace
		// continuous at steps without smoothing the rates or bridging gaps.
		upperFirst, upperLast := traceSpan(cols, upper, x, tailCol)
		lowerFirst, lowerLast := traceSpan(cols, lower, x, tailCol)
		for d := upperFirst; d <= upperLast; d++ {
			drawTraceDot(b, cellX, x%horizontal, d, vertical, v, colStyle)
		}
		for d := max(lowerFirst, upperLast+1); d <= lowerLast; d++ {
			drawTraceDot(b, cellX, x%horizontal, d, vertical, v, colStyle)
		}
	}

	drawTracePeaksAndLive(b, g, cols, upper, lower, gutter, horizontal, vertical)
}

func traceColumnStyle(g Graph, x, total, liveStart int, value float64) Style {
	c := g.TraceColors
	if value == 0 {
		if c.Zero != (Style{}) {
			return c.Zero
		}
		return g.Style
	}
	if x >= liveStart {
		if c.Live != (Style{}) {
			return c.Live
		}
		if g.LiveStyle != (Style{}) {
			return g.LiveStyle
		}
		return g.Style
	}
	if total <= 1 {
		if c.History != (Style{}) {
			return c.History
		}
		return g.Style
	}
	frac := float64(x) / float64(total-1)
	switch {
	case frac < 0.33 && c.HistoryDim != (Style{}):
		return c.HistoryDim
	case frac < 0.67 && c.HistoryMid != (Style{}):
		return c.HistoryMid
	case c.History != (Style{}):
		return c.History
	default:
		return g.Style
	}
}

func traceOffset(f float64, available int) int {
	if f == 0 || available == 0 {
		return 0
	}
	return max(1, int(math.Round(f*float64(available))))
}

func traceSpan(cols []float64, dots []int, x, tail int) (first, last int) {
	first, last = dots[x], dots[x]
	if x > 0 && !math.IsNaN(cols[x-1]) {
		mid := (dots[x-1] + dots[x]) / 2
		first, last = min(first, mid), max(last, mid)
	}
	if x+1 < len(cols) && x+1 != tail && !math.IsNaN(cols[x+1]) {
		mid := (dots[x] + dots[x+1]) / 2
		first, last = min(first, mid), max(last, mid)
	}
	return first, last
}

func drawTraceDot(b *Buffer, x, half, dot, vertical int, value float64, style Style) {
	y := dot / vertical
	bit := vertical - 1 - dot%vertical
	var r rune
	switch vertical {
	case 4:
		mask := brailleLeft[bit]
		if half == 1 {
			mask = brailleRight[bit]
		}
		if old := b.Cell(x, y).Rune; old >= 0x2800 && old <= 0x28ff {
			mask |= old - 0x2800
		}
		r = 0x2800 + mask
	case 8:
		r = sparkBlocks[bit]
		if old := b.Cell(x, y).Rune; old >= '▁' && old <= '█' {
			// Keep the highest dot reached in this block cell.
			r = max(old, r)
		}
	default:
		r = '*'
		if value == 0 {
			r = '.'
		}
	}
	b.Set(x, y, Cell{Rune: r, Style: style})
}
