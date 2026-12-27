package urnettools

import (
	"fmt"
	"math"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// The IP family page draws billable traffic split by IP version. upload is tx,
// the bytes the provider sent away from the client, above the centre line, and
// download is rx below it, as on the direction pages. Each half carries two
// series: IPv4 in the green the other pages use, IPv6 in the URnetwork blue. The
// provider counts IPv6 and derives IPv4 by subtraction, so both series are real
// figures from the same second.
//
// A one row bar under the title states the window share of the two families.
// The page is offered only when the provider sends the family block, so an
// older provider keeps the pages it always had.

// familyPageID is the page's id and hit-region name.
const familyPageID = "family"

// familyShareBar is the row the share bar takes under the box title.
const familyShareBar = 1

// Split-view geometry for the IP family page.
const (
	// familySplitTitleRows is the title row each family pane draws above its chart.
	familySplitTitleRows = 1
	// familySplitChartMinH is the shortest remoteChart that still gives both
	// upload and download a plot row and a peak label row: header (1) + up peak (1)
	// + up plot (1) + center (1) + down plot (1) + down peak (1) + footer (1) = 7.
	familySplitChartMinH = 7
	// familySplitPaneMinH is the minimum height of one family pane (title + chart).
	familySplitPaneMinH = familySplitTitleRows + familySplitChartMinH
	// familySplitSideGap is the column between side-by-side panes.
	familySplitSideGap = 1
	// familySplitMinW is the narrowest side-by-side pane: wide enough for a
	// single-series legend and corner average ("IPv4 ▲" + "21.9 MiB/s  ▲" = 20)
	// plus a readable plot.
	familySplitMinW = 24
)

// familySplitMode is how the split view lays out the two family charts.
type familySplitMode int

const (
	// familySplitNone means the box is too small to stack or place side by side;
	// drawFamilyPage falls back to the combined chart.
	familySplitNone familySplitMode = iota
	familySplitStacked
	familySplitSideBySide
)

// familySplitLayout picks stacked, side-by-side, or combined fallback for an
// inner chart area of innerW x innerH cells.
func familySplitLayout(innerW, innerH int) familySplitMode {
	if innerH >= 2*familySplitPaneMinH && innerW >= remoteMinWidth {
		return familySplitStacked
	}
	if innerH >= familySplitPaneMinH && innerW >= 2*familySplitMinW+familySplitSideGap {
		return familySplitSideBySide
	}
	return familySplitNone
}

// familySplitModeFor reports the split layout that fits inside a content rect
// (box border = 2 cells on each axis, plus the share bar row).
func (m *topModel) familySplitModeFor(content tui.Rect) familySplitMode {
	height := content.H - 2 - familyShareBar
	if m.familyClientRow(height) != "" {
		height--
	}
	return familySplitLayout(content.W-2, height)
}

// familyClientRow is the clients' IPv6 dial line, when a chart area of this
// height keeps a row for it.
func (m *topModel) familyClientRow(height int) string {
	if height <= familyClientMinChart {
		return ""
	}
	return m.familyClientLine()
}

// familySplitHint returns the footer hint for the split toggle on the IPv4 / IPv6 page.
func (m *topModel) familySplitHint() string {
	if !m.familySplit {
		return "s split"
	}
	if m.familySplitModeFor(m.pageArea()) == familySplitNone {
		return "s split (needs more room)"
	}
	return "s combined"
}

// familyAvailable reports whether the provider sends the IP family split inside
// the direction block. A provider that predates it leaves Families nil, which
// keeps the page out of the strip.
func (m *topModel) familyAvailable() bool {
	return m.snap != nil && m.snap.Traffic != nil && m.snap.Traffic.Directions != nil &&
		m.snap.Traffic.Directions.Families != nil
}

// familyPalette is the pair of curve colours: the byte green of the other pages
// for IPv4, and the URnetwork blue for IPv6. A theme with neither colour nor
// attributes leaves both styles empty and the ASCII glyphs tell the series
// apart. The colourblind theme uses its accent for IPv6 so the pair stays
// distinguishable.
func familyPalette(th tui.Theme) (v4, v6 tui.Style) {
	v4, _ = remotePalette(th)
	if th.ASCII {
		return v4, tui.Style{}
	}
	if th.Name == "colorblind" {
		return v4, th.Accent
	}
	return v4, tui.Style{FG: tui.RGB(0x00, 0x99, 0xFF)}
}

// familyData is what the page draws: the IPv4 and IPv6 billable histories for
// upload and download, the time of the newest sample and its spacing. ok is
// false for a provider that predates the family block.
func (m *topModel) familyData() (v4Up, v6Up, v4Down, v6Down []float64, newest time.Time, interval time.Duration, ok bool) {
	if !m.familyAvailable() {
		return nil, nil, nil, nil, time.Time{}, 0, false
	}
	interval = time.Second
	if m.snap.Rate.HistoryIntervalSeconds > 0 {
		interval = time.Duration(m.snap.Rate.HistoryIntervalSeconds * float64(time.Second))
	}
	f := m.snap.Traffic.Directions.Families
	// Date the samples from the snapshot that carried them: while that snapshot
	// is retained its history ages out of the window, and the next snapshot
	// dates its samples afresh. A model handed a snapshot directly (the demo and
	// the golden fixtures) has no acceptance time and keeps the clock.
	// A provider that numbers its samples dates them on the sample clock, which
	// does not move a sample between snapshots. Without the index the arrival
	// second is the best date there is.
	newest = m.historyNewest(interval)
	return f.BillableTx.V4.HistoryBps, f.BillableTx.V6.HistoryBps,
		f.BillableRx.V4.HistoryBps, f.BillableRx.V6.HistoryBps,
		newest, interval, true
}

// familyShare is the whole-percentage split of two byte figures over the window.
// idle reports a window with no traffic at all, which has no share to state.
// The two percentages always sum to 100: IPv6 takes the remainder, so rounding
// cannot leave the pair at 99 or 101.
func familyShare(v4, v6 float64) (v4pct, v6pct int, idle bool) {
	total := v4 + v6
	if !(total > 0) {
		return 0, 0, true
	}
	pct := int(math.Round(v4 / total * 100))
	pct = min(max(pct, 0), 100)
	return pct, 100 - pct, false
}

// sumSeries adds the samples of a history, ignoring anything that is not a
// positive figure. The histories are per-second rates, so the sum is the bytes
// the window carried.
func sumSeries(vals []float64) float64 {
	var sum float64
	for _, v := range vals {
		if v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
			sum += v
		}
	}
	return sum
}

