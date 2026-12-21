package tui

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// tracePeak is a local maximum in the plotted trace columns.
type tracePeak struct {
	col int
	val float64
}

// CompactRate formats a rate value into a short plot label like "19.9K",
// "53.5M" or "200M" that fits beside a peak marker without crowding the trace.
func CompactRate(v float64, binary bool) string {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return "0B"
	}
	base := 1000.0
	if binary {
		base = 1024.0
	}
	suffixes := []string{"B", "K", "M", "G", "T", "P"}
	i := 0
	for v >= base && i < len(suffixes)-1 {
		v /= base
		i++
	}
	if i < len(suffixes)-1 && math.Round(v*10)/10 >= base {
		v /= base
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%.0fB", v)
	}
	if v >= 100 {
		return fmt.Sprintf("%.0f%s", v, suffixes[i])
	}
	s := strings.TrimSuffix(fmt.Sprintf("%.1f", v), ".0")
	return s + suffixes[i]
}

// findTracePeaks returns up to 3 local maxima in cols, largest first, spaced
// apart so their inline labels do not collide.
func findTracePeaks(cols []float64, horizontal, plotW int) []tracePeak {
	if len(cols) == 0 || horizontal <= 0 || plotW <= 0 {
		return nil
	}
	globalMax := 0.0
	for _, v := range cols {
		if !math.IsNaN(v) && v > globalMax {
			globalMax = v
		}
	}
	if globalMax <= 0 {
		return nil
	}

	var candidates []tracePeak
	for i := 0; i < len(cols); {
		if math.IsNaN(cols[i]) || cols[i] <= 0 {
			i++
			continue
		}
		j := i + 1
		for j < len(cols) && !math.IsNaN(cols[j]) && cols[j] == cols[i] {
			j++
		}
		leftOK := i == 0 || math.IsNaN(cols[i-1]) || cols[i-1] < cols[i]
		rightOK := j == len(cols) || math.IsNaN(cols[j]) || cols[j] < cols[i]
		if leftOK && rightOK {
			mid := (i + j - 1) / 2
			candidates = append(candidates, tracePeak{col: mid, val: cols[mid]})
		}
		i = j
	}
	if len(candidates) == 0 {
		return nil
	}

	// Largest first; tie-break by newest (rightmost) column.
	sort.Slice(candidates, func(a, b int) bool {
		if candidates[a].val != candidates[b].val {
			return candidates[a].val > candidates[b].val
		}
		return candidates[a].col > candidates[b].col
	})

	maxPeaks := 3
	if plotW < 22 {
		maxPeaks = 1
	} else if plotW < 32 {
		maxPeaks = 2
	}
	minCellGap := max(10, plotW/5)
	minVal := globalMax * 0.15

	var chosen []tracePeak
	for _, c := range candidates {
		if len(chosen) >= maxPeaks {
			break
		}
		if len(chosen) > 0 && c.val < minVal {
			break
		}
		cx := c.col / horizontal
		tooClose := false
		for _, prev := range chosen {
			px := prev.col / horizontal
			if cx-px < minCellGap && px-cx < minCellGap {
				tooClose = true
				break
			}
		}
		if !tooClose {
			chosen = append(chosen, c)
		}
	}
	return chosen
}

type labelGrid struct {
	gutter, w, h int
	used         []bool
}

func newLabelGrid(gutter, w, h int) *labelGrid {
	return &labelGrid{gutter: gutter, w: w, h: h, used: make([]bool, w*h)}
}

func (g *labelGrid) mark(x, y, length int) {
	if y < 0 || y >= g.h {
		return
	}
	for i := 0; i < length; i++ {
		cx := x + i
		if cx >= 0 && cx < g.w {
			g.used[y*g.w+cx] = true
		}
	}
}

func (g *labelGrid) fits(x, y, length int) bool {
	if length <= 0 || y < 0 || y >= g.h || x < g.gutter || x+length > g.w {
		return false
	}
	for i := 0; i < length; i++ {
		if g.used[y*g.w+x+i] {
			return false
		}
	}
	return true
}

func (g *labelGrid) place(b *Buffer, x, y int, text string, style Style) bool {
	lw := StringWidth(text)
	if !g.fits(x, y, lw) {
		return false
	}
	b.Put(text, x, y, style)
	g.mark(x, y, lw)
	return true
}

const traceLiveEdgeMargin = 6

