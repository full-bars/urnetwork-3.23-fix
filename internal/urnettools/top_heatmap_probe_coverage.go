package urnettools

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
)

// Probe coverage view for the Proxies panel. Three stacked bars show how much
// of the online pool has a decided answer for IPv6, general UDP and UDP over
// IPv6, each split into yes, no, unknown and not probed (or unchecked). The
// counts come from the provider's snapshot summaries, the same source the
// health and linked maps use; the map stays visible beside the bars when the
// panel is wide enough and falls back to bars only on narrow terminals.

const (
	probeCoverageMinMapW   = 86
	probeCoverageMinMapH   = 11
	probeCoverageNoteFull  = "unknown = probed, no answer; not probed = never tried"
	probeCoverageHintFull  = "view: probe coverage · m menu changes view"
	probeCoverageNoteLine1 = "unknown = probed, no answer"
	probeCoverageNoteLine2 = "not probed = never tried"
)

type probeCoverageTotals struct {
	total      int
	online     int
	up         int
	degraded   int
	connecting int
	dead       int
	parked     int
	held       int
}

type coverageSegment struct {
	count      int
	label      string
	shortLabel string
	style      tui.Style
}

type coverageBar struct {
	title      string
	titleStyle tui.Style
	decided    int
	den        int
	segments   []coverageSegment
	suffix     string
}

type coveragePalette struct {
	ipv6Yes   tui.Style
	ipv4Yes   tui.Style
	no        tui.Style
	unknown   tui.Style
	notProbed tui.Style
}

// formatCount groups thousands with commas so large pools read like the
// counts in the concept mockups ("4,226 online", "4,084 unknown").
func formatCount(n int) string {
	s := strconv.Itoa(n)
	if n < 0 || len(s) <= 3 {
		return s
	}
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if i > 0 && (len(s)-i)%3 == 0 {
			out.WriteByte(',')
		}
		out.WriteByte(s[i])
	}
	return out.String()
}

// formatProbePct formats a decided share as a percentage. A non-zero share
// below one percent prints "<1%", never "0%", so a lone confirmed proxy stays
// visible; zero prints "0%", an empty denominator prints "n/a", and shares
// above one hundred percent clamp to "100%".
func formatProbePct(num, den int) string {
	if den <= 0 {
		return "n/a"
	}
	if num <= 0 {
		return "0%"
	}
	pct := float64(num) * 100 / float64(den)
	if pct < 1 {
		return "<1%"
	}
	if pct >= 100 {
		return "100%"
	}
	s := strconv.FormatFloat(pct, 'f', 2, 64)
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	return s + "%"
}

// allocateCoverageCells splits a bar of width cells across counts by largest
// remainder so the segments add up to exactly width. Every category with a
// non-zero count keeps at least one cell when width allows, so a single
// confirmed proxy is still drawn as a one-cell segment.
func allocateCoverageCells(counts []int, width int) []int {
	out := make([]int, len(counts))
	if width <= 0 || len(counts) == 0 {
		return out
	}
	total, nonzero := 0, 0
	for _, c := range counts {
		if c > 0 {
			total += c
			nonzero++
		}
	}
	if total <= 0 {
		return out
	}
	if width < nonzero {
		left := width
		for i, c := range counts {
			if c > 0 && left > 0 {
				out[i] = 1
				left--
			}
		}
		return out
	}
	type remainder struct {
		i    int
		frac float64
	}
	rems := make([]remainder, 0, nonzero)
	used := 0
	for i, c := range counts {
		if c <= 0 {
			continue
		}
		exact := float64(c) * float64(width) / float64(total)
		floor := int(exact)
		out[i] = floor
		used += floor
		rems = append(rems, remainder{i: i, frac: exact - float64(floor)})
	}
	sort.SliceStable(rems, func(a, b int) bool { return rems[a].frac > rems[b].frac })
	for k := 0; used < width && len(rems) > 0; k++ {
		out[rems[k%len(rems)].i]++
		used++
	}
	for i, c := range counts {
		if c <= 0 || out[i] > 0 {
			continue
		}
		big := 0
		for j := range out {
			if out[j] > out[big] {
				big = j
			}
		}
		if out[big] > 1 {
			out[big]--
			out[i] = 1
		}
	}
	return out
}

