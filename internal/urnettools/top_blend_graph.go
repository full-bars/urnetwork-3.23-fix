package urnettools

import (
	"math"
	"sort"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

var (
	blendBlockRunes = [8]rune{'▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'}
	blendASCIIRunes = [8]rune{'.', '.', '-', '-', '=', '=', '#', '#'}
)

// blendSeriesData holds one directional series (total or billable, upload or
// download) with optional IPv4/IPv6 splits and 3-minute summary figures.
type blendSeriesData struct {
	label       string
	nowTotal    float64
	nowV4       float64
	nowV6       float64
	histTotal   []float64
	histV4      []float64
	histV6      []float64
	histNewest  time.Time
	hasV6       bool
	intervalSec float64

	peak       float64
	peakAgeSec int
	mean       float64
	last30Mean float64
	last30Peak float64
	p95        float64
	volTotal   float64 // bytes over the 3m window
	volV4      float64
	volV6      float64
}

// computeBlendStats fills the 3-minute summary metrics on s from its history.
// When the sample clock is known, only samples inside the displayed window
// count, so a stalled provider ages out of the summary as it ages out of the
// graph. The last-30-second figures use their own cutoff inside that window.
func computeBlendStats(s *blendSeriesData, windowSec int, now time.Time) {
	if s.intervalSec <= 0 {
		s.intervalSec = 1
	}
	s.peak = 0
	s.peakAgeSec = 0
	s.mean = 0
	s.last30Mean = 0
	s.last30Peak = 0
	s.p95 = 0
	s.volTotal = 0
	s.volV4 = 0
	s.volV6 = 0
	interval := time.Duration(s.intervalSec * float64(time.Second))
	timed := !s.histNewest.IsZero() && !now.IsZero() && interval > 0
	// The current rate is an observation at the snapshot's sample time, so it
	// expires with the history instead of restoring a peak after a stall.
	nowPeak := max(s.nowTotal, 0)
	nowEligible := nowPeak > 0
	nowAge := 0.0
	if nowEligible && timed {
		age := now.Sub(s.histNewest).Seconds()
		if age >= float64(windowSec) {
			nowEligible = false
		} else {
			nowAge = max(age, 0)
		}
	}
	n := len(s.histTotal)
	if n == 0 {
		if nowEligible {
			s.peak = nowPeak
			s.peakAgeSec = int(math.Round(nowAge))
		}
		return
	}
	winSamples := int(math.Round(float64(windowSec) / s.intervalSec))
	if winSamples < 1 {
		winSamples = 1
	}
	start := max(0, n-winSamples)
	n30 := int(math.Round(30.0 / s.intervalSec))
	if n30 < 1 {
		n30 = 1
	}
	start30 := max(start, n-n30)
	windowStart := now.Add(-time.Duration(windowSec) * time.Second)
	cutoff30 := now.Add(-30 * time.Second)

	var sum, sum30, sumV4, sumV6 float64
	var sorted []float64
	peakIdx := -1
	peak := 0.0
	countWin, count30 := 0, 0
	for idx := 0; idx < n; idx++ {
		inWin := idx >= start
		in30 := idx >= start30
		if timed {
			ts := s.histNewest.Add(-time.Duration(n-1-idx) * interval)
			inWin = ts.After(windowStart) && !ts.After(now)
			in30 = inWin && ts.After(cutoff30)
		}
		if !inWin {
			continue
		}
		v := s.histTotal[idx]
		if v < 0 {
			v = 0
		}
		sorted = append(sorted, v)
		sum += v
		countWin++
		if v >= peak {
			peak = v
			peakIdx = idx
		}
		if in30 {
			sum30 += v
			count30++
			if v > s.last30Peak {
				s.last30Peak = v
			}
		}
		if s.hasV6 {
			v4, v6 := blendSampleSplit(s.histTotal, s.histV4, s.histV6, idx)
			sumV4 += v4
			sumV6 += v6
		}
	}
	if nowEligible && nowPeak > peak {
		s.peak = nowPeak
		s.peakAgeSec = int(math.Round(nowAge))
	} else if countWin > 0 {
		s.peak = peak
		age := float64(n-1-peakIdx) * s.intervalSec
		if timed {
			age = now.Sub(s.histNewest.Add(-time.Duration(n-1-peakIdx) * interval)).Seconds()
		} else if !s.histNewest.IsZero() && !now.IsZero() {
			if elapsed := now.Sub(s.histNewest).Seconds(); elapsed > 0 {
				age += elapsed
			}
		}
		s.peakAgeSec = int(math.Round(max(age, 0)))
	}
	if countWin > 0 {
		s.mean = sum / float64(countWin)
		s.volTotal = sum * s.intervalSec
		if s.hasV6 {
			s.volV4 = sumV4 * s.intervalSec
			s.volV6 = sumV6 * s.intervalSec
		}
		sort.Float64s(sorted)
		p95Idx := int(math.Ceil(0.95*float64(len(sorted)))) - 1
		p95Idx = max(0, min(p95Idx, len(sorted)-1))
		s.p95 = sorted[p95Idx]
	}
	if count30 > 0 {
		s.last30Mean = sum30 / float64(count30)
	}
}

// blendSampleSplit reads one index's v4 and v6 values safely, clamping negatives.
func blendSampleSplit(total, v4s, v6s []float64, idx int) (v4, v6 float64) {
	if idx >= 0 && idx < len(v4s) && v4s[idx] > 0 {
		v4 = v4s[idx]
	}
	if idx >= 0 && idx < len(v6s) && v6s[idx] > 0 {
		v6 = v6s[idx]
	}
	// When v4 history is shorter or missing but total and v6 exist, derive v4.
	if v4 == 0 && idx >= 0 && idx < len(total) && total[idx] > v6 {
		v4 = total[idx] - v6
	}
	return v4, v6
}

// bucketBlendSeries places histTotal/histV4/histV6 on a time axis ending at
// now and maps them into cols columns over windowSec. Each column takes the
// busiest sample in its bucket (highest total rate) and keeps the v4/v6 split
// from that same sample. Samples older than the window move off the left, and
// an unsampled interval stays empty instead of right-aligning stale data.
func bucketBlendSeries(histTotal, histV4, histV6 []float64, hasV6 bool, cols int, newest, now time.Time, intervalSec, windowSec float64) (bTotal, bV4, bV6 []float64) {
	if cols <= 0 {
		return nil, nil, nil
	}
	bTotal = make([]float64, cols)
	if hasV6 {
		bV4 = make([]float64, cols)
		bV6 = make([]float64, cols)
	}
	n := len(histTotal)
	if n == 0 || intervalSec <= 0 || windowSec <= 0 || newest.IsZero() {
		return bTotal, bV4, bV6
	}
	interval := time.Duration(intervalSec * float64(time.Second))
	window := time.Duration(windowSec * float64(time.Second))
	if interval <= 0 || window <= 0 {
		return bTotal, bV4, bV6
	}
	start := now.Add(-window)
	for idx := 0; idx < n; idx++ {
		ts := newest.Add(-time.Duration(n-1-idx) * interval)
		if ts.Before(start) || ts.After(now) {
			continue
		}
		col := int(float64(ts.Sub(start)) / float64(window) * float64(cols))
		if col < 0 {
			col = 0
		} else if col >= cols {
			col = cols - 1
		}
		tot := histTotal[idx]
		if tot < 0 {
			tot = 0
		}
		v4, v6 := 0.0, 0.0
		if hasV6 {
			v4, v6 = blendSampleSplit(histTotal, histV4, histV6, idx)
			if v4+v6 > tot {
				tot = v4 + v6
			}
		}
		if tot <= bTotal[col] {
			continue
		}
		bTotal[col] = tot
		if hasV6 {
			bV4[col] = v4
			bV6[col] = v6
		}
	}
	return bTotal, bV4, bV6
}

// drawBlendStackedGraph paints a Stacks-style stacked two-colour bar chart into
// b, plus a separate 1-row thin IPv6 strip at the bottom of b on its own scale.
//
// Invariants when hasV6 is true:
//  1. IPv4 is drawn at the bottom (#508CEE) and IPv6 is drawn on top (#C1F28C).
//  2. Whenever bV6[x] > 0, IPv6 occupies at least one visible cell in v6Style
//     in the stacked area (never hidden under dominant IPv4).
//  3. Whenever b.Height() >= 2, the bottom row is a dedicated thin IPv6 strip
//     scaled strictly to max(bV6), showing at least a 1/8 block whenever bV6[x] > 0.
//
// When hasV6 is false (provider snapshot has nil IPv6 counters), the full height
// draws combined rates in fallbackStyle with no IPv6 cells and no IPv6 strip.
func drawBlendStackedGraph(b *tui.Buffer, bTotal, bV4, bV6 []float64, hasV6 bool, peak float64, v4Style, v6Style, fallbackStyle tui.Style, ascii bool) {
	w, h := b.Width(), b.Height()
	if w <= 0 || h <= 0 || len(bTotal) == 0 {
		return
	}
	cols := min(w, len(bTotal))
	if peak <= 0 {
		for x := 0; x < cols; x++ {
			if bTotal[x] > peak {
				peak = bTotal[x]
			}
		}
	}
	if peak <= 0 {
		return
	}

	blocks := blendBlockRunes
	fullRune := '█'
	v4Char := '█'
	v6Char := '█'
	if ascii {
		blocks = blendASCIIRunes
		fullRune = '#'
		v4Char = '#'
		v6Char = '+'
	}

	if !hasV6 {
		for x := 0; x < cols; x++ {
			tot := bTotal[x]
			if tot <= 0 {
				continue
			}
			eighths := int(math.Round((tot / peak) * float64(h*8)))
			if eighths < 1 {
				eighths = 1
			}
			if eighths > h*8 {
				eighths = h * 8
			}
			full := eighths / 8
			rem := eighths % 8
			for i := 0; i < full; i++ {
				b.Set(x, h-1-i, tui.Cell{Rune: fullRune, Style: fallbackStyle})
			}
			if rem > 0 && full < h {
				b.Set(x, h-1-full, tui.Cell{Rune: blocks[rem-1], Style: fallbackStyle})
			}
		}
		return
	}

	// Reserve the bottom row for the dedicated thin IPv6 strip when h >= 2.
	stackH := h
	stripY := -1
	if h >= 2 {
		stackH = h - 1
		stripY = h - 1
	}

	maxV6 := 0.0
	for x := 0; x < cols; x++ {
		if x < len(bV6) && bV6[x] > maxV6 {
			maxV6 = bV6[x]
		}
	}

	for x := 0; x < cols; x++ {
		tot := bTotal[x]
		v4 := 0.0
		v6 := 0.0
		if x < len(bV4) {
			v4 = max(bV4[x], 0)
		}
		if x < len(bV6) {
			v6 = max(bV6[x], 0)
		}
		if v4+v6 > tot {
			tot = v4 + v6
		}
		if tot <= 0 {
			continue
		}

		if v6 <= 0 {
			// Pure IPv4 column: sub-cell precision in v4Style.
			eighths := int(math.Round((tot / peak) * float64(stackH*8)))
			if eighths < 1 {
				eighths = 1
			}
			if eighths > stackH*8 {
				eighths = stackH * 8
			}
			full := eighths / 8
			rem := eighths % 8
			for i := 0; i < full; i++ {
				b.Set(x, stackH-1-i, tui.Cell{Rune: v4Char, Style: v4Style})
			}
			if rem > 0 && full < stackH {
				b.Set(x, stackH-1-full, tui.Cell{Rune: blocks[rem-1], Style: v4Style})
			}
		} else {
			// Mixed or pure IPv6 column: guarantee at least 1 visible cell in
			// v6Style on top of IPv4 whenever v6 > 0.
			totalCells := int(math.Round((tot / peak) * float64(stackH)))
			if totalCells < 1 {
				totalCells = 1
			}
			if totalCells > stackH {
				totalCells = stackH
			}
			v6Cells := int(math.Round((v6 / tot) * float64(totalCells)))
			if v6Cells < 1 {
				v6Cells = 1
			}
			if v6Cells > stackH {
				v6Cells = stackH
			}
			v4Cells := totalCells - v6Cells
			if v4 > 0 && v4Cells < 0 {
				v4Cells = 0
			}
			if v4Cells+v6Cells > stackH {
				v4Cells = max(0, stackH-v6Cells)
			}
			for i := 0; i < v4Cells; i++ {
				b.Set(x, stackH-1-i, tui.Cell{Rune: v4Char, Style: v4Style})
			}
			for i := 0; i < v6Cells; i++ {
				y := stackH - 1 - v4Cells - i
				if y >= 0 {
					b.Set(x, y, tui.Cell{Rune: v6Char, Style: v6Style})
				}
			}
		}

		// Thin IPv6 strip on its own scale (maxV6).
		if stripY >= 0 && v6 > 0 && maxV6 > 0 {
			lvl := int(math.Ceil((v6 / maxV6) * 8.0))
			if lvl < 1 {
				lvl = 1
			}
			if lvl > 8 {
				lvl = 8
			}
			b.Set(x, stripY, tui.Cell{Rune: blocks[lvl-1], Style: v6Style})
		}
	}
}
