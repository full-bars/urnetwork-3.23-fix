package tui

import "math"

// OverlayGraph plots two throughput series (Total and Billable) on one shared
// cube-root y-axis. Total is drawn dim as the background trace and Billable
// bright on top so the gap between the lines reads as unbilled traffic. When
// Mirrored is set and the buffer has at least 3 rows, Total is drawn in the
// upper half and Billable in the lower half on one shared scale.
type OverlayGraph struct {
	Total          []float64
	Billable       []float64
	Max            float64
	Binary         bool
	Format         func(float64) string
	PeakFormat     func(float64) string
	AxisStyle      Style
	TotalStyle     Style
	BillableStyle  Style
	TotalColors    GraphSeriesColors
	BillableColors GraphSeriesColors
	Anchor         int64
	Capacity       int
	TotalTail      float64
	BillableTail   float64
	HasTail        bool
	Symbols        GraphSymbols
	Mirrored       bool
}

// OverlayColumns returns the number of sample columns an OverlayGraph draws
// across width cells.
func (g OverlayGraph) OverlayColumns(width int, ascii bool) int {
	return Graph{Symbols: g.Symbols}.TraceColumns(width, ascii)
}

func sanitizeSamples(in []float64) ([]float64, float64) {
	out := make([]float64, len(in))
	peak := 0.0
	for i, v := range in {
		if math.IsNaN(v) {
			out[i] = v
			continue
		}
		if math.IsInf(v, 0) || v < 0 {
			v = 0
		}
		out[i] = v
		if v > peak {
			peak = v
		}
	}
	return out, peak
}

// DrawOverlayGraph draws g into b and returns the value at the top of the
// shared axis (zero when both series are empty or all zero and Max is unset).
func DrawOverlayGraph(b *Buffer, g OverlayGraph, ascii bool) float64 {
	w, h := b.Width(), b.Height()
	if w <= 0 || h <= 0 {
		return 0
	}
	format := g.Format
	if format == nil {
		format = func(v float64) string { return CompactRate(v, g.Binary) }
	}

	totalSamples, totalPeak := sanitizeSamples(g.Total)
	billSamples, billPeak := sanitizeSamples(g.Billable)
	peak := math.Max(totalPeak, billPeak)
	top := g.Max
	if top <= 0 {
		top = niceCeil(peak, g.Binary)
	}
	flat := top <= 0
	if flat {
		top = 1
	}
	shown := top
	if flat {
		shown = 0
	}

	baseGraph := Graph{
		Anchor:   g.Anchor,
		Capacity: g.Capacity,
		HasTail:  g.HasTail,
		Symbols:  g.Symbols,
	}
	gutter, horizontal, vertical := baseGraph.traceGeometry(w, ascii)
	plotW := w - gutter
	if plotW <= 0 {
		return shown
	}

	mirrored := g.Mirrored && h >= 3
	last := h*vertical - 1
	center := last / 2

	if gutter > 0 {
		labels := overlayAxisLabels(h, vertical, last, center, top, flat, mirrored, format)
		for y, label := range labels {
			labels[y] = Truncate(label, gutter-1, ascii)
		}
		drawGraphAxis(b, gutter-1, labels, g.AxisStyle, ascii || g.Symbols == GraphTTY)
	}

	totalGraph := baseGraph
	totalGraph.Tail = g.TotalTail
	totalCols := graphColumnsWithTail(totalGraph, totalSamples, plotW*horizontal, 1, top)

	billGraph := baseGraph
	billGraph.Tail = g.BillableTail
	billCols := graphColumnsWithTail(billGraph, billSamples, plotW*horizontal, 1, top)

	tailCol := -1
	if g.HasTail && len(totalCols) > 0 {
		tailCol = len(totalCols) - 1
	}

	totalDots := make([]int, len(totalCols))
	billDots := make([]int, len(billCols))
	for x, v := range totalCols {
		if math.IsNaN(v) {
			continue
		}
		f := math.Cbrt(min(v/top, 1))
		if mirrored {
			totalDots[x] = center - traceOffset(f, center)
		} else {
			totalDots[x] = last - traceOffset(f, last)
		}
	}
	for x, v := range billCols {
		if math.IsNaN(v) {
			continue
		}
		f := math.Cbrt(min(v/top, 1))
		if mirrored {
			billDots[x] = center + traceOffset(f, last-center)
		} else {
			billDots[x] = last - traceOffset(f, last)
		}
	}

	liveStart := len(totalCols) - max(horizontal, len(totalCols)/24)
	if tailCol >= 0 && tailCol < liveStart {
		liveStart = tailCol
	}

	// Draw Total first (dim background), then Billable on top (bright foreground).
	for x, v := range totalCols {
		if math.IsNaN(v) {
			continue
		}
		cellX := gutter + x/horizontal
		st := overlayTotalStyle(g, x, len(totalCols), liveStart, v)
		first, end := traceSpan(totalCols, totalDots, x, tailCol)
		for d := first; d <= end; d++ {
			drawOverlayDot(b, cellX, x%horizontal, d, vertical, v, st, false)
		}
	}
	for x, v := range billCols {
		if math.IsNaN(v) {
			continue
		}
		cellX := gutter + x/horizontal
		st := overlayBillableStyle(g, x, len(billCols), liveStart, v)
		first, end := traceSpan(billCols, billDots, x, tailCol)
		for d := first; d <= end; d++ {
			drawOverlayDot(b, cellX, x%horizontal, d, vertical, v, st, true)
		}
	}

	drawOverlayPeaksAndLive(b, g, totalCols, billCols, totalDots, billDots, gutter, horizontal, vertical, mirrored)
	return shown
}