func coverageGlyphs(ascii bool) [4]rune {
	if ascii {
		return [4]rune{'#', '+', ':', '.'}
	}
	return [4]rune{'█', '▓', '▒', '░'}
}

func coverageDenominator(preferred, sum int) int {
	if preferred > 0 {
		return preferred
	}
	return sum
}

// directProxyCellState returns the direct connection's health state when the
// grid or a detail record describes it. cellsKnown is true when a grid or
// detail snapshot has arrived: if it has no index 0 entry, direct is disabled
// and the snapshot counters do not include it.
func (m *topModel) directProxyCellState() (state uint8, stateKnown, cellsKnown bool) {
	if len(m.proxyCells) > 0 {
		for _, c := range m.proxyCells {
			if c.index == 0 {
				return c.state, true, true
			}
		}
		return 0, false, true
	}
	if len(m.proxyDetail) > 0 {
		if d, ok := m.proxyDetail[0]; ok {
			return d.State, true, true
		}
		return 0, false, true
	}
	return 0, false, false
}

// probeCoverageTotals reads the pool totals from the snapshot, removing the
// direct connection contribution because the provider state counters include
// every health entry. When no cell data has arrived its state cannot be read;
// the provider enables and brings up the direct slot by default, so assume it
// is up and remove one from the up count. A model without snapshot counts
// still counts the decoded cells so a direct fixture renders something true.
func (m *topModel) probeCoverageTotals() probeCoverageTotals {
	var t probeCoverageTotals
	if m.snap == nil {
		return t
	}
	p := m.snap.Proxies
	t.up, t.degraded, t.connecting, t.dead = p.Up, p.Degraded, p.Connecting, p.Dead
	directState, directStateKnown, directCellsKnown := m.directProxyCellState()
	if p.DirectState != "" {
		// this provider already leaves direct out of its counts
	} else if directStateKnown {
		switch directState {
		case connect.ProxyCellUp:
			t.up = max(0, t.up-1)
		case connect.ProxyCellDegraded:
			t.degraded = max(0, t.degraded-1)
		case connect.ProxyCellConnecting:
			t.connecting = max(0, t.connecting-1)
		case connect.ProxyCellDead:
			t.dead = max(0, t.dead-1)
		}
	} else if !directCellsKnown {
		t.up = max(0, t.up-1)
	}
	t.held = p.Held
	// Choose the fallback from the snapshot's own counters, before any
	// parked count derived from the cells: one parked cell must not make a
	// zeroed snapshot look populated and hide the rest of the pool.
	snapshotTotal := p.Up + p.Degraded + p.Connecting + p.Dead + p.Held
	if p.Parked != nil {
		snapshotTotal += *p.Parked
	}
	if snapshotTotal == 0 && len(m.proxyCells) > 0 {
		for _, c := range m.proxyCells {
			if c.index == 0 {
				continue
			}
			t.total++
			switch c.state {
			case connect.ProxyCellUp:
				t.up++
			case connect.ProxyCellDegraded:
				t.degraded++
			case connect.ProxyCellConnecting:
				t.connecting++
			case connect.ProxyCellDead:
				t.dead++
			case connect.ProxyCellParked:
				t.parked++
			case connect.ProxyCellHeld:
				t.held++
			}
		}
		t.online = t.up + t.degraded
		return t
	}
	if p.Parked != nil {
		t.parked = *p.Parked
	} else {
		for _, c := range m.proxyCells {
			if c.index != 0 && c.state == connect.ProxyCellParked {
				t.parked++
			}
		}
	}
	if t.held == 0 {
		for _, c := range m.proxyCells {
			if c.index != 0 && c.state == connect.ProxyCellHeld {
				t.held++
			}
		}
	}
	t.online = t.up + t.degraded
	t.total = t.up + t.degraded + t.connecting + t.dead + t.parked + t.held
	return t
}

