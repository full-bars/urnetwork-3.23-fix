package urnettools

import (
	"math"
	"sort"
	"strings"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// The Remote panel draws the mirrored transfer chart of the URnetwork client's
// statistics screen. One direction is drawn above a center line and the other
// below it, each as a curve through the samples, with a faint fill under it and
// the peak value labelled where it happened. The newest data is on the right
// and slides left as the clock moves.
//
// Everything in this file is a pure function of the chart input and the buffer
// it draws into: no terminal, no clock of its own, no globals. The caller owns
// the easing state of each scale and advances the clock, so a frame can be
// golden-tested at a fixed time.
//
// A half takes a list of series, so an upload curve, a download curve and a
// packet curve slot in beside the byte curve without another renderer. Series
// that share a Group share one scale, which is what keeps two curves of the
// same quantity comparable.

const (
	// remoteScaleEase is how long a scale takes to reach a new window peak.
	remoteScaleEase = 500 * time.Millisecond
	// remoteAverageBuckets is how many of the newest samples the corner
	// average covers.
	remoteAverageBuckets = 5
	// remoteDefaultWindow is how much time the plot spans by default.
	remoteDefaultWindow = 60 * time.Second
	// remoteMinWidth is the narrowest plot that still reads as a chart.
	remoteMinWidth = 8
	// remoteLiveEdgeMargin is how many columns from the right (live) edge a
	// peak must clear before its text label is drawn. Inside this margin only
	// a marker dot is drawn so the peak does not duplicate the header.
	remoteLiveEdgeMargin = 6
)

// Braille dot bits for one cell, bottom row first, the same packing the
// throughput graphs use.
var (
	remoteBrailleLeft  = [4]rune{0x40, 0x04, 0x02, 0x01}
	remoteBrailleRight = [4]rune{0x80, 0x20, 0x10, 0x08}
)

// remoteSeries is one curve: evenly spaced samples, oldest first, the newest at
// the chart's Newest time. Group names the scale it is drawn against. Glyph is
// the character the ASCII fallback draws; zero picks one from the series order.
// OverlapGlyph optionally marks shared ASCII cells with another series.
// Packets marks a packet rate series, formatted in pkt/s rather than bytes per
// second in the corner figures.
type remoteSeries struct {
	Label        string
	Prefix       string // optional short tag (e.g. "B", "T") in unified headers and peaks
	Style        tui.Style
	Group        string
	Glyph        rune
	OverlapGlyph rune
	Packets      bool
	Values       []float64
}

// remoteChart is one frame of the mirrored chart. Now is the clock the plot
// scrolls with, Newest the time of each series' newest sample. Scales holds the
// easing state per group, created on first use; the renderer folds the window
// peak into it, so the same map is passed again next frame.
type remoteChart struct {
	Up, Down []remoteSeries
	Title    string // optional left-side label on header row 0
	Note     string // optional muted note on header row 1 left (e.g. missing packet data)
	Now      time.Time
	Newest   time.Time
	Interval time.Duration
	Times    []time.Time
	Window   time.Duration
	Scales   map[string]*remoteScale
	ASCII    bool
	Dim      tui.Style // center line, legends and the peak labels
	Text     tui.Style // the direction arrows when a direction is active

	// Solid fills the area under every byte curve and shades it from dim at the
	// center line to full color at the far edge, the way btop draws its graphs.
	// Without it the area is a light stipple.
	Solid bool

	noEase bool // draw the newest sample at its real value (peak labels)
}

// remoteScale eases the height the plot scales to. A new window peak starts a
// short ease from wherever the scale is now, so the curve settles into a new
// peak instead of jumping.
type remoteScale struct {
	from, to float64
	start    time.Time
	set      bool
}

// target folds in the peak of the window and starts an ease when it changed.
func (s *remoteScale) target(peak float64, now time.Time) {
	if peak <= 0 || math.IsNaN(peak) || math.IsInf(peak, 0) {
		peak = 1
	}
	if !s.set {
		s.from, s.to, s.start, s.set = peak, peak, now, true
		return
	}
	if peak == s.to {
		return
	}
	s.from, s.to, s.start = s.valueAt(now), peak, now
}

// valueAt is the eased scale at now.
func (s *remoteScale) valueAt(now time.Time) float64 {
	if !s.set {
		return 1
	}
	progress := float64(now.Sub(s.start)) / float64(remoteScaleEase)
	progress = min(max(progress, 0), 1)
	eased := 1 - math.Pow(1-progress, 3) // ease out cubic
	return s.from + (s.to-s.from)*eased
}

// remoteLayout places the parts of one frame: a two-line top-right header
// (upload live rate on row 0, download live rate on row 1, matching the mobile
// app), then the upload plot above the center line and the download plot below
// it. A peak label row is reserved inside each half when tall enough, so a
// peak label never sits on the curve or shares a row with the live header.
// Very short heights (3 or 4 rows) collapse the header to one compact row.
type remoteChartLayout struct {
	headerUp, headerDown int // -1 when collapsed into headerUp
	compactHeader        bool
	center               int
	upY, upRows          int
	downY, downRows      int
	upPeak, downPeak     int // -1 when the half has no room for a label
}

func remoteLayout(h int) remoteChartLayout {
	l := remoteChartLayout{headerUp: 0, headerDown: -1, upPeak: -1, downPeak: -1}
	if h < 3 {
		return l
	}
	if h < 5 {
		l.compactHeader = true
		plotRows := h - 2
		l.upRows = (plotRows + 1) / 2
		l.downRows = plotRows - l.upRows
		l.upY = 1
		l.center = 1 + l.upRows
		l.downY = l.center + 1
		return l
	}
	l.headerDown = 1
	plotRows := h - 3 // 2 header rows + 1 center line
	l.upRows = (plotRows + 1) / 2
	l.downRows = plotRows - l.upRows
	l.upY = 2
	l.center = 2 + l.upRows
	l.downY = l.center + 1
	if l.upRows >= 2 {
		l.upPeak, l.upY, l.upRows = l.upY, l.upY+1, l.upRows-1
	}
	if l.downRows >= 2 {
		l.downPeak = l.downY + l.downRows - 1
		l.downRows--
	}
	return l
}

// remoteSample is one sample with the time it was taken, in Unix nanoseconds.
type remoteSample struct {
	at int64
	v  float64
}

// remotePoint is one place on a curve in dot space: x is a dot column and v the
// value at that column.
type remotePoint struct {
	x, v float64
}

// drawRemoteChart draws one frame of the chart into b.
func drawRemoteChart(b *tui.Buffer, c remoteChart) {
	w, h := b.Width(), b.Height()
	if w <= 0 || h <= 0 {
		return
	}
	if h < 3 || w < remoteMinWidth {
		drawRemoteSummary(b, c)
		return
	}
	if c.Window <= 0 {
		c.Window = remoteDefaultWindow
	}
	if c.Interval <= 0 {
		c.Interval = time.Second
	}
	scales := remoteScales(c)
	l := remoteLayout(h)

	if len(c.Up) == 0 && len(c.Down) == 0 {
		b.Put(tui.Truncate("remote: waiting for traffic", w, c.ASCII), 0, l.headerUp, c.Dim)
		return
	}
	headerLiveX := w
	if l.compactHeader {
		headerLiveX = c.drawCompactHeader(b, l.headerUp)
	} else {
		upX := c.drawHeaderUp(b, l.headerUp, c.Up, '▲')
		downX := c.drawHeaderDown(b, l.headerDown, c.Down, '▼')
		headerLiveX = min(upX, downX)
	}
	for x := 0; x < w; x++ {
		ch := '─'
		if c.ASCII {
			ch = '-'
		}
		b.Set(x, l.center, tui.Cell{Rune: ch, Style: c.Dim})
	}
	c.drawHalf(b, l, c.Up, true, scales)
	c.drawHalf(b, l, c.Down, false, scales)
	c.drawPeak(b, c.Up, true, l.upPeak, headerLiveX)
	c.drawPeak(b, c.Down, false, l.downPeak, w)
}

// drawRemoteSummary is the whole panel for a height that cannot hold the
// mirror: one line with the two current averages.
func drawRemoteSummary(b *tui.Buffer, c remoteChart) {
	line := "remote: waiting for traffic"
	up, down, ok := remoteNewest(c.Up), remoteNewest(c.Down), false
	if len(c.Up) > 0 || len(c.Down) > 0 {
		ok = true
	}
	if ok {
		line = "remote: " + tui.Rate(up) + " ▲"
		if len(c.Down) > 0 {
			line += "  " + tui.Rate(down) + " ▼"
		}
	}
	b.Put(tui.Truncate(line, b.Width(), c.ASCII), 0, 0, c.Dim)
}

// remoteScales folds the window peak of every scale group into its easing state
// and returns the scale each group is drawn against this frame. Groups are
// walked in sorted order so the easing never depends on map iteration.
func remoteScales(c remoteChart) map[string]float64 {
	peaks := map[string]float64{}
	for _, dir := range [][]remoteSeries{c.Up, c.Down} {
		for _, s := range dir {
			peak := remoteWindowPeak(c, s.Values)
			if peak > peaks[s.Group] {
				peaks[s.Group] = peak
			}
		}
	}
	if c.Scales == nil {
		// No state to ease: draw at the window peak, held away from zero.
		out := map[string]float64{}
		for g, peak := range peaks {
			out[g] = max(peak, 1)
		}
		return out
	}
	out := map[string]float64{}
	groups := make([]string, 0, len(peaks))
	for g := range peaks {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	for _, g := range groups {
		s := c.Scales[g]
		if s == nil {
			s = &remoteScale{}
			c.Scales[g] = s
		}
		s.target(peaks[g], c.Now)
		out[g] = s.valueAt(c.Now)
	}
	return out
}

// remoteWindowPeak is the largest sample the plot shows for a series. A sample
// is shown while it is no older than the window before Now: its age is the time
// the newest sample has been held plus its distance back in the history. A
// retained snapshot therefore ages out on the clock, at the same boundary the
// drawn points use, instead of holding a peak the curve has already dropped.
// A chart with no date (a caller that supplies only the samples) falls back to
// sample distance.
func remoteWindowPeak(c remoteChart, vals []float64) float64 {
	peak := 0.0
	dated := c.Window > 0 && !c.Now.IsZero() && !c.Newest.IsZero()
	windowStart := c.Now.Add(-c.Window)
	for i := len(vals) - 1; i >= 0; i-- {
		back := time.Duration(len(vals)-1-i) * c.Interval
		if dated {
			if c.sampleTime(i, len(vals)).Before(windowStart) {
				break
			}
		} else if back > c.Window {
			break
		}
		if v := vals[i]; v > peak && !math.IsNaN(v) && !math.IsInf(v, 0) {
			peak = v
		}
	}
	return peak
}

// remoteAverage is the corner figure: the mean of the newest buckets, which is
// what the client app prints above and below the chart.
func remoteAverage(vals []float64) float64 {
	sum, n := 0.0, 0
	for i := len(vals) - 1; i >= 0 && n < remoteAverageBuckets; i-- {
		if math.IsNaN(vals[i]) || math.IsInf(vals[i], 0) {
			continue
		}
		sum += max(vals[i], 0)
		n++
	}
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}

// windowAverage is remoteAverage over the samples the chart window still shows.
// A history that went stale reads 0, the same as the curves and the share line
// built from the same window. Without a time basis it falls back to the raw
// newest samples.
func (c remoteChart) windowAverage(vals []float64) float64 {
	if c.Window <= 0 || c.Interval <= 0 || c.Newest.IsZero() || c.Now.IsZero() {
		return remoteAverage(vals)
	}
	windowStart := c.Now.Add(-c.Window)
	sum, n := 0.0, 0
	for i := len(vals) - 1; i >= 0 && n < remoteAverageBuckets; i-- {
		at := c.sampleTime(i, len(vals))
		if at.Before(windowStart) {
			break
		}
		if math.IsNaN(vals[i]) || math.IsInf(vals[i], 0) {
			continue
		}
		sum += max(vals[i], 0)
		n++
	}
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}

// remoteNewest is the newest sample of a direction, for the one-line summary.
func remoteNewest(dir []remoteSeries) float64 {
	if len(dir) == 0 {
		return 0
	}
	return remoteAverage(dir[0].Values)
}

// drawLegend prints the direction's series names on the row and gives the rest
// of the row to the averages. The figures come first: when both do not fit side
// by side, the legend is dropped rather than the numbers. Empty labels are
// skipped so a packet series with no name does not clutter the row.
func (c remoteChart) drawLegend(b *tui.Buffer, row int, dir []remoteSeries, arrow rune) {
	if row < 0 || len(dir) == 0 {
		return
	}
	labels := make([]string, 0, len(dir))
	for _, s := range dir {
		if s.Label == "" {
			continue
		}
		labels = append(labels, s.Label)
	}
	if len(labels) == 0 {
		return
	}
	text := strings.Join(labels, " ") + " " + string(arrow)
	b.Put(tui.Truncate(text, b.Width(), c.ASCII), 0, row, c.Dim)
}

// remoteSegment is one piece of the corner figures: a formatted average in its
// series color, or the direction arrow. packets marks a packet rate, which is
// dropped before the bytes rate when the row is too narrow for both.
type remoteSegment struct {
	text    string
	style   tui.Style
	packets bool
}

// averageSegments builds the corner figures for one direction: the newest
// average of each series, then the arrow, which is bright when the direction
// carries traffic and muted when it does not.
func (c remoteChart) averageSegments(dir []remoteSeries, arrow rune) ([]remoteSegment, bool) {
	segs := make([]remoteSegment, 0, len(dir)+1)
	active := false
	for _, s := range dir {
		avg := c.windowAverage(s.Values)
		st := s.Style
		if s.Packets {
			if avg <= 0 {
				st = c.Dim
			} else {
				active = true
			}
			segs = append(segs, remoteSegment{text: tui.PacketRate(avg), style: st, packets: true})
			continue
		}
		if avg <= 0 {
			st = c.Dim
		} else {
			active = true
		}
		txt := tui.Rate(avg)
		if s.Prefix != "" {
			txt = s.Prefix + " " + txt
		}
		segs = append(segs, remoteSegment{text: txt, style: st})
	}
	st := c.Dim
	if active {
		st = c.Text
	}
	return append(segs, remoteSegment{text: string(arrow), style: st}), active
}

// segmentsWidth is how many cells a run of segments occupies, gap included.
func segmentsWidth(segs []remoteSegment) int {
	width := 0
	for i, sg := range segs {
		if i > 0 {
			width += 2
		}
		width += tui.StringWidth(sg.text)
	}
	return width
}

// putSegments draws the segments from x.
func (c remoteChart) putSegments(b *tui.Buffer, row, x int, segs []remoteSegment) {
	for i, sg := range segs {
		if i > 0 {
			x = b.Put("  ", x, row, tui.Style{})
		}
		x = b.Put(tui.Truncate(sg.text, max(b.Width()-x, 0), c.ASCII), x, row, sg.style)
	}
}

// fitSegments trims segments until they fit inside maxW, dropping packet rates
// first and secondary byte series next, keeping the primary byte rate and the
// direction arrow last.
func fitSegments(segs []remoteSegment, maxW int) ([]remoteSegment, int) {
	width := segmentsWidth(segs)
	for len(segs) > 2 && width > maxW {
		drop := len(segs) - 2 // last non-arrow segment by default
		for i, sg := range segs[:len(segs)-1] {
			if sg.packets {
				drop = i
				break
			}
		}
		width -= tui.StringWidth(segs[drop].text) + 2
		segs = append(segs[:drop], segs[drop+1:]...)
	}
	return segs, width
}

// drawHeaderUp paints header row 0: optional title or legend on the left,
// upload live figures right-aligned, and returns the starting column of the
// live figures.
func (c remoteChart) drawHeaderUp(b *tui.Buffer, row int, dir []remoteSeries, arrow rune) int {
	w := b.Width()
	if row < 0 || len(dir) == 0 {
		return w
	}
	segs, _ := c.averageSegments(dir, arrow)
	segs, width := fitSegments(segs, w)
	liveX := max(w-width, 0)
	if c.Title != "" {
		if tui.StringWidth(c.Title)+1 <= liveX {
			b.Put(c.Title, 0, row, c.Dim)
		}
	} else if legend := c.legendWidth(dir); legend > 0 && legend+1 <= liveX {
		c.drawLegend(b, row, dir, arrow)
	}
	c.putSegments(b, row, liveX, segs)
	return liveX
}

// drawHeaderDown paints header row 1: optional note (such as missing packet
// data) on the left, download live figures right-aligned, and returns the
// starting column of the live figures.
func (c remoteChart) drawHeaderDown(b *tui.Buffer, row int, dir []remoteSeries, arrow rune) int {
	w := b.Width()
	if row < 0 {
		return w
	}
	if len(dir) == 0 {
		b.Put(tui.Truncate("total not reported", w, c.ASCII), 0, row, c.Dim)
		return w
	}
	segs, _ := c.averageSegments(dir, arrow)
	segs, width := fitSegments(segs, w)
	liveX := max(w-width, 0)
	if c.Note != "" {
		if avail := liveX - 2; avail >= 8 {
			b.Put(tui.Truncate(c.Note, avail, c.ASCII), 0, row, c.Dim)
		}
	} else if c.Title == "" {
		if legend := c.legendWidth(dir); legend > 0 && legend+1 <= liveX {
			c.drawLegend(b, row, dir, arrow)
		}
	}
	c.putSegments(b, row, liveX, segs)
	return liveX
}

// drawCompactHeader paints both directions on one row when the chart height
// cannot spare two header rows.
func (c remoteChart) drawCompactHeader(b *tui.Buffer, row int) int {
	w := b.Width()
	if row < 0 {
		return w
	}
	var segs []remoteSegment
	if len(c.Up) > 0 {
		upSegs, _ := c.averageSegments(c.Up, '▲')
		segs = append(segs, upSegs...)
	}
	if len(c.Down) > 0 {
		dnSegs, _ := c.averageSegments(c.Down, '▼')
		segs = append(segs, dnSegs...)
	}
	if len(segs) == 0 {
		return w
	}
	width := segmentsWidth(segs)
	for len(segs) > 2 && width > w {
		drop := -1
		for i, sg := range segs {
			if sg.packets {
				drop = i
				break
			}
		}
		if drop < 0 {
			drop = len(segs) - 1
		}
		width -= tui.StringWidth(segs[drop].text) + 2
		segs = append(segs[:drop], segs[drop+1:]...)
	}
	liveX := max(w-width, 0)
	c.putSegments(b, row, liveX, segs)
	return liveX
}

// legendWidth is how many cells a direction's legend occupies.
func (c remoteChart) legendWidth(dir []remoteSeries) int {
	labels := make([]string, 0, len(dir))
	for _, s := range dir {
		if s.Label == "" {
			continue
		}
		labels = append(labels, s.Label)
	}
	if len(labels) == 0 {
		return 0
	}
	return tui.StringWidth(strings.Join(labels, " ")) + 2
}

// drawHalf draws every curve of one half into the rows the layout gave it.
// A packet series with no positive sample draws nothing: its corner figure
// still says so, muted, and the half keeps its bytes-only picture.
func (c remoteChart) drawHalf(b *tui.Buffer, l remoteChartLayout, dir []remoteSeries, up bool, scales map[string]float64) {
	y0, rows := l.upY, l.upRows
	if !up {
		y0, rows = l.downY, l.downRows
	}
	if rows < 1 || len(dir) == 0 {
		return
	}
	if c.ASCII {
		// Draw from the back so the first series (the byte curve) lands on top
		// of the packet curve in the cells they share.
		for i := len(dir) - 1; i >= 0; i-- {
			s := dir[i]
			if s.Packets && !anyPositive(s.Values) {
				continue
			}
			pts := remotePointsOf(c, s.Values, 2*b.Width())
			if len(pts) == 0 {
				continue
			}
			c.drawHalfASCII(b, s, pts, scales[s.Group], up, y0, rows, i, dir)
		}
		return
	}
	cv := newRemoteCanvas(b.Width(), rows, dir)
	cv.solid, cv.up = c.Solid, up
	// The byte series is first and must stay readable, so it is plotted last
	// and wins the cells where a packet curve crosses it.
	for i := len(dir) - 1; i >= 0; i-- {
		s := dir[i]
		if s.Packets && !anyPositive(s.Values) {
			continue
		}
		pts := remotePointsOf(c, s.Values, 2*b.Width())
		if len(pts) == 0 {
			continue
		}
		cv.plot(pts, scales[s.Group], up, i)
	}
	cv.draw(b, y0)
}

// anyPositive reports whether a series carries at least one positive sample.
func anyPositive(vals []float64) bool {
	for _, v := range vals {
		if v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
			return true
		}
	}
	return false
}

// drawHalfASCII is the fallback for terminals without braille: one column per
// cell, the curve drawn as a run of glyphs from the center outward.
func (c remoteChart) drawHalfASCII(b *tui.Buffer, s remoteSeries, pts []remotePoint, scale float64, up bool, y0, rows, idx int, dir []remoteSeries) {
	if scale <= 0 {
		scale = 1
	}
	glyph := s.Glyph
	if glyph == 0 {
		glyph = []rune{'#', '+', '*', 'o'}[idx%4]
	}
	for x := 0; x < b.Width(); x++ {
		frac := max(0, remoteCurveAt(pts, float64(2*x))) / scale
		h := int(math.Round(min(frac, 1) * float64(rows)))
		h = min(max(h, 0), rows)
		for i := 0; i < h; i++ {
			y := y0 + rows - 1 - i
			if !up {
				y = y0 + i
			}
			cellGlyph := glyph
			if s.OverlapGlyph != 0 {
				old := b.Cell(x, y).Rune
				for j := idx + 1; j < len(dir); j++ {
					other := dir[j].Glyph
					if other == 0 {
						other = []rune{'#', '+', '*', 'o'}[j%4]
					}
					if (old == other && other != glyph) || old == s.OverlapGlyph {
						cellGlyph = s.OverlapGlyph
						break
					}
				}
			}
			b.Set(x, y, tui.Cell{Rune: cellGlyph, Style: s.Style})
		}
	}
}

// drawPeak labels the window peak of a half on its dedicated peak row. The
// label follows the peak's column as the chart scrolls left. When the peak is
// at or within remoteLiveEdgeMargin columns of the live edge, directly under
// the top-right live header, or equal to the live header value within display
// precision, only a marker dot is drawn so the peak never reads as a second
// copy of the live number. Otherwise the label is written "peak <value> ▲/▼".
func (c remoteChart) drawPeak(b *tui.Buffer, dir []remoteSeries, up bool, row, headerLiveX int) {
	w := b.Width()
	if row < 0 || w <= 0 || len(dir) == 0 {
		return
	}
	arrow := '▲'
	if !up {
		arrow = '▼'
	}
	marker := '•'
	if c.ASCII {
		marker = '*'
	}
	figures := make([]string, 0, len(dir))
	at := 0.0
	anyPeak := false
	allMatchLive := true
	for _, s := range dir {
		// Packet rates have a separate scale and are not byte-rate peaks.
		if s.Packets {
			continue
		}
		peak, x := 0.0, 0.0
		// The label states the real reading, not the value the curve has glided to.
		raw := c
		raw.noEase = true
		for _, p := range remotePointsOf(raw, s.Values, 2*w) {
			if p.v > peak {
				peak, x = p.v, p.x
			}
		}
		if peak > 0 && !anyPeak {
			anyPeak, at = true, x
		}
		peakRate := tui.Rate(peak)
		liveRate := tui.Rate(c.windowAverage(s.Values))
		if peakRate != liveRate {
			allMatchLive = false
		}
		if s.Prefix != "" {
			figures = append(figures, s.Prefix+" "+peakRate)
		} else {
			figures = append(figures, peakRate)
		}
	}
	if !anyPeak {
		return
	}
	peakCol := min(max(int(math.Round(at/2)), 0), w-1)
	nearLiveEdge := peakCol >= w-remoteLiveEdgeMargin
	underHeader := up && row == 2 && peakCol >= headerLiveX
	if nearLiveEdge || allMatchLive || underHeader {
		b.Set(peakCol, row, tui.Cell{Rune: marker, Style: c.Dim})
		return
	}
	text := "peak " + strings.Join(figures, " ") + " " + string(arrow)
	width := tui.StringWidth(text)
	maxEnd := w
	if up && row == 2 && headerLiveX < maxEnd {
		maxEnd = headerLiveX - 1
	}
	if width > maxEnd {
		b.Set(peakCol, row, tui.Cell{Rune: marker, Style: c.Dim})
		return
	}
	x := min(max(peakCol-width/2, 0), maxEnd-width)
	b.Put(text, x, row, c.Dim)
}

// remoteCanvas collects the dots of one half. A cell can carry only one color,
// so the curve wins over the fill and a later series wins over an earlier one
// in the few cells where two curves cross.
type remoteCanvas struct {
	cells, rows int
	curve, fill []int // series index + 1; 0 is empty
	styles      []tui.Style
	packets     []bool // series that are packet rates, never filled solid
	solid, up   bool
}

func newRemoteCanvas(cells, rows int, dir []remoteSeries) *remoteCanvas {
	cv := &remoteCanvas{cells: cells, rows: rows, curve: make([]int, cells*2*rows*4), fill: make([]int, cells*2*rows*4)}
	cv.styles = make([]tui.Style, len(dir))
	for i, s := range dir {
		cv.styles[i] = s.Style
	}
	cv.packets = make([]bool, len(dir))
	for i, s := range dir {
		cv.packets[i] = s.Packets
	}
	return cv
}

func (cv *remoteCanvas) setCurve(x, y, idx int) {
	if x < 0 || y < 0 || x >= cv.cells*2 || y >= cv.rows*4 {
		return
	}
	cv.curve[y*cv.cells*2+x] = idx + 1
}

func (cv *remoteCanvas) setFill(x, y, idx int) {
	if x < 0 || y < 0 || x >= cv.cells*2 || y >= cv.rows*4 {
		return
	}
	cv.fill[y*cv.cells*2+x] = idx + 1
}

// plot draws one curve: the value at every dot column, the gap between
// neighbouring columns filled so the line has no breaks, and a stippled fill
// between the curve and the center line.
func (cv *remoteCanvas) plot(pts []remotePoint, scale float64, up bool, idx int) {
	if scale <= 0 {
		scale = 1
	}
	maxH := float64(cv.rows*4 - 1)
	prev := -1
	for x := 0; x < cv.cells*2; x++ {
		frac := max(0, remoteCurveAt(pts, float64(x))) / scale
		// A curve drawn while an ease is still under it can exceed its half;
		// clamping the fraction keeps the conversion to an int well defined.
		h := int(math.Round(min(frac, 1) * maxH))
		h = min(max(h, 0), cv.rows*4-1)
		var y, base int
		if up {
			base, y = cv.rows*4-1, cv.rows*4-1-h
		} else {
			base, y = 0, h
		}
		var lo, hi int
		if up {
			lo, hi = y+1, base
		} else {
			lo, hi = base, y-1
		}
		if !cv.packets[idx] {
			for yy := lo; yy <= hi; yy++ {
				// A diagonal stipple, one dot in three: a wash under the curve that
				// reads as a filled area without competing with the line. A solid
				// graph fills every dot under a byte curve.
				if cv.solid || (x+yy)%3 == 0 {
					cv.setFill(x, yy, idx)
				}
			}
		}
		a, z := y, y
		if prev >= 0 {
			a, z = min(prev, y), max(prev, y)
		}
		for yy := a; yy <= z; yy++ {
			cv.setCurve(x, yy, idx)
		}
		prev = y
	}
}

// draw encodes the collected dots into cells: 2 by 4 dots per braille glyph.
func (cv *remoteCanvas) draw(b *tui.Buffer, y0 int) {
	for r := 0; r < cv.rows; r++ {
		for x := 0; x < cv.cells; x++ {
			var mask, fillMask rune
			var st, fst tui.Style
			var curvePacket bool
			for k := 0; k < 4; k++ {
				y := r*4 + (3 - k) // k counts from the bottom dot of the cell
				if idx := cv.curve[y*cv.cells*2+2*x]; idx != 0 {
					mask |= remoteBrailleLeft[k]
					st = cv.styles[idx-1]
					curvePacket = cv.packets[idx-1]
				}
				if idx := cv.curve[y*cv.cells*2+2*x+1]; idx != 0 {
					mask |= remoteBrailleRight[k]
					st = cv.styles[idx-1]
					curvePacket = cv.packets[idx-1]
				}
				if idx := cv.fill[y*cv.cells*2+2*x]; idx != 0 && mask == 0 {
					fillMask |= remoteBrailleLeft[k]
					fst = cv.styles[idx-1]
				}
				if idx := cv.fill[y*cv.cells*2+2*x+1]; idx != 0 && mask == 0 {
					fillMask |= remoteBrailleRight[k]
					fst = cv.styles[idx-1]
				}
			}
			// A packet curve is a crisp thin line with no fill, even over a
			// solid byte area.
			if mask != 0 && curvePacket {
				b.Set(x, y0+r, tui.Cell{Rune: 0x2800 + mask, Style: st})
				continue
			}
			if cv.solid && (fillMask != 0 || mask != 0) {
				// A solid cell keeps its fill dots beside the curve dots, and its
				// color follows its distance from the center line.
				var fm rune
				for k := 0; k < 4; k++ {
					y := r*4 + (3 - k)
					if cv.fill[y*cv.cells*2+2*x] != 0 && !cv.packets[cv.fill[y*cv.cells*2+2*x]-1] {
						fm |= remoteBrailleLeft[k]
					}
					if cv.fill[y*cv.cells*2+2*x+1] != 0 && !cv.packets[cv.fill[y*cv.cells*2+2*x+1]-1] {
						fm |= remoteBrailleRight[k]
					}
				}
				if fm != 0 || mask != 0 {
					base := st
					if mask == 0 {
						base = fst
					}
					b.Set(x, y0+r, tui.Cell{Rune: 0x2800 + mask | fm, Style: remoteShade(base, cv.shadeAt(r))})
					continue
				}
			}
			switch {
			case mask != 0:
				b.Set(x, y0+r, tui.Cell{Rune: 0x2800 + mask, Style: st})
			case fillMask != 0:
				fst.Attrs |= tui.AttrDim
				b.Set(x, y0+r, tui.Cell{Rune: 0x2800 + fillMask, Style: fst})
			}
		}
	}
}

func (c remoteChart) sampleTime(i, n int) time.Time {
	if len(c.Times) == n {
		return c.Times[i]
	}
	return c.Newest.Add(-time.Duration(n-1-i) * c.Interval)
}

// remotePointsOf places a series on the plot: samples inside the window, padded
// with zeros back to the window start so the curve ramps in from the baseline,
// held out to the clock, and bucketed by absolute time when there are more
// samples than dot columns so a completed column never changes as time moves.
func remotePointsOf(c remoteChart, vals []float64, dots int) []remotePoint {
	if dots < 2 || len(vals) == 0 || c.Window <= 0 || c.Interval <= 0 {
		return nil
	}
	windowStart := c.Now.Add(-c.Window)
	var samples []remoteSample
	for i := len(vals) - 1; i >= 0; i-- {
		at := c.sampleTime(i, len(vals))
		if at.Before(windowStart) {
			break
		}
		if math.IsNaN(vals[i]) || math.IsInf(vals[i], 0) {
			continue // a missed poll leaves the curve through its neighbours
		}
		samples = append(samples, remoteSample{at.UnixNano(), max(vals[i], 0)})
	}
	if len(samples) == 0 {
		return nil
	}
	for i, j := 0, len(samples)-1; i < j; i, j = i+1, j-1 {
		samples[i], samples[j] = samples[j], samples[i]
	}
	if !c.noEase {
		easeNewestSample(samples, c.Now)
	}
	if first := time.Unix(0, samples[0].at); first.After(windowStart) {
		var ramp []remoteSample
		for t := first.Add(-c.Interval); t.After(windowStart); t = t.Add(-c.Interval) {
			ramp = append(ramp, remoteSample{t.UnixNano(), 0})
		}
		for i, j := 0, len(ramp)-1; i < j; i, j = i+1, j-1 {
			ramp[i], ramp[j] = ramp[j], ramp[i]
		}
		samples = append(ramp, samples...)
	}
	if last := samples[len(samples)-1]; last.at < c.Now.UnixNano() {
		samples = append(samples, remoteSample{c.Now.UnixNano(), last.v})
	}
	if len(samples) > dots {
		samples = remoteBucketize(samples, dots, c.Window, windowStart.UnixNano())
	}
	pts := make([]remotePoint, len(samples))
	span := float64(c.Window)
	for i, s := range samples {
		x := float64(dots-1) * (1 - float64(c.Now.UnixNano()-s.at)/span)
		pts[i] = remotePoint{x: min(max(x, 0), float64(dots-1)), v: s.v}
	}
	return pts
}

// remoteBucketize averages runs of samples into at most dots buckets aligned to
// absolute time. The oldest bucket is dropped when it straddles the window
// start, since it would shimmer as samples fall off the left edge.
func remoteBucketize(samples []remoteSample, dots int, window time.Duration, windowStart int64) []remoteSample {
	width := int64(window) / int64(dots)
	if width < 1 {
		return samples
	}
	out := make([]remoteSample, 0, dots)
	for i := 0; i < len(samples); {
		id := samples[i].at / width
		sum, n, at := 0.0, 0, 0.0
		start := i
		for i < len(samples) && samples[i].at/width == id {
			sum += samples[i].v
			at += float64(samples[i].at)
			n++
			i++
		}
		if start == 0 && windowStart/width == id {
			continue // partial oldest bucket
		}
		out = append(out, remoteSample{at: int64(at / float64(n)), v: sum / float64(n)})
	}
	return out
}

// remoteCurveAt is the smoothed value at dot column x: Catmull-Rom between the
// two samples either side of it, held flat outside the sampled range.
func remoteCurveAt(pts []remotePoint, x float64) float64 {
	switch {
	case len(pts) == 0:
		return 0
	case len(pts) == 1:
		return pts[0].v
	case x <= pts[0].x:
		return pts[0].v
	case x >= pts[len(pts)-1].x:
		return pts[len(pts)-1].v
	}
	i := sort.Search(len(pts)-1, func(k int) bool { return pts[k+1].x >= x })
	if i >= len(pts)-1 {
		i = len(pts) - 2
	}
	f := 0.0
	if d := pts[i+1].x - pts[i].x; d > 0 {
		f = (x - pts[i].x) / d
	}
	return remoteCatmull(pts, i, f)
}

// remoteCatmull is the Catmull-Rom value between pts[i] and pts[i+1] at
// fraction f.
func remoteCatmull(pts []remotePoint, i int, f float64) float64 {
	at := func(k int) float64 { return pts[min(max(k, 0), len(pts)-1)].v }
	p0, p1, p2, p3 := at(i-1), at(i), at(i+1), at(i+2)
	return 0.5 * (2*p1 + (-p0+p2)*f + (2*p0-5*p1+4*p2-p3)*f*f + (-p0+3*p1-3*p2+p3)*f*f*f)
}

// remoteEaseDuration is how long the newest sample takes to glide from the one
// before it, the same half second the mobile app uses.
const remoteEaseDuration = 500 * time.Millisecond

// easeNewestSample moves the newest sample's value from its predecessor's to
// its own over remoteEaseDuration, counted from the time it was recorded, with
// an ease-out cubic. Without it the right edge of the curve jumps by a whole
// sample each second. The samples are oldest first, and only the newest is
// touched, so a finished column never changes.
func easeNewestSample(samples []remoteSample, now time.Time) {
	n := len(samples)
	if n < 2 {
		return
	}
	age := now.UnixNano() - samples[n-1].at
	if age < 0 || age >= int64(remoteEaseDuration) {
		return
	}
	p := float64(age) / float64(remoteEaseDuration)
	eased := 1 - (1-p)*(1-p)*(1-p)
	prev, last := samples[n-2].v, samples[n-1].v
	samples[n-1].v = prev + (last-prev)*eased
}

// shadeAt is how bright a solid cell on row r is: 0.3 at the center line up to
// 1.0 at the far edge of its half.
func (cv *remoteCanvas) shadeAt(r int) float64 {
	d := float64(r) + 0.5
	if cv.up {
		d = float64(cv.rows-1-r) + 0.5
	}
	return 0.3 + 0.7*min(d/float64(cv.rows), 1)
}

// remoteDimStyle returns the dim version of st in the same hue, used for
// Total alongside bright Billable in unified mirrored mode.
func remoteDimStyle(st tui.Style) tui.Style {
	if st == (tui.Style{}) {
		return st
	}
	if st.FG.Kind == tui.ColorRGB {
		r, g, b := st.FG.Components()
		scale := func(v uint8) uint8 { return uint8(math.Round(float64(v) * 0.55)) }
		st.FG = tui.RGB(scale(r), scale(g), scale(b))
	}
	st.Attrs |= tui.AttrDim
	return st
}

// remoteShade scales a style's color by f, 0 to 1. A truecolor foreground gets a
// true gradient. Any other color kind steps to dim in the lower part, which is
// all it can say.
func remoteShade(st tui.Style, f float64) tui.Style {
	if st.FG.Kind == tui.ColorRGB {
		r, g, b := st.FG.Components()
		scale := func(v uint8) uint8 { return uint8(math.Round(float64(v) * f)) }
		st.FG = tui.RGB(scale(r), scale(g), scale(b))
		return st
	}
	if f < 0.6 {
		st.Attrs |= tui.AttrDim
	}
	return st
}