func overlayAxisLabels(h, vertical, last, center int, top float64, flat, mirrored bool, format func(float64) string) map[int]string {
	if mirrored {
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
		return labels
	}
	labels := map[int]string{h - 1: format(0)}
	if !flat && h >= 2 {
		labels[0] = format(top)
		if h >= 5 && last > 0 {
			rows := []int{(h - 1) / 2}
			if h >= 9 {
				rows = []int{h / 4, (h - 1) / 2, (3 * h) / 4}
			}
			for _, y := range rows {
				if y <= 0 || y >= h-1 {
					continue
				}
				dot := y*vertical + (vertical-1)/2
				f := float64(last-dot) / float64(last)
				if f > 0 && f < 1 {
					labels[y] = format(top * f * f * f)
				}
			}
		}
	}
	return labels
}

func overlayTotalStyle(g OverlayGraph, x, total, liveStart int, value float64) Style {
	c := g.TotalColors
	if g.TotalStyle == (Style{}) && c == (GraphSeriesColors{}) {
		return Style{}
	}
	if value == 0 {
		if c.Zero != (Style{}) {
			return c.Zero.With(AttrDim)
		}
		return g.TotalStyle.With(AttrDim)
	}
	if x >= liveStart {
		if c.HistoryMid != (Style{}) {
			return c.HistoryMid.With(AttrDim)
		}
		if c.History != (Style{}) {
			return c.History.With(AttrDim)
		}
		return g.TotalStyle.With(AttrDim)
	}
	if c.HistoryDim != (Style{}) {
		return c.HistoryDim.With(AttrDim)
	}
	if c.HistoryMid != (Style{}) {
		return c.HistoryMid.With(AttrDim)
	}
	return g.TotalStyle.With(AttrDim)
}

func overlayBillableStyle(g OverlayGraph, x, total, liveStart int, value float64) Style {
	c := g.BillableColors
	if g.BillableStyle == (Style{}) && c == (GraphSeriesColors{}) {
		return Style{}
	}
	if value == 0 {
		if c.Zero != (Style{}) {
			return c.Zero
		}
		return g.BillableStyle
	}
	if x >= liveStart {
		if c.Live != (Style{}) {
			return c.Live.With(AttrBold)
		}
		return g.BillableStyle.With(AttrBold)
	}
	if total <= 1 {
		if c.History != (Style{}) {
			return c.History.With(AttrBold)
		}
		return g.BillableStyle.With(AttrBold)
	}
	frac := float64(x) / float64(total-1)
	switch {
	case frac >= 0.5 && c.Live != (Style{}):
		return c.Live
	case c.History != (Style{}):
		return c.History.With(AttrBold)
	case c.HistoryMid != (Style{}):
		return c.HistoryMid.With(AttrBold)
	default:
		return g.BillableStyle.With(AttrBold)
	}
}

