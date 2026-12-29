package urnettools

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// top_blend.go implements the "blend" style (Scoreboard layout with
// Stacks-style two-colour graphs) for page 1 (Overview) and pages 4, 5, 6
// (Traffic, Billable, Total).

const (
	blendWideMinWidth    = 120
	blendRibbonRows      = 2
	blendSummaryCardRows = 5
	blendStatsWindowSec  = 180
)

// blendUnitScale returns the rate divisor and label matching tui.DecimalUnits.
func blendUnitScale() (divisor float64, unit string) {
	if tui.DecimalUnits() {
		return 1_000_000, "MB/s"
	}
	return 1024 * 1024, "MiB/s"
}

// blendFormatRate formats bytes/sec in MiB/s (or MB/s) with 3 significant
// figures for the big Scoreboard numerals (e.g. "21.4", "1.28", "0.00").
func blendFormatRate(bps float64) string {
	div, _ := blendUnitScale()
	v := max(bps, 0) / div
	switch {
	case v >= 100:
		return fmt.Sprintf("%.0f", v)
	case v >= 10:
		return fmt.Sprintf("%.1f", v)
	default:
		return fmt.Sprintf("%.2f", v)
	}
}

// blendFormatSplit formats one side of the live v4 / v6 pair.
func blendFormatSplit(bps float64) string {
	div, _ := blendUnitScale()
	v := max(bps, 0) / div
	if v >= 100 {
		return fmt.Sprintf("%.1f", v)
	}
	return fmt.Sprintf("%.2f", v)
}

// hasBlendV6Data reports whether the provider snapshot carries IPv6 family
// counters. A nil Families block (and nil live v6 counters) triggers the clean
// combined-rate fallback.
func (m *topModel) hasBlendV6Data() bool {
	if m.snap != nil && m.snap.Traffic != nil && m.snap.Traffic.Directions != nil && m.snap.Traffic.Directions.Families != nil {
		return true
	}
	return m.liveFamilyBytes.ok
}

// blendSeriesSet builds the directional series for the Scoreboard:
// [0] ↑ TOTAL, [1] ↓ TOTAL, [2] ↑ BILLABLE, [3] ↓ BILLABLE. Snapshots without
// per-direction blocks return two explicitly combined series instead:
// [0] COMBINED TOTAL, [1] COMBINED BILLABLE.
func (m *topModel) blendSeriesSet() (series []blendSeriesData, hasV6 bool) {
	if m.snap == nil {
		return nil, false
	}
	interval := 1.0
	if m.snap.Rate.HistoryIntervalSeconds > 0 {
		interval = m.snap.Rate.HistoryIntervalSeconds
	}
	intervalDur := time.Duration(interval * float64(time.Second))
	hasV6 = m.hasBlendV6Data()

	if m.snap.Traffic != nil && m.snap.Traffic.Directions != nil {
		upSym, downSym := "↑", "↓"
		if m.theme.ASCII {
			upSym, downSym = "^", "v"
		}
		series = make([]blendSeriesData, 4)
		series[0].label = upSym + " TOTAL"
		series[1].label = downSym + " TOTAL"
		series[2].label = upSym + " BILLABLE"
		series[3].label = downSym + " BILLABLE"
		d := m.snap.Traffic.Directions
		f := d.Families
		fill := func(dst *blendSeriesData, dir SnapshotTrafficDirection, fam *SnapshotFamilySplit) {
			dst.intervalSec = interval
			dst.histNewest = m.historyNewest(intervalDur)
			dst.hasV6 = hasV6 && fam != nil
			dst.nowTotal = max(dir.NowBps, 0)
			dst.histTotal = dir.HistoryBps
			if dst.hasV6 {
				dst.nowV4 = max(fam.V4.NowBps, 0)
				dst.nowV6 = max(fam.V6.NowBps, 0)
				dst.histV4 = fam.V4.HistoryBps
				dst.histV6 = fam.V6.HistoryBps
				if dst.nowV4+dst.nowV6 > dst.nowTotal {
					dst.nowTotal = dst.nowV4 + dst.nowV6
				}
			}
			computeBlendStats(dst, blendStatsWindowSec, m.now())
		}
		if f != nil {
			fill(&series[0], d.TotalTx, &f.TotalTx)
			fill(&series[1], d.TotalRx, &f.TotalRx)
			fill(&series[2], d.BillableTx, &f.BillableTx)
			fill(&series[3], d.BillableRx, &f.BillableRx)
		} else {
			fill(&series[0], d.TotalTx, nil)
			fill(&series[1], d.TotalRx, nil)
			fill(&series[2], d.BillableTx, nil)
			fill(&series[3], d.BillableRx, nil)
		}
		return series, hasV6 && f != nil
	}

	// Fallback for snapshots without per-direction blocks: render combined
	// total and billable series, never putting combined traffic in a
	// directional download series.
	rates := m.rates()
	newest := m.historyNewest(intervalDur)
	total := blendSeriesData{
		label:       "COMBINED TOTAL",
		intervalSec: interval,
		histNewest:  newest,
		nowTotal:    rates.total,
	}
	if m.snap.Traffic != nil {
		total.histTotal = m.snap.Traffic.TotalHistoryBps
	}
	billable := blendSeriesData{
		label:       "COMBINED BILLABLE",
		intervalSec: interval,
		histNewest:  newest,
		nowTotal:    rates.billable,
		histTotal:   m.history(),
	}
	series = []blendSeriesData{total, billable}
	for i := range series {
		computeBlendStats(&series[i], blendStatsWindowSec, m.now())
	}
	return series, false
}