// familyShareText is the share bar's line: the two percentages, or "idle" with
// zeroes for a window that carried nothing.
func familyShareText(v4up, v6up, v4down, v6down []float64) string {
	return familyShareTextWindow(v4up, v6up, v4down, v6down, time.Time{}, time.Time{}, 0, 0)
}

// sumSeriesWindow adds the samples the chart still shows: those no older than
// the window before now.
func sumSeriesWindow(vals []float64, newest, now time.Time, interval, window time.Duration) float64 {
	if window <= 0 || interval <= 0 || newest.IsZero() || now.IsZero() {
		return sumSeries(vals)
	}
	start := now.Add(-window)
	var sum float64
	for i := len(vals) - 1; i >= 0; i-- {
		at := newest.Add(-time.Duration(len(vals)-1-i) * interval)
		if at.Before(start) {
			break
		}
		if v := vals[i]; v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
			sum += v
		}
	}
	return sum
}

// familyShareTextWindow states the split of the samples the chart actually
// shows, rather than the entire history the provider has accumulated.
func familyShareTextWindow(v4up, v6up, v4down, v6down []float64, newest, now time.Time, interval, window time.Duration) string {
	v4pct, v6pct, idle := familyShare(
		sumSeriesWindow(v4up, newest, now, interval, window)+sumSeriesWindow(v4down, newest, now, interval, window),
		sumSeriesWindow(v6up, newest, now, interval, window)+sumSeriesWindow(v6down, newest, now, interval, window))
	line := fmt.Sprintf("IPv4 %d%%  IPv6 %d%%", v4pct, v6pct)
	if idle {
		line += "  idle"
	}
	return line
}

// familyPageAvailable offers the IP family page when the provider reports the
// family block.
func (m *topModel) familyPageAvailable(tui.Rect) bool { return m.familyAvailable() }