func drawOverlayDot(b *Buffer, x, half, dot, vertical int, value float64, style Style, billable bool) {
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
			r = max(old, r)
		}
	default:
		if billable {
			r = '*'
			if value == 0 {
				r = '.'
			} else if old := b.Cell(x, y).Rune; old == '~' {
				r = '#'
			}
		} else {
			r = '~'
			if value == 0 {
				r = '.'
			}
		}
	}
	b.Set(x, y, Cell{Rune: r, Style: style})
}

func overlayPeakStyle(colors GraphSeriesColors, fallback Style, billable bool) Style {
	if fallback == (Style{}) && colors == (GraphSeriesColors{}) {
		return Style{}
	}
	if billable {
		if colors.Peak != (Style{}) {
			return colors.Peak
		}
		if colors.Live != (Style{}) {
			return colors.Live
		}
		return fallback.With(AttrBold)
	}
	if colors.History != (Style{}) {
		return colors.History
	}
	if colors.HistoryMid != (Style{}) {
		return colors.HistoryMid
	}
	return fallback
}

func overlayLiveLabelStyle(colors GraphSeriesColors, fallback Style, billable bool) Style {
	if fallback == (Style{}) && colors == (GraphSeriesColors{}) {
		return Style{}
	}
	if billable {
		if colors.Live != (Style{}) {
			return colors.Live
		}
		return fallback.With(AttrBold)
	}
	if colors.History != (Style{}) {
		return colors.History
	}
	return fallback
}