// blendTrafficAvailable reports whether the blend Traffic page has directional
// or combined history to draw, including snapshots whose Rate.HistoryBps is
// empty but whose Traffic.Directions histories are present.
func (m *topModel) blendTrafficAvailable() bool {
	series, _ := m.blendSeriesSet()
	for _, s := range series {
		if len(s.histTotal) > 0 {
			return true
		}
	}
	return false
}

// drawBlendLegendBar paints the 1-row legend bar at the top of pages 1, 4, 5, 6.
func (m *topModel) drawBlendLegendBar(b *tui.Buffer, hasV6 bool, windowSec int) {
	th := m.theme
	v4Style, v6Style, _, _ := blendPalette(th)
	_, unit := blendUnitScale()
	swatch := "█"
	if th.ASCII {
		swatch = "#"
	}

	x := 1
	x = b.Put(unit+"  ", x, 0, th.Accent)
	if hasV6 {
		x = b.Put(swatch, x, 0, v4Style)
		x = b.Put(" IPv4  ", x, 0, v4Style)
		x = b.Put(swatch, x, 0, v6Style)
		x = b.Put(" IPv6  ", x, 0, v6Style)
		x = b.Put("style: "+m.styleName(), x, 0, th.Dim)
	} else {
		x = b.Put("no IPv6 counters / combined rates only", x, 0, th.Dim)
		x = b.Put("  style: "+m.styleName(), x, 0, th.Dim)
	}

	var right string
	if b.Width() >= blendWideMinWidth {
		right = fmt.Sprintf("each graph scaled to its own 3m peak  /  %s refresh ", topIntervalText(m.interval))
	} else {
		right = fmt.Sprintf("%ds view  3m peaks ", windowSec)
	}
	rx := b.Width() - tui.StringWidth(right)
	if rx >= x+2 {
		b.Put(right, rx, 0, th.Dim)
	}
}

// drawBlendDashboard paints Page 1 (Overview) in the blend Scoreboard style.
func (m *topModel) drawBlendDashboard(b *tui.Buffer, content tui.Rect) {
	if content.Empty() {
		return
	}
	series, hasV6 := m.blendSeriesSet()
	wide := content.W >= blendWideMinWidth
	windowSec := 36
	if wide {
		windowSec = 44
	}

	// Vertical bands: legend (1) + main cards (flex) + optional remote chart +
	// optional summary strip + 2-line Extender ribbon.
	legendR := tui.Rect{X: content.X, Y: content.Y, W: content.W, H: 1}
	m.drawBlendLegendBar(b.Sub(legendR), hasV6, windowSec)

	rem := tui.Rect{X: content.X, Y: content.Y + 1, W: content.W, H: max(0, content.H-1)}
	if rem.H <= 0 {
		return
	}

	// Reserve the 2-line Extender ribbon at the bottom whenever height allows.
	var ribbonR tui.Rect
	if rem.H >= blendRibbonRows+4 {
		ribbonR = tui.Rect{X: rem.X, Y: rem.Y + rem.H - blendRibbonRows, W: rem.W, H: blendRibbonRows}
		rem.H -= blendRibbonRows
	}

	// Optional R Traffic chart toggle band.
	var remoteR tui.Rect
	if m.remote && rem.H >= 12 {
		rh := max(6, rem.H/3)
		remoteR = tui.Rect{X: rem.X, Y: rem.Y + rem.H - rh, W: rem.W, H: rh}
		rem.H -= rh
	}

	// On wide and tall terminals, show the 4 compact summary cards below the
	// 4 Scoreboard cards (matching p1-stack.png).
	var summaryR tui.Rect
	if wide && rem.H >= blendSummaryCardRows+14 {
		summaryR = tui.Rect{X: rem.X, Y: rem.Y + rem.H - blendSummaryCardRows, W: rem.W, H: blendSummaryCardRows}
		rem.H -= blendSummaryCardRows
	}

	if len(series) > 0 && wide {
		tracks := make([]tui.Track, len(series))
		for i := range tracks {
			tracks[i] = tui.Flex(1)
		}
		cols := tui.SplitCols(rem, tracks...)
		for i := range series {
			m.drawBlendCard(b.Sub(cols[i]), series[i], windowSec, true)
		}
	} else if len(series) == 4 {
		rows := tui.SplitRows(rem, tui.Flex(1), tui.Flex(1))
		topCols := tui.SplitCols(rows[0], tui.Flex(1), tui.Flex(1))
		botCols := tui.SplitCols(rows[1], tui.Flex(1), tui.Flex(1))
		m.drawBlendCard(b.Sub(topCols[0]), series[0], windowSec, false)
		m.drawBlendCard(b.Sub(topCols[1]), series[1], windowSec, false)
		m.drawBlendCard(b.Sub(botCols[0]), series[2], windowSec, false)
		m.drawBlendCard(b.Sub(botCols[1]), series[3], windowSec, false)
	} else if len(series) == 2 {
		rows := tui.SplitRows(rem, tui.Flex(1), tui.Flex(1))
		for i := range series {
			m.drawBlendCard(b.Sub(rows[i]), series[i], windowSec, false)
		}
	}

	if !summaryR.Empty() {
		m.drawBlendSummaryStrip(b.Sub(summaryR))
	}
	if !remoteR.Empty() {
		th := m.theme
		rbox := tui.DrawBox(b.Sub(remoteR), "Traffic", th.Frame, th.Border, th.Accent, th.ASCII)
		m.recordBox("remote", remoteR)
		m.drawRemote(rbox)
	}
	if !ribbonR.Empty() {
		m.drawBlendExtenderRibbon(b.Sub(ribbonR), ribbonR)
	}
}