// coveragePalette picks the bar colours. Colour themes use the lit-on-dark
// HeatmapPalette: leaf green #C1F28C for IPv6 yes and UDP over IPv6 pass,
// IPv4 blue #508CEE for general UDP ok, amber #F5C451 for no, dark slate for
// unknown and the parked slate for not probed. The colorblind theme uses its
// Okabe-Ito roles, and the other themes fall back to their own roles; every
// state also carries a distinct block glyph so mono and ASCII stay readable.
func (m *topModel) coveragePalette() coveragePalette {
	th := m.theme
	if m.usesPaletteA() {
		pal := tui.HeatmapPaletteDepth(m.heatmapDepth())
		return coveragePalette{
			ipv6Yes:   tui.Style{FG: pal.IPv6YesUDPOK},
			ipv4Yes:   tui.Style{FG: pal.IPv6No},
			no:        tui.Style{FG: pal.IPv6YesNoUDP},
			unknown:   tui.Style{FG: pal.IPv6Unknown},
			notProbed: tui.Style{FG: pal.Parked},
		}
	}
	if th.Name == "colorblind" {
		return coveragePalette{
			ipv6Yes:   th.OK,
			ipv4Yes:   th.OK,
			no:        th.Warn,
			unknown:   th.Accent,
			notProbed: th.Dim,
		}
	}
	return coveragePalette{
		ipv6Yes:   th.OK,
		ipv4Yes:   th.OK,
		no:        th.Warn,
		unknown:   th.Dim,
		notProbed: th.Dim,
	}
}