// drawTracePeaksAndLive places peak markers (upper and mirrored lower), the
// current live value in the top-right header row, and inline peak labels
// written as "peak <value>" that follow the peak's column. Peaks within
// traceLiveEdgeMargin columns of the live edge, equal to the live value within
// display precision, or on/directly under the live header show only their
// marker so they never read as a duplicate live number.
func drawTracePeaksAndLive(b *Buffer, g Graph, cols []float64, upper, lower []int, gutter, horizontal, vertical int) {
	w, h := b.Width(), b.Height()
	plotW := w - gutter
	if plotW <= 0 || h <= 0 || len(cols) == 0 {
		return
	}

	peakStyle := g.PeakStyle
	if peakStyle == (Style{}) {
		peakStyle = g.TraceColors.Peak
	}
	if peakStyle == (Style{}) {
		peakStyle = g.Style
	}
	liveStyle := g.LiveStyle
	if liveStyle == (Style{}) {
		liveStyle = g.TraceColors.Live
	}
	if liveStyle == (Style{}) {
		liveStyle = g.Style
	}
	formatPeak := g.PeakFormat
	if formatPeak == nil {
		formatPeak = func(v float64) string { return CompactRate(v, g.Binary) }
	}

	upMarker, downMarker := '◆', '◆'
	if vertical == 1 {
		upMarker, downMarker = '^', 'v'
	}

	peaks := findTracePeaks(cols, horizontal, plotW)
	grid := newLabelGrid(gutter, w, h)

	// Place the live-edge current value first in the top-right header row (row 0).
	liveCol := -1
	for i := len(cols) - 1; i >= 0; i-- {
		if !math.IsNaN(cols[i]) {
			liveCol = i
			break
		}
	}
	liveText := ""
	liveRow := -1
	liveStartX := w
	if liveCol >= 0 && plotW >= 16 {
		liveText = formatPeak(cols[liveCol])
		lw := StringWidth(liveText)
		lx := w - lw
		if lx >= gutter && grid.place(b, lx, 0, liveText, liveStyle) {
			liveRow = 0
			liveStartX = lx
		}
	}

	type placedPeak struct {
		x, yUp, yDown int
		val           float64
	}
	placed := make([]placedPeak, 0, len(peaks))
	for _, p := range peaks {
		px := gutter + p.col/horizontal
		if px < gutter || px >= w {
			continue
		}
		yUp := upper[p.col] / vertical
		if yUp > 0 && b.Cell(px, yUp-1).Rune == ' ' {
			yUp--
		}
		yDown := lower[p.col] / vertical
		if yDown < h-1 && b.Cell(px, yDown+1).Rune == ' ' {
			yDown++
		}
		if liveRow < 0 || yUp != liveRow || px < liveStartX {
			b.Set(px, yUp, Cell{Rune: upMarker, Style: peakStyle})
			grid.mark(px, yUp, 1)
		}
		if yDown != yUp && h >= 3 && (liveRow < 0 || yDown != liveRow || px < liveStartX) {
			b.Set(px, yDown, Cell{Rune: downMarker, Style: peakStyle})
			grid.mark(px, yDown, 1)
		}
		placed = append(placed, placedPeak{x: px, yUp: yUp, yDown: yDown, val: p.val})
	}

	// Only draw inline text labels when the plot is wide enough to hold them
	// cleanly alongside the trace.
	if plotW < 16 {
		return
	}

	// Reserve row 0 (the live-value row) and the columns directly beneath the
	// live value on row 1 so a peak label never sits on, beside, or directly
	// under the live number.
	if liveRow >= 0 {
		grid.mark(gutter, liveRow, w-gutter)
		if liveRow+1 < h && liveStartX < w {
			grid.mark(liveStartX, liveRow+1, w-liveStartX)
		}
	}

	placePeakLabel := func(p placedPeak) {
		valText := formatPeak(p.val)
		if p.x >= w-traceLiveEdgeMargin {
			return
		}
		if liveCol >= 0 && valText == liveText {
			return
		}
		text := "peak " + valText
		lw := StringWidth(text)
		labelY := p.yUp
		if labelY == liveRow && labelY+1 < h {
			labelY++
		}
		candidates := []struct{ x, y int }{
			{p.x + 2, labelY},
			{p.x - lw - 1, labelY},
			{p.x + 1, labelY},
			{p.x - lw, labelY},
		}
		if labelY+1 < h {
			candidates = append(candidates,
				struct{ x, y int }{p.x + 2, labelY + 1},
				struct{ x, y int }{p.x - lw - 1, labelY + 1},
			)
		}
		if p.yDown != p.yUp && h >= 3 {
			candidates = append(candidates,
				struct{ x, y int }{p.x + 2, p.yDown},
				struct{ x, y int }{p.x - lw - 1, p.yDown},
				struct{ x, y int }{p.x + 1, p.yDown},
				struct{ x, y int }{p.x - lw, p.yDown},
			)
		}
		for _, c := range candidates {
			if grid.place(b, c.x, c.y, text, peakStyle) {
				return
			}
		}
	}

	for _, p := range placed {
		placePeakLabel(p)
	}
}