// drawBlendCard draws one Scoreboard card (rate numeral, live v4/v6 pair,
// peak, stacked two-colour graph + thin v6 strip, and time axis).
func (m *topModel) drawBlendCard(b *tui.Buffer, s blendSeriesData, windowSec int, wide bool) {
	th := m.theme
	v4Style, v6Style, fallbackStyle, numStyle := blendPalette(th)
	in := tui.DrawBox(b, "", th.Frame, th.Border, th.Border, th.ASCII)
	w, h := in.Width(), in.Height()
	if w < 6 || h < 3 {
		return
	}

	rateText := blendFormatRate(s.nowTotal)
	peakText := "peak " + blendFormatRate(s.peak)

	if wide {
		// Wide card: centered title, big 5-row numeral, centered v4/v6 split,
		// optional percentage share, peak line, stacked graph + thin v6 strip,
		// and time axis at the bottom.
		y := 0
		titleX := max(0, (w-tui.StringWidth(s.label))/2)
		in.Put(tui.Truncate(s.label, w, th.ASCII), titleX, y, th.Accent)
		y++

		tallDigits := h >= 15 && bigNumberWidth(rateText, true) <= w
		if h >= 13 {
			numW := bigNumberWidth(rateText, tallDigits)
			numX := max(0, (w-numW)/2)
			y += drawBigNumber(in, numX, y, rateText, tallDigits, numStyle, th.ASCII)
		} else {
			numX := max(0, (w-tui.StringWidth(rateText))/2)
			in.Put(rateText, numX, y, numStyle)
			y++
		}

		if y < h {
			if s.hasV6 {
				v4Part := "v4 " + blendFormatSplit(s.nowV4)
				v6Part := "v6 " + blendFormatSplit(s.nowV6)
				totalW := tui.StringWidth(v4Part + " / " + v6Part)
				sx := max(0, (w-totalW)/2)
				sx = in.Put(v4Part, sx, y, v4Style)
				sx = in.Put(" / ", sx, y, th.Dim)
				in.Put(v6Part, sx, y, v6Style)
			} else {
				lbl := "combined rate"
				in.Put(lbl, max(0, (w-tui.StringWidth(lbl))/2), y, th.Dim)
			}
			y++
		}

		if s.hasV6 && y+5 < h {
			p4, p6, _ := familyShare(s.nowV4, s.nowV6)
			share := fmt.Sprintf("IPv4 %d%%   IPv6 %d%%", p4, p6)
			in.Put(tui.Truncate(share, w, th.ASCII), max(0, (w-tui.StringWidth(share))/2), y, th.Dim)
			y++
		}

		if y+3 < h {
			pLine := "PEAK  " + blendFormatRate(s.peak)
			in.Put(tui.Truncate(pLine, w, th.ASCII), max(0, (w-tui.StringWidth(pLine))/2), y, th.Dim)
			y++
		}

		axisY := h - 1
		graphH := axisY - y
		if graphH >= 1 {
			bTot, bV4, bV6 := bucketBlendSeries(s.histTotal, s.histV4, s.histV6, s.hasV6, w, s.histNewest, m.now(), s.intervalSec, float64(windowSec))
			drawBlendStackedGraph(in.Sub(tui.Rect{Y: y, W: w, H: graphH}), bTot, bV4, bV6, s.hasV6, s.peak, v4Style, v6Style, fallbackStyle, th.ASCII)
		}
		if axisY >= y {
			leftLbl := fmt.Sprintf("%ds", windowSec)
			in.Put(leftLbl, 0, axisY, th.Dim)
			if s.hasV6 && w >= 18 {
				mid := "v6 strip"
				in.Put(mid, (w-len(mid))/2, axisY, v6Style)
			}
			in.Put("now", max(0, w-3), axisY, th.Dim)
		}
		return
	}

	// Compact card (80-col 2x2 grid):
	// Row 0: "↑ TOTAL           peak 38.6"
	in.Put(s.label, 0, 0, th.Accent)
	px := max(tui.StringWidth(s.label)+1, w-tui.StringWidth(peakText))
	if px < w {
		in.Put(tui.Truncate(peakText, w-px, th.ASCII), px, 0, th.Dim)
	}

	y := 1
	// Big 3-row numeral on left + live v4/v6 pair beside it when width allows.
	numW := bigNumberWidth(rateText, false)
	usedRows := 1
	if h >= 6 && numW <= w {
		usedRows = drawBigNumber(in, 0, y, rateText, false, numStyle, th.ASCII)
	} else {
		in.Put(rateText, 0, y, numStyle)
	}

	if s.hasV6 {
		v4Part := "v4 " + blendFormatSplit(s.nowV4)
		v6Part := "v6 " + blendFormatSplit(s.nowV6)
		pairW := tui.StringWidth(v4Part + " / " + v6Part)
		if usedRows >= 3 && numW+2+pairW <= w {
			sx := numW + 2
			sy := y + 1
			sx = in.Put(v4Part, sx, sy, v4Style)
			sx = in.Put(" / ", sx, sy, th.Dim)
			in.Put(v6Part, sx, sy, v6Style)
			y += usedRows
		} else {
			y += usedRows
			if y < h {
				sx := in.Put(v4Part, 0, y, v4Style)
				sx = in.Put(" / ", sx, y, th.Dim)
				in.Put(v6Part, sx, y, v6Style)
				y++
			}
		}
	} else {
		if usedRows >= 3 && numW+2+len("combined") <= w {
			in.Put("combined", numW+2, y+1, th.Dim)
			y += usedRows
		} else {
			y += usedRows
			if y < h {
				in.Put("combined rate", 0, y, th.Dim)
				y++
			}
		}
	}

	graphH := h - y
	if graphH >= 1 {
		bTot, bV4, bV6 := bucketBlendSeries(s.histTotal, s.histV4, s.histV6, s.hasV6, w, s.histNewest, m.now(), s.intervalSec, float64(windowSec))
		drawBlendStackedGraph(in.Sub(tui.Rect{Y: y, W: w, H: graphH}), bTot, bV4, bV6, s.hasV6, s.peak, v4Style, v6Style, fallbackStyle, th.ASCII)
	}
}