// drawProbeCoverage renders the probe coverage view inside the Proxies panel.
// allowMap is true in the grid layout where the map can sit beside the bars.
func (m *topModel) drawProbeCoverage(b *tui.Buffer, allowMap bool) {
	th := m.theme
	w, h := b.Width(), b.Height()
	if w <= 0 || h <= 0 {
		return
	}
	if m.snap == nil {
		m.heatmapVisible = false
		b.Put("no data", 0, 0, th.Dim)
		return
	}
	hasIPv6, hasUDP := m.linkedAvailableMaps()
	totals := m.probeCoverageTotals()
	pal := m.coveragePalette()

	mapW := 0
	if allowMap && w >= probeCoverageMinMapW && h >= probeCoverageMinMapH && len(m.proxyCells) > 0 {
		mapW = min(max(w/3, 28), 36)
		if w-mapW-2 < 48 {
			mapW = max(w-50, 0)
		}
	}
	barsW := w
	if mapW > 0 {
		barsW = w - mapW - 2
	}

	m.heatmapVisible = false
	if mapW > 0 {
		m.drawCoverageMap(b, barsW+2, mapW, h)
		m.heatmapVisible = true
	}

	var bars []coverageBar
	var v6 SnapshotProxyIPv6
	if hasIPv6 {
		v6 = m.proxyIPv6Counts()
		sum := v6.Yes + v6.No + v6.Unknown + v6.NotProbed
		bars = append(bars, coverageBar{
			title:      "IPv6 decided",
			titleStyle: pal.ipv6Yes.With(tui.AttrBold),
			decided:    v6.Yes + v6.No,
			den:        coverageDenominator(totals.online, sum),
			segments: []coverageSegment{
				{v6.Yes, "yes", "yes", pal.ipv6Yes},
				{v6.No, "no", "no", pal.no},
				{v6.Unknown, "unknown", "unk", pal.unknown},
				{v6.NotProbed, "not probed", "np", pal.notProbed},
			},
		})
	}
	if hasUDP {
		udp := m.linkedUDPCounts(linkedPool(m.proxyCells))
		failed := udp.NoRelay + udp.Mismatch
		sum := udp.OK + failed + udp.Unknown + udp.Unchecked
		bars = append(bars, coverageBar{
			title:      "UDP decided",
			titleStyle: pal.ipv4Yes.With(tui.AttrBold),
			decided:    udp.OK + failed,
			den:        coverageDenominator(totals.online, sum),
			segments: []coverageSegment{
				{udp.OK, "ok", "ok", pal.ipv4Yes},
				{failed, "no UDP", "noUDP", pal.no},
				{udp.Unknown, "unknown", "unk", pal.unknown},
				{udp.Unchecked, "unchecked", "unch", pal.notProbed},
			},
		})
	}
	if hasIPv6 {
		v6NotProbed := max(0, v6.Yes-v6.UDPYes-v6.UDPNo-v6.UDPUnknown)
		bars = append(bars, coverageBar{
			title:      "UDP over IPv6 decided",
			titleStyle: pal.ipv6Yes.With(tui.AttrBold),
			decided:    v6.UDPYes + v6.UDPNo,
			den:        v6.Yes,
			segments: []coverageSegment{
				{v6.UDPYes, "ok", "ok", pal.ipv6Yes},
				{v6.UDPNo, "failed", "fail", pal.no},
				{v6.UDPUnknown, "unknown", "unk", pal.unknown},
				{v6NotProbed, "not probed", "np", pal.notProbed},
			},
			suffix: fmt.Sprintf(" among %s IPv6 yes", formatCount(v6.Yes)),
		})
	}

	var missing []string
	switch {
	case !hasIPv6 && !hasUDP:
		missing = []string{
			"Provider sends no IPv6 or UDP probe detail",
			"Only the proxy totals are shown.",
		}
	case !hasIPv6:
		missing = []string{
			"IPv6 decided: provider sends no IPv6 detail",
			"UDP over IPv6: needs IPv6 detail",
		}
	case !hasUDP:
		missing = []string{"UDP decided: provider sends no UDP detail"}
	}

	totalsPrimary := fmt.Sprintf("%s proxies  %s online  %s dead  %s connecting",
		formatCount(totals.total), formatCount(totals.online), formatCount(totals.dead), formatCount(totals.connecting))
	if tui.StringWidth(totalsPrimary) > barsW {
		totalsPrimary = fmt.Sprintf("%s proxies  %s online  %s dead  %s conn",
			formatCount(totals.total), formatCount(totals.online), formatCount(totals.dead), formatCount(totals.connecting))
	}
	totalsSecondary := fmt.Sprintf("%s up  %s degraded  %s parked  direct excluded",
		formatCount(totals.up), formatCount(totals.degraded), formatCount(totals.parked))

	var noteLines []string
	if len(bars) > 0 {
		if tui.StringWidth(probeCoverageNoteFull) <= barsW {
			noteLines = []string{probeCoverageNoteFull}
		} else {
			noteLines = []string{probeCoverageNoteLine1, probeCoverageNoteLine2}
		}
	}

	barRows := 3
	compactBars := false
	showTotals := true
	// Try to keep the breakdown rows by compacting the note first.
	if 1+3*len(bars)+len(missing)+len(noteLines) > h && len(noteLines) == 2 {
		compact := "unknown=probed,no answer; notprobed=never tried"
		if tui.StringWidth(compact) <= barsW {
			noteLines = []string{compact}
		} else {
			noteLines = noteLines[:1]
		}
	}
	if 1+3*len(bars)+len(missing)+len(noteLines) > h {
		switch {
		case 1+2*len(bars)+len(missing) <= h:
			// A short pane keeps every bar with its title and bar row, dropping
			// the breakdown lines first so no bar disappears off the bottom.
			compactBars = true
			barRows = 2
		case len(bars) > 0 && 2*len(bars)+len(missing) <= h:
			// At the tightest height the bars alone fill the pane; drop the
			// totals rows so all three results still fit.
			compactBars = true
			barRows = 2
			showTotals = false
		}
	}
	required := barRows*len(bars) + len(missing)
	if showTotals {
		required++
	}
	showSecondary, showHint := false, false
	hint := probeCoverageHintFull
	if tui.StringWidth(hint) > barsW {
		hint = "view: m menu"
	}
	if !compactBars {
		required += len(noteLines)
		showSecondary = required+1 <= h && tui.StringWidth(totalsSecondary) <= barsW
		if showSecondary {
			required++
		}
		showHint = required+1 <= h && tui.StringWidth(hint) <= barsW
		if showHint {
			required++
		}
		if !showHint && len(noteLines) > 0 {
			cand := noteLines[len(noteLines)-1] + " · m menu: view"
			if tui.StringWidth(cand) <= barsW {
				noteLines[len(noteLines)-1] = cand
			}
		}
	} else {
		// Notes are all-or-nothing in the compact layout, and only when the
		// expanded layout would have shown them.
		if required+len(noteLines) <= h {
			required += len(noteLines)
		} else {
			noteLines = nil
		}
		showHint = required+1 <= h && tui.StringWidth(hint) <= barsW
		if showHint {
			required++
		}
	}

	y := 0
	put := func(text string, style tui.Style) {
		if y >= h {
			return
		}
		b.Put(tui.Truncate(text, barsW, th.ASCII), 0, y, style)
		y++
	}
	if showTotals {
		put(totalsPrimary, tui.Style{})
		if showSecondary {
			put(totalsSecondary, th.Dim)
		}
	}
	for _, bar := range bars {
		if y >= h {
			break
		}
		right := fmt.Sprintf("%s / %s  %s", formatCount(bar.decided), formatCount(bar.den), formatProbePct(bar.decided, bar.den))
		rw := tui.StringWidth(right)
		titleRoom := max(barsW-rw-1, 0)
		b.Put(tui.Truncate(bar.title, titleRoom, th.ASCII), 0, y, bar.titleStyle)
		if rw <= barsW {
			b.Put(right, barsW-rw, y, tui.Style{})
		}
		y++
		if y >= h {
			break
		}
		m.drawCoverageBarRow(b, y, barsW, bar.segments)
		y++
		if barRows < 3 {
			continue
		}
		if y >= h {
			break
		}
		m.drawCoverageBreakdown(b, y, barsW, bar.segments, bar.suffix)
		y++
	}
	for _, line := range missing {
		put(line, th.Dim)
	}
	for _, line := range noteLines {
		put(line, th.Dim)
	}
	if showHint {
		put(hint, th.Dim)
	}
}