// drawFamilyPage paints the IP family page.
func (m *topModel) drawFamilyPage(b *tui.Buffer, content tui.Rect) {
	th := m.theme
	box := tui.DrawBox(b.Sub(content), "IPv4 / IPv6", th.Frame, th.Border, th.Accent, th.ASCII)
	m.record("box:"+familyPageID, content)
	v4Up, v6Up, v4Down, v6Down, newest, interval, ok := m.familyData()
	if !ok {
		msg := "waiting for the provider"
		if m.conn == topDisconnected {
			msg = "no data: " + m.lastErr
		}
		box.Put(tui.Truncate(msg, box.Width(), th.ASCII), 0, 0, th.Dim)
		return
	}
	if len(v4Up) == 0 && len(v6Up) == 0 && len(v4Down) == 0 && len(v6Down) == 0 {
		// A new provider sends the block before its first sample.
		box.Put(tui.Truncate("waiting for the first IP family samples", box.Width(), th.ASCII), 0, 0, th.Dim)
		return
	}
	m.drawFamilyShare(box, v4Up, v6Up, v4Down, v6Down, newest, m.now(), interval, remoteDefaultWindow)
	if box.Height() <= familyShareBar {
		return
	}
	// The share bar keeps the first row; the chart draws in the rest of the box.
	height := box.Height() - familyShareBar
	// The last row counts clients' IPv6 dials, from a provider that reports them.
	if line := m.familyClientRow(height); line != "" {
		height--
		box.Put(tui.Truncate(line, box.Width(), th.ASCII), 0, box.Height()-1, th.Dim)
	}
	inner := box.Sub(tui.Rect{X: 0, Y: familyShareBar, W: box.Width(), H: height})
	if inner.Height() <= 0 {
		return
	}
	if m.familyScales == nil {
		m.familyScales = map[string]*remoteScale{}
	}
	if m.familySplit {
		if mode := familySplitLayout(inner.Width(), inner.Height()); mode != familySplitNone {
			m.drawFamilySplit(inner, mode, v4Up, v6Up, v4Down, v6Down, newest, interval)
			return
		}
	}
	v4Style, v6Style := familyPalette(th)
	upGroup, downGroup := directionGroups(familyPageID)
	chart := remoteChart{
		Up: []remoteSeries{
			{Label: "IPv4", Style: v4Style, Glyph: '#', OverlapGlyph: '*', Group: upGroup, Values: v4Up},
			{Label: "IPv6", Style: v6Style, Glyph: '+', OverlapGlyph: '*', Group: upGroup, Values: v6Up},
		},
		Down: []remoteSeries{
			{Label: "IPv4", Style: v4Style, Glyph: '#', OverlapGlyph: '*', Group: downGroup, Values: v4Down},
			{Label: "IPv6", Style: v6Style, Glyph: '+', OverlapGlyph: '*', Group: downGroup, Values: v6Down},
		},
		Now:      m.now(),
		Newest:   newest,
		Interval: interval,
		Window:   remoteDefaultWindow,
		Scales:   m.familyScales,
		ASCII:    th.ASCII,
		Dim:      th.Dim,
		Text:     th.Accent,
	}
	drawRemoteChart(inner, chart)
}