func drawOverlayPeaksAndLive(
	b *Buffer,
	g OverlayGraph,
	totalCols, billCols []float64,
	totalDots, billDots []int,
	gutter, horizontal, vertical int,
	mirrored bool,
) {
	w, h := b.Width(), b.Height()
	plotW := w - gutter
	if plotW <= 0 || h <= 0 {
		return
	}

	formatPeak := g.PeakFormat
	if formatPeak == nil {
		formatPeak = func(v float64) string { return CompactRate(v, g.Binary) }
	}
	totalPeakStyle := overlayPeakStyle(g.TotalColors, g.TotalStyle, false)
	billPeakStyle := overlayPeakStyle(g.BillableColors, g.BillableStyle, true)
	totalLiveStyle := overlayLiveLabelStyle(g.TotalColors, g.TotalStyle, false)
	billLiveStyle := overlayLiveLabelStyle(g.BillableColors, g.BillableStyle, true)

	totalMarker, billMarker := '◇', '◆'
	if vertical == 1 {
		totalMarker, billMarker = '^', '+'
		if mirrored {
			billMarker = 'v'
		}
	}

	maxPerSeries := 2
	if plotW < 28 {
		maxPerSeries = 1
	}
	totalPeaks := findTracePeaks(totalCols, horizontal, plotW)
	if len(totalPeaks) > maxPerSeries {
		totalPeaks = totalPeaks[:maxPerSeries]
	}
	billPeaks := findTracePeaks(billCols, horizontal, plotW)
	if len(billPeaks) > maxPerSeries {
		billPeaks = billPeaks[:maxPerSeries]
	}

	grid := newLabelGrid(gutter, w, h)

	// Place live-edge values first in the top-right header rows (row 0 for
	// Billable, row 1 for Total) so peak labels never share or sit under them.
	lastVal := func(cols []float64) (string, bool) {
		for i := len(cols) - 1; i >= 0; i-- {
			if !math.IsNaN(cols[i]) {
				return formatPeak(cols[i]), true
			}
		}
		return "", false
	}
	billLiveText, hasBillLive := lastVal(billCols)
	totalLiveText, hasTotalLive := lastVal(totalCols)
	liveStartX := w
	maxLiveRow := -1
	if plotW >= 18 {
		placeHeaderLive := func(row int, prefix, val string, st Style) {
			if row >= h {
				return
			}
			text := prefix + val
			lw := StringWidth(text)
			lx := w - lw
			if lx >= gutter && grid.place(b, lx, row, text, st) {
				if lx < liveStartX {
					liveStartX = lx
				}
				if row > maxLiveRow {
					maxLiveRow = row
				}
			}
		}
		if hasBillLive {
			placeHeaderLive(0, "B ", billLiveText, billLiveStyle)
		}
		if hasTotalLive {
			row := 1
			if !hasBillLive {
				row = 0
			}
			placeHeaderLive(row, "T ", totalLiveText, totalLiveStyle)
		}
	}

	type placedPeak struct {
		x, y     int
		val      float64
		prefix   string
		liveText string
		hasLive  bool
		style    Style
	}
	placeMarker := func(p tracePeak, dots []int, marker rune, prefix, liveText string, hasLive bool, st Style, below bool) (placedPeak, bool) {
		px := gutter + p.col/horizontal
		if px < gutter || px >= w {
			return placedPeak{}, false
		}
		py := dots[p.col] / vertical
		if below {
			if py < h-1 && b.Cell(px, py+1).Rune == ' ' {
				py++
			}
		} else {
			if py > 0 && b.Cell(px, py-1).Rune == ' ' {
				py--
			}
		}
		if py > maxLiveRow || px < liveStartX {
			b.Set(px, py, Cell{Rune: marker, Style: st})
			grid.mark(px, py, 1)
		}
		return placedPeak{x: px, y: py, val: p.val, prefix: prefix, liveText: liveText, hasLive: hasLive, style: st}, true
	}

	var placedTotal, placedBill []placedPeak
	for _, p := range totalPeaks {
		if pp, ok := placeMarker(p, totalDots, totalMarker, "T ", totalLiveText, hasTotalLive, totalPeakStyle, false); ok {
			placedTotal = append(placedTotal, pp)
		}
	}
	for _, p := range billPeaks {
		if pp, ok := placeMarker(p, billDots, billMarker, "B ", billLiveText, hasBillLive, billPeakStyle, mirrored); ok {
			placedBill = append(placedBill, pp)
		}
	}

	if plotW < 18 {
		return
	}

	// Reserve live header rows and the columns directly under them on the next
	// row so peak text never shares or sits under a live number.
	for r := 0; r <= maxLiveRow && r < h; r++ {
		grid.mark(gutter, r, w-gutter)
	}
	if maxLiveRow >= 0 && maxLiveRow+1 < h && liveStartX < w {
		grid.mark(liveStartX, maxLiveRow+1, w-liveStartX)
	}

	placePeakLabel := func(p placedPeak) {
		if p.x >= w-traceLiveEdgeMargin {
			return
		}
		valText := formatPeak(p.val)
		if p.hasLive && valText == p.liveText {
			return
		}
		text := "peak " + p.prefix + valText
		lw := StringWidth(text)
		labelY := p.y
		if labelY <= maxLiveRow && maxLiveRow+1 < h {
			labelY = maxLiveRow + 1
		}
		candidates := []struct{ x, y int }{
			{p.x + 2, labelY},
			{p.x - lw - 1, labelY},
			{p.x + 1, labelY},
			{p.x - lw, labelY},
		}
		if labelY > maxLiveRow+1 {
			candidates = append(candidates,
				struct{ x, y int }{p.x + 2, labelY - 1},
				struct{ x, y int }{p.x - lw - 1, labelY - 1},
			)
		}
		if labelY+1 < h {
			candidates = append(candidates,
				struct{ x, y int }{p.x + 2, labelY + 1},
				struct{ x, y int }{p.x - lw - 1, labelY + 1},
			)
		}
		for _, c := range candidates {
			if grid.place(b, c.x, c.y, text, p.style) {
				return
			}
		}
	}

	// Primary peak for each trace first, Billable ahead of Total so it stays readable.
	if len(placedBill) > 0 {
		placePeakLabel(placedBill[0])
	}
	if len(placedTotal) > 0 {
		placePeakLabel(placedTotal[0])
	}
	for i := 1; i < len(placedBill); i++ {
		placePeakLabel(placedBill[i])
	}
	for i := 1; i < len(placedTotal); i++ {
		placePeakLabel(placedTotal[i])
	}
}