// drawBlendSummaryStrip draws the 4 compact summary boxes (PROXIES, SESSIONS,
// RESOURCES, BYTES) under the Scoreboard cards on wide/tall screens.
func (m *topModel) drawBlendSummaryStrip(b *tui.Buffer) {
	th := m.theme
	cols := tui.SplitCols(b.Rect(), tui.Flex(1), tui.Flex(1), tui.Flex(1), tui.Flex(1))
	kvRight := func(in *tui.Buffer, y int, k, v string, vs tui.Style) {
		if y >= in.Height() {
			return
		}
		in.Put(k, 0, y, th.Dim)
		vx := max(tui.StringWidth(k)+1, in.Width()-tui.StringWidth(v))
		in.Put(tui.Truncate(v, max(0, in.Width()-vx), th.ASCII), vx, y, vs)
	}

	// 1. PROXIES
	pBox := tui.DrawBox(b.Sub(cols[0]), "PROXIES", th.Frame, th.Border, th.Dim, th.ASCII)
	if m.snap != nil {
		p := m.snap.Proxies
		tot := p.Up + p.Degraded + p.Connecting + p.Dead + p.Held
		kvRight(pBox, 0, "Connected", fmt.Sprintf("%d / %d", p.Up, tot), th.OK)
		kvRight(pBox, 1, "Dropped", strconv.Itoa(p.Degraded), th.Warn)
		kvRight(pBox, 2, "Connecting", strconv.Itoa(p.Connecting), tui.Style{})
	} else {
		pBox.Put("no data", 0, 0, th.Dim)
	}

	// 2. SESSIONS
	sBox := tui.DrawBox(b.Sub(cols[1]), "SESSIONS", th.Frame, th.Border, th.Dim, th.ASCII)
	if m.snap != nil {
		s := m.snap
		kvRight(sBox, 0, "Clients", strconv.Itoa(s.Clients), tui.Style{})
		kvRight(sBox, 1, "PQE", strconv.Itoa(s.Sessions.PQE), tui.Style{})
		kvRight(sBox, 2, "Classic", strconv.Itoa(classicalSessions(s.Clients, s.Sessions.PQE, s.Sessions.Classical)), tui.Style{})
	} else {
		sBox.Put("no data", 0, 0, th.Dim)
	}

	// 3. RESOURCES
	rBox := tui.DrawBox(b.Sub(cols[2]), "RESOURCES", th.Frame, th.Border, th.Dim, th.ASCII)
	if m.snap != nil {
		r := m.snap.Resources
		heapStr := tui.Bytes(float64(r.HeapInuseBytes))
		if r.MemLimitBytes != nil && *r.MemLimitBytes > 0 {
			heapStr = topBytesPair(float64(r.HeapInuseBytes), float64(*r.MemLimitBytes))
		}
		kvRight(rBox, 0, "Heap", heapStr, tui.Style{})
		if r.RSSBytes != nil {
			kvRight(rBox, 1, "RSS", tui.Bytes(float64(*r.RSSBytes)), tui.Style{})
		}
		if r.OpenFDs != nil {
			fdStr := strconv.Itoa(*r.OpenFDs)
			if r.FDLimit != nil && *r.FDLimit > 0 {
				fdStr = fmt.Sprintf("%d / %d", *r.OpenFDs, *r.FDLimit)
			}
			kvRight(rBox, 2, "File descriptors", fdStr, tui.Style{})
		}
	} else {
		rBox.Put("no data", 0, 0, th.Dim)
	}

	// 4. BYTES
	bBox := tui.DrawBox(b.Sub(cols[3]), "BYTES", th.Frame, th.Border, th.Dim, th.ASCII)
	if m.snap != nil && m.snap.Traffic != nil {
		tr := m.snap.Traffic
		label := "Session"
		if tr.DirectSession == nil {
			label = "Counter"
		}
		kvRight(bBox, 0, label, tui.Bytes(float64(tr.TotalBytes)), tui.Style{})
		kvRight(bBox, 1, "Billable", tui.Bytes(float64(tr.BillableBytes)), tui.Style{})
		lt := "-"
		if tr.LifetimeBillableBytes != nil {
			lt = tui.Bytes(float64(*tr.LifetimeBillableBytes))
		}
		kvRight(bBox, 2, "Lifetime billed", lt, tui.Style{})
	} else {
		bBox.Put("no data", 0, 0, th.Dim)
	}
}