// drawFamilySplit paints IPv4 and IPv6 on separate charts, each with its own
// title row and its own scale keys so a small IPv6 flow is not flattened by a
// large IPv4 one.
func (m *topModel) drawFamilySplit(inner *tui.Buffer, mode familySplitMode, v4Up, v6Up, v4Down, v6Down []float64, newest time.Time, interval time.Duration) {
	th := m.theme
	v4Style, v6Style := familyPalette(th)
	now := m.now()
	v4Chart := remoteChart{
		Up:       []remoteSeries{{Label: "IPv4", Style: v4Style, Glyph: '#', OverlapGlyph: '*', Group: familyPageID + ":v4:up", Values: v4Up}},
		Down:     []remoteSeries{{Label: "IPv4", Style: v4Style, Glyph: '#', OverlapGlyph: '*', Group: familyPageID + ":v4:down", Values: v4Down}},
		Now:      now,
		Newest:   newest,
		Interval: interval,
		Window:   remoteDefaultWindow,
		Scales:   m.familyScales,
		ASCII:    th.ASCII,
		Dim:      th.Dim,
		Text:     th.Accent,
	}
	v6Chart := remoteChart{
		Up:       []remoteSeries{{Label: "IPv6", Style: v6Style, Glyph: '+', OverlapGlyph: '*', Group: familyPageID + ":v6:up", Values: v6Up}},
		Down:     []remoteSeries{{Label: "IPv6", Style: v6Style, Glyph: '+', OverlapGlyph: '*', Group: familyPageID + ":v6:down", Values: v6Down}},
		Now:      now,
		Newest:   newest,
		Interval: interval,
		Window:   remoteDefaultWindow,
		Scales:   m.familyScales,
		ASCII:    th.ASCII,
		Dim:      th.Dim,
		Text:     th.Accent,
	}
	if mode == familySplitStacked {
		topH := inner.Height() / 2
		botH := inner.Height() - topH
		drawFamilyPane(inner.Sub(tui.Rect{X: 0, Y: 0, W: inner.Width(), H: topH}), "IPv4", v4Style, v4Chart)
		drawFamilyPane(inner.Sub(tui.Rect{X: 0, Y: topH, W: inner.Width(), H: botH}), "IPv6", v6Style, v6Chart)
		return
	}
	leftW := (inner.Width() - familySplitSideGap) / 2
	rightW := inner.Width() - leftW - familySplitSideGap
	sep := '│'
	if th.ASCII {
		sep = '|'
	}
	for y := 0; y < inner.Height(); y++ {
		inner.Set(leftW, y, tui.Cell{Rune: sep, Style: th.Dim})
	}
	drawFamilyPane(inner.Sub(tui.Rect{X: 0, Y: 0, W: leftW, H: inner.Height()}), "IPv4", v4Style, v4Chart)
	drawFamilyPane(inner.Sub(tui.Rect{X: leftW + familySplitSideGap, Y: 0, W: rightW, H: inner.Height()}), "IPv6", v6Style, v6Chart)
}

// drawFamilyPane draws one family's title row and chart inside pane.
func drawFamilyPane(pane *tui.Buffer, title string, style tui.Style, chart remoteChart) {
	if pane.Width() <= 0 || pane.Height() <= 0 {
		return
	}
	pane.Put(tui.Truncate(title, pane.Width(), chart.ASCII), 0, 0, style)
	if pane.Height() <= familySplitTitleRows {
		return
	}
	drawRemoteChart(pane.Sub(tui.Rect{X: 0, Y: familySplitTitleRows, W: pane.Width(), H: pane.Height() - familySplitTitleRows}), chart)
}

// drawFamilyShare paints the window share bar in the box's first row, each
// figure in its series colour so it reads against the curves below.
func (m *topModel) drawFamilyShare(box *tui.Buffer, v4up, v6up, v4down, v6down []float64, newest, now time.Time, interval, window time.Duration) {
	th := m.theme
	v4Style, v6Style := familyPalette(th)
	v4pct, v6pct, idle := familyShare(
		sumSeriesWindow(v4up, newest, now, interval, window)+sumSeriesWindow(v4down, newest, now, interval, window),
		sumSeriesWindow(v6up, newest, now, interval, window)+sumSeriesWindow(v6down, newest, now, interval, window))
	row := 0
	x := box.Put(tui.Truncate("IPv4", box.Width(), th.ASCII), 0, row, v4Style)
	x = box.Put(fmt.Sprintf(" %d%%", v4pct), x, row, v4Style)
	x += 2
	x = box.Put(tui.Truncate("IPv6", max(box.Width()-x, 0), th.ASCII), x, row, v6Style)
	x = box.Put(fmt.Sprintf(" %d%%", v6pct), x, row, v6Style)
	if idle {
		box.Put(tui.Truncate("  idle", max(box.Width()-x, 0), th.ASCII), x, row, th.Dim)
	}
}

// familyClientMinChart is the chart height kept before the count line is drawn.
const familyClientMinChart = 6

// familyClientLine is the clients' IPv6 dial counts, or "" when the provider
// does not report them.
func (m *topModel) familyClientLine() string {
	if m.snap == nil || m.snap.Proxies.IPv6 == nil || m.snap.Proxies.IPv6.Client == nil {
		return ""
	}
	c := m.snap.Proxies.IPv6.Client
	return fmt.Sprintf("IPv6 via proxies: %s, %d ok, %d failed, %d rescued | direct: %s",
		tui.Bytes(float64(c.Bytes)), c.OK, c.Failed, c.Rescued, tui.Bytes(float64(c.DirectBytes)))
}