// drawCoverageBarRow draws one stacked bar: yes, no, unknown and not probed
// segments left to right, split by largest remainder across the full width.
func (m *topModel) drawCoverageBarRow(b *tui.Buffer, y, w int, segs []coverageSegment) {
	if y < 0 || y >= b.Height() || w <= 0 {
		return
	}
	counts := make([]int, len(segs))
	for i, s := range segs {
		counts[i] = s.count
	}
	cells := allocateCoverageCells(counts, w)
	glyphs := coverageGlyphs(m.theme.ASCII)
	x := 0
	for i, s := range segs {
		for k := 0; k < cells[i] && x < w; k++ {
			b.Set(x, y, tui.Cell{Rune: glyphs[i], Style: s.style})
			x++
		}
	}
	if x == 0 {
		// No counts at all (an empty provider summary): draw the track dim so
		// the bar row is still visible.
		for ; x < w; x++ {
			b.Set(x, y, tui.Cell{Rune: glyphs[3], Style: m.theme.Dim})
		}
	}
}

// drawCoverageBreakdown draws the counts line under a bar. It keeps the full
// labels when they fit, drops the explanatory suffix first, and switches to
// short labels only in a very narrow pane.
func (m *topModel) drawCoverageBreakdown(b *tui.Buffer, y, w int, segs []coverageSegment, suffix string) {
	th := m.theme
	build := func(short, withSuffix bool) string {
		parts := make([]string, len(segs))
		for i, s := range segs {
			label := s.label
			if short {
				label = s.shortLabel
			}
			parts[i] = fmt.Sprintf("%s %s", formatCount(s.count), label)
		}
		line := strings.Join(parts, "  ")
		if withSuffix && suffix != "" {
			line += suffix
		}
		return line
	}
	line := build(false, true)
	if tui.StringWidth(line) > w {
		line = build(false, false)
	}
	if tui.StringWidth(line) > w {
		line = build(true, true)
	}
	if tui.StringWidth(line) > w {
		line = build(true, false)
	}
	b.Put(tui.Truncate(line, w, th.ASCII), 0, y, th.Dim)
}

// drawCoverageMap draws the current heatmap into a sub-buffer beside the
// bars. The offset map has no popup coordinates here, so the grid hit test is
// cleared after drawing to keep a hover from opening the wrong proxy; the
// heatmap's own legend row is replaced with a short caption.
func (m *topModel) drawCoverageMap(b *tui.Buffer, x, w, h int) {
	if w <= 0 || h <= 0 {
		return
	}
	sub := b.Sub(tui.Rect{X: x, Y: 0, W: w, H: h})
	m.drawProxyHeatmap(sub)
	m.proxyGridW, m.proxyGridH = 0, 0
	m.proxyHeatmapHits = nil
	row := b.Sub(tui.Rect{X: x, Y: h - 1, W: w, H: 1})
	row.Fill(row.Rect(), ' ', tui.Style{})
	caption := "map: health"
	if m.proxyHeatmapIPv6 {
		caption = "map: IPv6"
	} else if m.proxyHeatmapStyle != heatmapGlow {
		caption = "map: " + m.proxyHeatmapStyle.String()
	}
	row.Put(tui.Truncate(caption, w, m.theme.ASCII), 0, 0, m.theme.Dim)
}