// drawBlendExtenderRibbon draws the 2-line Extender ribbon at the bottom of
// Page 1, showing role state, clients, served counts, DOWN/family warnings,
// and a compact per-carrier IPv4/IPv6 split.
func (m *topModel) drawBlendExtenderRibbon(b *tui.Buffer, absRect tui.Rect) {
	th := m.theme
	v4Style, v6Style, _, _ := blendPalette(th)
	m.record("footer:extender", absRect)

	w := b.Width()
	if w <= 0 || b.Height() < 2 {
		return
	}
	r := m.extender
	if r.Source != SourceControlSocket {
		b.Put(tui.Truncate(" X EXTENDER  not reported (press X for details)", w, th.ASCII), 0, 0, th.Dim)
		return
	}

	// Line 1: X EXTENDER <state> <clients> <served> <warnings>
	x := 1
	x = b.Put("X EXTENDER  ", x, 0, th.Accent)
	if !r.Running {
		x = b.Put("OFF", x, 0, th.Warn)
		if r.Served.Lifetime > 0 {
			b.Put(tui.Truncate("  served "+extenderServedText(r.Served), max(0, w-x), th.ASCII), x, 0, th.Dim)
		}
		b.Put(tui.Truncate(" turn on: urnet-tools extender on", w, th.ASCII), 0, 1, th.Dim)
		return
	}

	state, stateLvl := strings.ReplaceAll(r.RoleState, "_", " "), topGood
	if r.RoleState == "tcp_unavailable" {
		state, stateLvl = "tcp 443 blocked", topBad
	} else if r.RoleState == "unavailable" || r.RoleState == "error" {
		stateLvl = topBad
	} else if r.RoleState == "starting" {
		stateLvl = topInfo
	}
	x = b.Put(state+" ", x, 0, m.style(stateLvl))
	x = b.Put(fmt.Sprintf("%d clients  ", r.LiveClients), x, 0, tui.Style{})
	last24h := extenderServedWindowText(r.Served.Last24h, r.Served.WindowsUnavailable)
	last7d := extenderServedWindowText(r.Served.Last7d, r.Served.WindowsUnavailable)
	if w >= 100 {
		x = b.Put(fmt.Sprintf("%s / 24h   %s / 7d   %d / all  ", last24h, last7d, r.Served.Lifetime), x, 0, th.Dim)
	} else {
		x = b.Put(fmt.Sprintf("%s/24h %s/7d %d/all ", last24h, last7d, r.Served.Lifetime), x, 0, th.Dim)
	}

	// Surface DOWN ports and non-active families on line 1.
	for _, port := range r.Ports {
		if !port.Disabled && !port.Up {
			if _, info := extenderPortReasonText(port.Reason); info {
				continue
			}
			lvl := topWarn
			if strings.HasPrefix(port.Name, "tcp") {
				lvl = topBad
			}
			warnTxt := strings.ToUpper(port.Name) + " DOWN  "
			if x+tui.StringWidth(warnTxt) <= w {
				x = b.Put(warnTxt, x, 0, m.style(lvl))
			}
		}
	}
	for _, f := range r.Families {
		if f.State != "activated" {
			fName := strings.ToLower(extenderFamilyName(f.IpVersion))
			fTxt := fName + " " + f.State + "  "
			if f.State == "" || f.State == "not_active" {
				fTxt = fName + " not active  "
			}
			if x+tui.StringWidth(fTxt) <= w {
				b.Put(fTxt, x, 0, th.Warn)
				x += tui.StringWidth(fTxt)
			}
		}
	}

	downSym, upSym := "↓", "↑"
	if th.ASCII {
		downSym, upSym = "v", "^"
	}
	if w >= blendWideMinWidth {
		hint := downSym + " in  " + upSym + " out  since start "
		if hx := w - tui.StringWidth(hint); hx >= x+1 {
			b.Put(hint, hx, 0, th.Dim)
		}
	}

	// Line 2: compact per-carrier ingress/egress + IPv4/IPv6 split.
	var carriers []ExtenderCarrierBytes
	var sumV4, sumV6 uint64
	hasFamilyBytes := false
	for _, c := range r.CarrierBytes {
		if c.IngressBytes == 0 && c.EgressBytes == 0 && c.LiveConns == 0 {
			continue
		}
		carriers = append(carriers, c)
		cv4 := c.IngressBytesV4 + c.EgressBytesV4
		cv6 := c.IngressBytesV6 + c.EgressBytesV6
		if cv4 > 0 || cv6 > 0 || c.LiveConnsV4 > 0 || c.LiveConnsV6 > 0 {
			hasFamilyBytes = true
		}
		sumV4 += cv4
		sumV6 += cv6
	}

	x2 := 1
	if len(carriers) == 0 {
		// No relayed bytes yet: show port status summary on line 2.
		for _, port := range r.Ports {
			st := "bound"
			stStyle := th.OK
			if port.Disabled {
				st, stStyle = "off", th.Dim
			} else if !port.Up {
				st, stStyle = "DOWN", th.Warn
				if strings.HasPrefix(port.Name, "tcp") {
					stStyle = th.Bad
				}
			}
			seg := port.Name + " " + st + "  "
			if x2+tui.StringWidth(seg) > w {
				break
			}
			x2 = b.Put(port.Name+" ", x2, 1, th.Dim)
			x2 = b.Put(st+"  ", x2, 1, stStyle)
		}
		return
	}

	shortBytes := func(v uint64) string {
		return strings.ReplaceAll(strings.ReplaceAll(tui.Bytes(float64(v)), "iB", ""), " ", "")
	}
	perCarrierSplit := w >= blendWideMinWidth
	for _, c := range carriers {
		name := strings.ReplaceAll(c.Carrier, "-", "")
		totals := fmt.Sprintf("%s %s%s %s%s", name, downSym, shortBytes(c.IngressBytes), upSym, shortBytes(c.EgressBytes))
		if x2+tui.StringWidth(totals) > w {
			break
		}
		x2 = b.Put(totals, x2, 1, tui.Style{})
		if perCarrierSplit {
			cv4 := float64(c.IngressBytesV4 + c.EgressBytesV4)
			cv6 := float64(c.IngressBytesV6 + c.EgressBytesV6)
			if cv4+cv6 > 0 {
				p4, p6, _ := familyShare(cv4, cv6)
				v4Txt := fmt.Sprintf(" v4 %d%%", p4)
				v6Txt := fmt.Sprintf(" v6 %d%%", p6)
				if x2+tui.StringWidth(v4Txt+v6Txt) <= w {
					x2 = b.Put(v4Txt, x2, 1, v4Style)
					x2 = b.Put(v6Txt, x2, 1, v6Style)
				}
			}
		}
		x2 += 2
	}

	// On narrow screens (80 cols), place the combined v4/v6 share at the right.
	if !perCarrierSplit && hasFamilyBytes && sumV4+sumV6 > 0 {
		p4, p6, _ := familyShare(float64(sumV4), float64(sumV6))
		v4Txt := fmt.Sprintf("v4 %d%% ", p4)
		v6Txt := fmt.Sprintf("v6 %d%% ", p6)
		sw := tui.StringWidth(v4Txt + v6Txt)
		if sx := w - sw; sx >= x2 {
			sx = b.Put(v4Txt, sx, 1, v4Style)
			b.Put(v6Txt, sx, 1, v6Style)
		}
	}
}

// drawBlendTrafficPage paints Page 4 (Traffic) in the blend style:
// 4 horizontal 3-minute stacked bands (↑ TOTAL, ↓ TOTAL, ↑ BILLABLE, ↓ BILLABLE).
func (m *topModel) drawBlendTrafficPage(b *tui.Buffer, content tui.Rect) {
	if content.Empty() {
		return
	}
	series, hasV6 := m.blendSeriesSet()
	legendR := tui.Rect{X: content.X, Y: content.Y, W: content.W, H: 1}
	m.drawBlendLegendBar(b.Sub(legendR), hasV6, blendStatsWindowSec)

	rem := tui.Rect{X: content.X, Y: content.Y + 1, W: content.W, H: max(0, content.H-1)}
	if rem.H <= 0 {
		return
	}
	tracks := make([]tui.Track, len(series))
	for i := range tracks {
		tracks[i] = tui.Flex(1)
	}
	rows := tui.SplitRows(rem, tracks...)
	for i := range series {
		m.drawBlendBand(b.Sub(rows[i]), series[i], false)
	}
}

// drawBlendDirectionPage paints Page 5 (Billable) or Page 6 (Total) in the
// blend style: 2 tall horizontal 3-minute stacked bands (↑ and ↓).
func (m *topModel) drawBlendDirectionPage(b *tui.Buffer, content tui.Rect, billable bool) {
	if content.Empty() {
		return
	}
	series, hasV6 := m.blendSeriesSet()
	legendR := tui.Rect{X: content.X, Y: content.Y, W: content.W, H: 1}
	m.drawBlendLegendBar(b.Sub(legendR), hasV6, blendStatsWindowSec)

	rem := tui.Rect{X: content.X, Y: content.Y + 1, W: content.W, H: max(0, content.H-1)}
	if rem.H <= 0 {
		return
	}
	if len(series) == 4 {
		rows := tui.SplitRows(rem, tui.Flex(1), tui.Flex(1))
		if billable {
			m.drawBlendBand(b.Sub(rows[0]), series[2], true)
			m.drawBlendBand(b.Sub(rows[1]), series[3], true)
		} else {
			m.drawBlendBand(b.Sub(rows[0]), series[0], true)
			m.drawBlendBand(b.Sub(rows[1]), series[1], true)
		}
		return
	}
	idx := 0
	if billable {
		idx = 1
	}
	if idx < len(series) {
		m.drawBlendBand(b.Sub(rem), series[idx], true)
	}
}

// drawBlendBand draws one horizontal 3-minute stacked band for Pages 4, 5, 6.
func (m *topModel) drawBlendBand(b *tui.Buffer, s blendSeriesData, detail bool) {
	th := m.theme
	v4Style, v6Style, fallbackStyle, numStyle := blendPalette(th)
	in := tui.DrawBox(b, "", th.Frame, th.Border, th.Border, th.ASCII)
	w, h := in.Width(), in.Height()
	if w < 20 || h < 1 {
		return
	}
	if h < 3 {
		// Short bands still show their label and rate instead of an empty box.
		rateText := blendFormatRate(s.nowTotal)
		labelW := max(0, w-tui.StringWidth(rateText)-1)
		in.Put(tui.Truncate(s.label, labelW, th.ASCII), 0, 0, th.Accent)
		if rx := w - tui.StringWidth(rateText); rx >= 0 {
			in.Put(rateText, rx, 0, numStyle)
		}
		if h >= 2 {
			if s.hasV6 {
				v4Part := "v4 " + blendFormatSplit(s.nowV4)
				v6Part := "v6 " + blendFormatSplit(s.nowV6)
				sx := in.Put(v4Part, 0, 1, v4Style)
				sx = in.Put(" / ", sx, 1, th.Dim)
				in.Put(tui.Truncate(v6Part, max(0, w-sx), th.ASCII), sx, 1, v6Style)
			} else {
				in.Put("combined rate", 0, 1, th.Dim)
			}
		}
		return
	}

	v4Part, v6Part := "", ""
	if s.hasV6 {
		v4Part = "v4 " + blendFormatSplit(s.nowV4)
		v6Part = "v6 " + blendFormatSplit(s.nowV6)
	}
	leftW := min(24, max(16, w/5))
	rightW := 0
	if w >= 96 {
		rightW = min(28, max(22, w/5))
	}
	if s.hasV6 {
		// Keep both formatted rates in the left column while leaving the
		// graph its minimum width.
		pairW := tui.StringWidth(v4Part+" / "+v6Part) + 1
		maxLeftW := max(16, w-rightW-2-8)
		if pairW > leftW {
			leftW = min(pairW, maxLeftW)
		}
	}
	midW := max(8, w-leftW-rightW-2)

	// Left column: label + big numeral + live v4/v6 pair.
	rateText := blendFormatRate(s.nowTotal)
	in.Put(tui.Truncate(s.label, leftW, th.ASCII), 1, 0, th.Accent)
	tall := detail && h >= 8 && bigNumberWidth(rateText, true) <= leftW-1
	ly := 1
	if h >= 5 && bigNumberWidth(rateText, tall) <= leftW-1 {
		ly += drawBigNumber(in.Sub(tui.Rect{X: 1, Y: 1, W: leftW - 1, H: h - 1}), 0, 0, rateText, tall, numStyle, th.ASCII)
	} else {
		in.Put(rateText, 1, ly, numStyle)
		ly++
	}
	if ly < h {
		if s.hasV6 {
			sx := in.Put(v4Part, 1, ly, v4Style)
			sx = in.Put(" / ", sx, ly, th.Dim)
			in.Put(tui.Truncate(v6Part, max(0, leftW-sx), th.ASCII), sx, ly, v6Style)
		} else {
			in.Put("combined rate", 1, ly, th.Dim)
		}
	}

	// Middle column: 3-minute stacked graph + thin v6 strip + time axis.
	midX := leftW + 1
	headerY := 0
	in.Put("3 MINUTES", midX, headerY, th.Dim)
	axisY := h - 1
	graphY := 1
	graphH := axisY - graphY
	if graphH >= 1 {
		bTot, bV4, bV6 := bucketBlendSeries(s.histTotal, s.histV4, s.histV6, s.hasV6, midW, s.histNewest, m.now(), s.intervalSec, float64(blendStatsWindowSec))
		drawBlendStackedGraph(in.Sub(tui.Rect{X: midX, Y: graphY, W: midW, H: graphH}), bTot, bV4, bV6, s.hasV6, s.peak, v4Style, v6Style, fallbackStyle, th.ASCII)
	}
	if axisY >= graphY {
		in.Put("180s", midX, axisY, th.Dim)
		if midW >= 24 {
			in.Put("90s", midX+midW/2-1, axisY, th.Dim)
		}
		if s.hasV6 && midW >= 36 {
			in.Put("v6 strip", midX+midW/4, axisY, v6Style)
		}
		in.Put("now", midX+max(0, midW-3), axisY, th.Dim)
	}

	// Right column: summary stats.
	if rightW > 0 {
		rx := midX + midW + 1
		rBuf := in.Sub(tui.Rect{X: rx, Y: 0, W: rightW, H: h})
		putStat := func(y int, k, v string, vs tui.Style) {
			if y >= rBuf.Height() {
				return
			}
			rBuf.Put(k, 0, y, th.Dim)
			vx := max(tui.StringWidth(k)+1, rBuf.Width()-tui.StringWidth(v))
			rBuf.Put(tui.Truncate(v, max(0, rBuf.Width()-vx), th.ASCII), vx, y, vs)
		}
		if detail {
			rBuf.Put("3 MINUTES", 0, 0, th.Dim)
			putStat(1, "Peak", fmt.Sprintf("%s  %ds ago", blendFormatRate(s.peak), s.peakAgeSec), tui.Style{})
			putStat(2, "Mean", blendFormatRate(s.mean), tui.Style{})
			putStat(3, "95th pct", blendFormatRate(s.p95), tui.Style{})
			putStat(4, "Volume", tui.Bytes(s.volTotal), tui.Style{})
			if s.hasV6 {
				putStat(5, "IPv4 vol", tui.Bytes(s.volV4), v4Style)
				putStat(6, "IPv6 vol", tui.Bytes(s.volV6), v6Style)
			}
		} else {
			rBuf.Put("RATE SUMMARY", 0, 0, th.Dim)
			putStat(1, "Peak", fmt.Sprintf("%s  %ds ago", blendFormatRate(s.peak), s.peakAgeSec), tui.Style{})
			putStat(2, "Mean", blendFormatRate(s.mean), tui.Style{})
			putStat(3, "Last 30s mean", blendFormatRate(s.last30Mean), tui.Style{})
			putStat(4, "Last 30s peak", blendFormatRate(s.last30Peak), tui.Style{})
		}
	}
}
