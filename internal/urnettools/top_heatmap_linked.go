package urnettools

import (
	"fmt"
	"sort"
	"strings"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
)

// Three linked maps view (Health, IPv6 capability, UDP) for the Proxies panel.
// All visible maps share one column-major group layout and one linked cursor
// (keyboard arrows or mouse hover) so position (x, y) always refers to the
// same contiguous proxy index slice across every map. Dot motion and afterglow
// are explicitly disabled in this view so capability and count glyphs stay
// steady and legible.

type linkedMapKind uint8

const (
	linkedMapHealth linkedMapKind = iota
	linkedMapIPv6
	linkedMapUDP
)

type linkedMapPane struct {
	kind linkedMapKind
	rect tui.Rect // relative to the Proxies panel inner buffer
}

type linkedMapsState struct {
	cols, rows int
	panes      []linkedMapPane
	pool       []proxyCell
}

type linkedGroupStats struct {
	count       int
	firstID     int
	lastID      int
	up          int
	degraded    int
	connecting  int
	dead        int
	parked      int
	held        int
	v6Yes       int
	v6UDPYes    int
	v6UDPNo     int
	v6UDPUnch   int
	v6No        int
	v6Unknown   int
	v6NotProbed int
	udpOK       int
	udpFail     int
	udpUnknown  int
	udpUnch     int
}

const (
	linkedThreeMapMinW = 60
	linkedTwoMapMinW   = 42
	linkedOneMapMinW   = 20
)

// linkedCountDigit formats an affected-member count as a single digit,
// saturating at '9' for nine or more.
func linkedCountDigit(n int) rune {
	if n <= 0 {
		return '0'
	}
	if n >= 9 {
		return '9'
	}
	return rune('0' + n)
}

// linkedPool returns the proxy cells ordered by index with direct (index 0)
// excluded, matching the online/dead/capability counts. If only direct is
// present, it is kept so the panel does not render blank.
func linkedPool(cells []proxyCell) []proxyCell {
	if len(cells) == 0 {
		return nil
	}
	out := make([]proxyCell, 0, len(cells))
	for _, c := range cells {
		if c.index == 0 {
			continue
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		out = append(out, cells...)
	}
	if !sort.SliceIsSorted(out, func(i, j int) bool { return out[i].index < out[j].index }) {
		sort.Slice(out, func(i, j int) bool { return out[i].index < out[j].index })
	}
	return out
}

// linkedGroupRange returns the contiguous slice [start, end) of an n-element
// pool owned by column-major position pos in a grid of capacity cells.
func linkedGroupRange(n, pos, capacity int) (start, end int) {
	if n <= 0 || capacity <= 0 || pos < 0 || pos >= capacity {
		return 0, 0
	}
	if n <= capacity {
		if pos < n {
			return pos, pos + 1
		}
		return 0, 0
	}
	return pos * n / capacity, (pos + 1) * n / capacity
}

// linkedAvailableMaps reports whether the provider supplies IPv6 and/or UDP
// capability data (via snapshot summaries or per-proxy detail records).
func (m *topModel) linkedAvailableMaps() (hasIPv6, hasUDP bool) {
	if m.snap != nil {
		if m.snap.Proxies.IPv6 != nil {
			hasIPv6 = true
		}
		if m.snap.Proxies.UDP != nil {
			hasUDP = true
		}
	}
	if hasIPv6 && hasUDP {
		return true, true
	}
	for index, d := range m.proxyDetail {
		// Index 0 is the direct connection, not a proxy; its own UDP or IPv6
		// reading must not make the proxy capability maps appear.
		if index == 0 || d.Index == 0 {
			continue
		}
		if d.IPv6 != "" || d.IPv6UDP != "" {
			hasIPv6 = true
		}
		if d.UDP != "" {
			hasUDP = true
		}
		if hasIPv6 && hasUDP {
			break
		}
	}
	return hasIPv6, hasUDP
}

// linkedGroupSummary computes exact health, IPv6 and UDP counts for the proxy
// slice assigned to column-major position pos.
func (m *topModel) linkedGroupSummary(pool []proxyCell, pos, capacity int) linkedGroupStats {
	start, end := linkedGroupRange(len(pool), pos, capacity)
	if start >= end {
		return linkedGroupStats{}
	}
	st := linkedGroupStats{
		count:   end - start,
		firstID: pool[start].index,
		lastID:  pool[end-1].index,
	}
	for _, c := range pool[start:end] {
		switch c.state {
		case connect.ProxyCellUp:
			st.up++
		case connect.ProxyCellDegraded:
			st.degraded++
		case connect.ProxyCellConnecting:
			st.connecting++
		case connect.ProxyCellDead:
			st.dead++
		case connect.ProxyCellParked:
			st.parked++
		case connect.ProxyCellHeld:
			st.held++
		}
		if c.state != connect.ProxyCellUp && c.state != connect.ProxyCellDegraded {
			continue
		}
		d, ok := m.proxyDetail[c.index]
		if !ok {
			st.v6NotProbed++
			st.udpUnch++
			continue
		}
		switch d.IPv6 {
		case "yes":
			st.v6Yes++
			switch d.IPv6UDP {
			case "yes":
				st.v6UDPYes++
			case "no", "mismatch":
				st.v6UDPNo++
			default:
				st.v6UDPUnch++
			}
		case "no":
			st.v6No++
		case "unknown":
			st.v6Unknown++
		default:
			st.v6NotProbed++
		}
		switch d.UDP {
		case "ok", "direct":
			st.udpOK++
		case "no_relay", "mismatch":
			st.udpFail++
		case "unknown":
			st.udpUnknown++
		default:
			st.udpUnch++
		}
	}
	return st
}

// linkedUDPCounts returns the snapshot UDP totals when present, or tallies
// them from the current pool and detail map.
func (m *topModel) linkedUDPCounts(pool []proxyCell) SnapshotProxyUDP {
	if m.snap != nil && m.snap.Proxies.UDP != nil {
		return *m.snap.Proxies.UDP
	}
	var out SnapshotProxyUDP
	for _, c := range pool {
		if c.state != connect.ProxyCellUp && c.state != connect.ProxyCellDegraded {
			continue
		}
		d, ok := m.proxyDetail[c.index]
		if !ok {
			out.Unchecked++
			continue
		}
		switch d.UDP {
		case "ok", "direct":
			out.OK++
		case "no_relay":
			out.NoRelay++
		case "mismatch":
			out.Mismatch++
		case "unknown":
			out.Unknown++
		default:
			out.Unchecked++
		}
	}
	return out
}

func (m *topModel) linkedHealthCell(st linkedGroupStats) (rune, tui.Style) {
	if st.count == 0 {
		return ' ', tui.Style{}
	}
	th := m.theme
	pal := tui.HeatmapPaletteDepth(m.heatmapDepth())
	useColor := m.usesPaletteA()
	if st.dead > 0 {
		r := linkedCountDigit(st.dead)
		style := th.Bad
		if st.dead >= 3 {
			style = style.With(tui.AttrBold)
		}
		return r, style
	}
	if st.degraded > 0 {
		style := th.Warn
		if useColor {
			style = tui.Style{FG: pal.Degraded}
		}
		return '!', style
	}
	if st.connecting > 0 {
		style := th.Accent
		if useColor {
			style = tui.Style{FG: pal.Connecting}
		}
		return 'o', style
	}
	if st.up > 0 {
		style := th.OK.With(tui.AttrDim)
		if useColor {
			style = tui.Style{FG: pal.UpUnchecked}
		}
		return '+', style
	}
	return 'p', th.Dim
}

func (m *topModel) linkedIPv6Cell(st linkedGroupStats) (rune, tui.Style) {
	if st.count == 0 {
		return ' ', tui.Style{}
	}
	th := m.theme
	dot := '·'
	if th.ASCII {
		dot = '.'
	}
	if st.v6UDPYes > 0 {
		return '*', m.proxyIPv6Style(proxyIPv6ClassYesUDPOK).With(tui.AttrBold)
	}
	if st.v6UDPNo > 0 {
		return '!', m.proxyIPv6Style(proxyIPv6ClassYesNoUDP).With(tui.AttrBold)
	}
	if st.v6Yes > 0 {
		return '6', m.proxyIPv6Style(proxyIPv6ClassYesUDPOK)
	}
	if st.v6No > 0 {
		return '-', m.proxyIPv6Style(proxyIPv6ClassNo)
	}
	if st.dead == st.count {
		return 'x', th.Dim
	}
	return dot, m.proxyIPv6Style(proxyIPv6ClassUnknown)
}

func (m *topModel) linkedUDPCell(st linkedGroupStats) (rune, tui.Style) {
	if st.count == 0 {
		return ' ', tui.Style{}
	}
	th := m.theme
	dot := '·'
	if th.ASCII {
		dot = '.'
	}
	if st.udpFail > 0 {
		r := linkedCountDigit(st.udpFail)
		style := th.Warn
		if m.usesPaletteA() {
			style = m.proxyIPv6Style(proxyIPv6ClassYesNoUDP)
		}
		if st.udpFail >= 4 {
			style = style.With(tui.AttrBold)
		}
		return r, style
	}
	if st.v6UDPNo > 0 {
		return '!', m.proxyIPv6Style(proxyIPv6ClassYesNoUDP).With(tui.AttrBold)
	}
	if st.v6UDPYes > 0 {
		return '*', m.proxyIPv6Style(proxyIPv6ClassYesUDPOK).With(tui.AttrBold)
	}
	if st.udpUnknown > 0 || st.udpUnch > 0 {
		return '?', th.Dim
	}
	if st.udpOK > 0 {
		// IPv4/general UDP ok uses IPv4 blue to distinguish from leaf-green IPv6 UDP '*'.
		return dot, m.proxyIPv6Style(proxyIPv6ClassNo)
	}
	if st.dead == st.count {
		return 'x', th.Dim
	}
	return dot, th.Dim
}

func (m *topModel) linkedCellFor(kind linkedMapKind, st linkedGroupStats) (rune, tui.Style) {
	switch kind {
	case linkedMapIPv6:
		return m.linkedIPv6Cell(st)
	case linkedMapUDP:
		return m.linkedUDPCell(st)
	default:
		return m.linkedHealthCell(st)
	}
}

func (m *topModel) linkedMapHeader(kind linkedMapKind) (string, tui.Style) {
	switch kind {
	case linkedMapIPv6:
		return "IPv6", m.proxyIPv6Style(proxyIPv6ClassYesUDPOK)
	case linkedMapUDP:
		if m.usesPaletteA() {
			return "UDP", m.proxyIPv6Style(proxyIPv6ClassYesNoUDP)
		}
		return "UDP", m.theme.Warn
	default:
		return "HEALTH", m.theme.Accent
	}
}

func linkedMapLegend(kind linkedMapKind, ascii bool) string {
	dot := "·"
	if ascii {
		dot = "."
	}
	switch kind {
	case linkedMapIPv6:
		return "* udp6  ! udp6 fail  6 yes  - no  " + dot + " unk"
	case linkedMapUDP:
		return "1-9 fail  * udp6  ! udp6 fail  ? unres  " + dot + " v4"
	default:
		return "1-9 dead  ! drop  o conn  + up  p park"
	}
}

func linkedMapLegendShort(kind linkedMapKind) string {
	switch kind {
	case linkedMapIPv6:
		return "* udp6 ! udp6 fail 6 yes - no"
	case linkedMapUDP:
		return "1-9 fail * v6 ! udp6 fail ? unk"
	default:
		return "1-9 dead !drop oconn +up p park"
	}
}

// wrapLinkedLegend splits a legend at spaces so each line fits width. A word
// longer than width stays on its own line and is truncated by the caller. A
// one-character glyph moves to the next line with its label instead of being
// stranded at the end of the previous line.
func wrapLinkedLegend(text string, width int) []string {
	if width <= 0 || tui.StringWidth(text) <= width {
		return []string{text}
	}
	var lines []string
	cur := ""
	for _, word := range strings.Fields(text) {
		if cur == "" {
			cur = word
			continue
		}
		if tui.StringWidth(cur)+1+tui.StringWidth(word) <= width {
			cur += " " + word
			continue
		}
		if idx := strings.LastIndexByte(cur, ' '); idx >= 0 {
			glyph := cur[idx+1:]
			if len([]rune(glyph)) == 1 && tui.StringWidth(glyph)+1+tui.StringWidth(word) <= width {
				lines = append(lines, cur[:idx])
				cur = glyph + " " + word
				continue
			}
		}
		lines = append(lines, cur)
		cur = word
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	if len(lines) == 0 {
		lines = []string{""}
	}
	return lines
}

// drawProxyLinkedMaps renders the linked maps view inside the Proxies panel.
func (m *topModel) drawProxyLinkedMaps(b *tui.Buffer) {
	th := m.theme
	w, h := b.Width(), b.Height()
	if w <= 0 || h <= 0 {
		return
	}
	pool := linkedPool(m.proxyCells)
	if len(pool) == 0 {
		m.proxyLinkedState = linkedMapsState{}
		b.Put("no proxies", 0, 0, th.Dim)
		return
	}
	hasIPv6, hasUDP := m.linkedAvailableMaps()
	kinds := []linkedMapKind{linkedMapHealth}
	if hasIPv6 {
		kinds = append(kinds, linkedMapIPv6)
	}
	if hasUDP {
		kinds = append(kinds, linkedMapUDP)
	}
	numMaps := len(kinds)

	minSideW := linkedOneMapMinW
	if numMaps == 3 {
		minSideW = linkedThreeMapMinW
	} else if numMaps == 2 {
		minSideW = linkedTwoMapMinW
	}

	// Narrow width fallback: compact stacked layout when tall enough, otherwise
	// single-map fallback with a clear note.
	if numMaps > 1 && w < minSideW {
		stackedNeed := 2 + 3*numMaps // note/coverage + numMaps*(header+2 rows) + detail
		// Stacked rows put the short legend after the map title, so only use
		// the stacked layout when every legend fits without truncation.
		stackedLegendW := 0
		for _, k := range kinds {
			title, _ := m.linkedMapHeader(k)
			if need := tui.StringWidth(title) + tui.StringWidth("  "+linkedMapLegendShort(k)); need > stackedLegendW {
				stackedLegendW = need
			}
		}
		if h >= stackedNeed && w >= stackedLegendW {
			m.drawProxyLinkedStacked(b, pool, kinds, hasIPv6, hasUDP)
			return
		}
		m.proxyLinkedState = linkedMapsState{}
		if h >= 3 {
			m.drawProxyHeatmap(b.Sub(tui.Rect{W: w, H: h - 1}))
		} else {
			m.drawProxyHeatmap(b)
		}
		note := fmt.Sprintf("Narrow pane (%d cols): single map (widen for linked maps; h layer, x exit)", w)
		if tui.StringWidth(note) > w {
			note = "Narrow pane: single map (widen for linked; x exit)"
		}
		b.Put(tui.Truncate(note, w, th.ASCII), 0, h-1, th.Dim)
		return
	}

	// Side-by-side layout (also used for 1-map health-only older provider view).
	if h < 5 {
		m.proxyLinkedState = linkedMapsState{}
		m.drawProxyHeatmap(b)
		return
	}
	gap := 1
	if numMaps > 1 && w >= 70 {
		gap = 2
	}
	paneW := (w - gap*(numMaps-1)) / numMaps
	if paneW < 1 {
		paneW = 1
	}
	showLegend := h >= 6
	legendRows := 0
	legends := make([][]string, numMaps)
	if showLegend {
		legendRows = 1
		for i, k := range kinds {
			leg := linkedMapLegend(k, th.ASCII)
			if tui.StringWidth(leg) > paneW {
				leg = linkedMapLegendShort(k)
			}
			legends[i] = wrapLinkedLegend(leg, paneW)
			if len(legends[i]) > legendRows {
				legendRows = len(legends[i])
			}
		}
		if legendRows > 2 {
			legendRows = 2
		}
	}
	footerRows := 2 + legendRows
	if !showLegend {
		footerRows = 2
	}
	mapH := h - 1 - footerRows
	if showLegend && mapH < 1 && legendRows > 1 {
		// One legend row plus the coverage and detail rows already use the
		// space; keep a one-row legend (truncated) so the maps stay visible.
		legendRows = 1
		footerRows = 2 + legendRows
		mapH = h - 1 - footerRows
	}
	if mapH < 1 {
		mapH = 1
	}
	m.clampLinkedCursor(paneW, mapH)

	panes := make([]linkedMapPane, numMaps)
	for i, k := range kinds {
		px := i * (paneW + gap)
		panes[i] = linkedMapPane{
			kind: k,
			rect: tui.Rect{X: px, Y: 1, W: paneW, H: mapH},
		}
		title, titleStyle := m.linkedMapHeader(k)
		b.Put(tui.Truncate(title, paneW, th.ASCII), px, 0, titleStyle.With(tui.AttrBold))
	}

	capacity := paneW * mapH
	for x := 0; x < paneW; x++ {
		for y := 0; y < mapH; y++ {
			st := m.linkedGroupSummary(pool, x*mapH+y, capacity)
			selected := x == m.proxyLinkedCurX && y == m.proxyLinkedCurY
			for _, pane := range panes {
				r, style := m.linkedCellFor(pane.kind, st)
				if selected {
					style = style.With(tui.AttrReverse | tui.AttrBold)
				}
				b.Set(pane.rect.X+x, pane.rect.Y+y, tui.Cell{Rune: r, Style: style})
			}
		}
	}

	m.proxyLinkedState = linkedMapsState{
		cols:  paneW,
		rows:  mapH,
		panes: panes,
		pool:  pool,
	}

	curY := 1 + mapH
	if showLegend && legendRows > 0 {
		for i, pane := range panes {
			lines := legends[i]
			if len(lines) > legendRows {
				lines = lines[:legendRows]
			}
			for li, line := range lines {
				b.Put(tui.Truncate(line, pane.rect.W, th.ASCII), pane.rect.X, curY+li, th.Dim)
			}
		}
		curY += legendRows
	}
	if curY < h {
		m.drawLinkedCoverageLine(b, curY, pool, hasIPv6, hasUDP, false)
		curY++
	}
	if curY < h {
		m.drawLinkedDetailLine(b, curY, pool, capacity, hasIPv6, hasUDP)
	}
}

// drawProxyLinkedStacked renders the linked maps stacked vertically for narrow
// terminals (such as 80 columns) while preserving one shared column-major grid
// and one linked cursor.
func (m *topModel) drawProxyLinkedStacked(b *tui.Buffer, pool []proxyCell, kinds []linkedMapKind, hasIPv6, hasUDP bool) {
	th := m.theme
	w, h := b.Width(), b.Height()
	numMaps := len(kinds)
	// Row 0: compact note + probe coverage; each map gets 1 header + mapH rows;
	// bottom row: linked cursor detail line.
	mapH := (h - 2 - numMaps) / numMaps
	if mapH < 1 {
		mapH = 1
	}
	paneW := w
	m.clampLinkedCursor(paneW, mapH)

	// Row 0: narrow note + coverage summary (preserving decided, unknown and
	// not-probed/unchecked counts). When an extra row is available (e.g. 80x24
	// with 12 inner rows), give UDP coverage its own line so nothing is cramped.
	extraCovRow := hasIPv6 && hasUDP && h >= 3+3*numMaps
	if extraCovRow {
		mapH = (h - 3 - numMaps) / numMaps
		if mapH < 1 {
			mapH = 1
		}
		m.clampLinkedCursor(paneW, mapH)
		nx := b.Put("Narrow stacked  ", 0, 0, th.Dim)
		if nx < w {
			m.drawLinkedCoverageCompact(b, nx, 0, w-nx, pool, true, false)
		}
	} else {
		nx := b.Put("Narrow: ", 0, 0, th.Dim)
		if nx < w {
			m.drawLinkedCoverageCompact(b, nx, 0, w-nx, pool, hasIPv6, hasUDP)
		}
	}

	panes := make([]linkedMapPane, numMaps)
	rowY := 1
	for i, k := range kinds {
		title, titleStyle := m.linkedMapHeader(k)
		hx := b.Put(title, 0, rowY, titleStyle.With(tui.AttrBold))
		leg := "  " + linkedMapLegendShort(k)
		if hx < w {
			b.Put(tui.Truncate(leg, w-hx, th.ASCII), hx, rowY, th.Dim)
		}
		panes[i] = linkedMapPane{
			kind: k,
			rect: tui.Rect{X: 0, Y: rowY + 1, W: paneW, H: mapH},
		}
		rowY += 1 + mapH
	}

	capacity := paneW * mapH
	for x := 0; x < paneW; x++ {
		for y := 0; y < mapH; y++ {
			st := m.linkedGroupSummary(pool, x*mapH+y, capacity)
			selected := x == m.proxyLinkedCurX && y == m.proxyLinkedCurY
			for _, pane := range panes {
				r, style := m.linkedCellFor(pane.kind, st)
				if selected {
					style = style.With(tui.AttrReverse | tui.AttrBold)
				}
				b.Set(pane.rect.X+x, pane.rect.Y+y, tui.Cell{Rune: r, Style: style})
			}
		}
	}

	m.proxyLinkedState = linkedMapsState{
		cols:  paneW,
		rows:  mapH,
		panes: panes,
		pool:  pool,
	}

	if extraCovRow && rowY < h {
		m.drawLinkedCoverageCompact(b, 0, rowY, w, pool, false, true)
		rowY++
	}
	if rowY < h {
		m.drawLinkedDetailLine(b, rowY, pool, capacity, hasIPv6, hasUDP)
	}
}

func (m *topModel) drawLinkedCoverageLine(b *tui.Buffer, y int, pool []proxyCell, hasIPv6, hasUDP, compact bool) {
	th := m.theme
	w := b.Width()
	if !hasIPv6 && !hasUDP {
		note := "Health only: provider reports no IPv6 or UDP detail  (x single map)"
		if tui.StringWidth(note) > w {
			note = "Health only: no IPv6/UDP detail from provider"
		}
		b.Put(tui.Truncate(note, w, th.ASCII), 0, y, th.Dim)
		return
	}
	if compact {
		m.drawLinkedCoverageCompact(b, 0, y, w, pool, hasIPv6, hasUDP)
		return
	}
	v6 := m.proxyIPv6Counts()
	v6Decided := v6.Yes + v6.No
	v6Online := v6Decided + v6.Unknown + v6.NotProbed
	udp := m.linkedUDPCounts(pool)
	udpFail := udp.NoRelay + udp.Mismatch
	udpDecided := udp.OK + udpFail
	udpOnline := udpDecided + udp.Unknown + udp.Unchecked

	var line string
	switch {
	case hasIPv6 && hasUDP:
		line = fmt.Sprintf("Cov v6: %d/%d (%s) %d unk %d unp (%d yes, %d udp6) | udp: %d/%d (%s) %d unk %d unch",
			v6Decided, v6Online, formatIPv6Pct(v6Decided, v6Online), v6.Unknown, v6.NotProbed, v6.Yes, v6.UDPYes,
			udpDecided, udpOnline, formatIPv6Pct(udpDecided, udpOnline), udp.Unknown, udp.Unchecked)
		if tui.StringWidth(line) > w {
			line = fmt.Sprintf("v6:%d/%d(%s) %du %dnp | udp:%d/%d(%s) %du %dc",
				v6Decided, v6Online, formatIPv6Pct(v6Decided, v6Online), v6.Unknown, v6.NotProbed,
				udpDecided, udpOnline, formatIPv6Pct(udpDecided, udpOnline), udp.Unknown, udp.Unchecked)
		}
	case hasIPv6:
		line = fmt.Sprintf("Cov v6: %d/%d decided (%s) %d unk %d unprobed (%d yes, %d udp6) | no UDP detail",
			v6Decided, v6Online, formatIPv6Pct(v6Decided, v6Online), v6.Unknown, v6.NotProbed, v6.Yes, v6.UDPYes)
	default:
		line = fmt.Sprintf("Cov udp: %d/%d decided (%s) %d ok %d fail %d unk %d unch | no IPv6 detail",
			udpDecided, udpOnline, formatIPv6Pct(udpDecided, udpOnline), udp.OK, udpFail, udp.Unknown, udp.Unchecked)
	}
	b.Put(tui.Truncate(line, w, th.ASCII), 0, y, th.Dim)
}

func (m *topModel) drawLinkedCoverageCompact(b *tui.Buffer, x, y, avail int, pool []proxyCell, hasIPv6, hasUDP bool) {
	if avail <= 0 {
		return
	}
	th := m.theme
	v6 := m.proxyIPv6Counts()
	v6Decided := v6.Yes + v6.No
	v6Online := v6Decided + v6.Unknown + v6.NotProbed
	udp := m.linkedUDPCounts(pool)
	udpDecided := udp.OK + udp.NoRelay + udp.Mismatch
	udpOnline := udpDecided + udp.Unknown + udp.Unchecked
	var text string
	switch {
	case hasIPv6 && hasUDP:
		text = fmt.Sprintf("v6:%d/%d %du %dnp | udp:%d/%d %du %dc",
			v6Decided, v6Online, v6.Unknown, v6.NotProbed, udpDecided, udpOnline, udp.Unknown, udp.Unchecked)
		if tui.StringWidth(text) > avail {
			text = fmt.Sprintf("v6:%d/%d %du %dnp u:%d/%d %du %dc",
				v6Decided, v6Online, v6.Unknown, v6.NotProbed, udpDecided, udpOnline, udp.Unknown, udp.Unchecked)
		}
	case hasIPv6:
		text = fmt.Sprintf("v6:%d/%d (%s) %du %dnp", v6Decided, v6Online, formatIPv6Pct(v6Decided, v6Online), v6.Unknown, v6.NotProbed)
	default:
		text = fmt.Sprintf("UDP cov: %d/%d (%s) %d unk %d unch", udpDecided, udpOnline, formatIPv6Pct(udpDecided, udpOnline), udp.Unknown, udp.Unchecked)
		if tui.StringWidth(text) > avail {
			text = fmt.Sprintf("udp:%d/%d(%s) %du %dc", udpDecided, udpOnline, formatIPv6Pct(udpDecided, udpOnline), udp.Unknown, udp.Unchecked)
		}
	}
	b.Put(tui.Truncate(text, avail, th.ASCII), x, y, th.Dim)
}

func (m *topModel) drawLinkedDetailLine(b *tui.Buffer, y int, pool []proxyCell, capacity int, hasIPv6, hasUDP bool) {
	th := m.theme
	w := b.Width()
	pos := m.proxyLinkedCurX*m.proxyLinkedState.rows + m.proxyLinkedCurY
	st := m.linkedGroupSummary(pool, pos, capacity)
	if st.count == 0 {
		b.Put(tui.Truncate(fmt.Sprintf("[%d,%d] empty  arrows move  Enter popup  x single", m.proxyLinkedCurX, m.proxyLinkedCurY), w, th.ASCII), 0, y, th.Dim)
		return
	}
	idRange := fmt.Sprintf("#%d", st.firstID)
	if st.lastID != st.firstID {
		idRange = fmt.Sprintf("#%d..#%d", st.firstID, st.lastID)
	}
	var line string
	switch {
	case hasIPv6 && hasUDP:
		line = fmt.Sprintf("[%d,%d] %s (%d): %d up %d dead | v6: %d yes (%d udp6) %d no %d unk | udp: %d ok %d fail  Enter",
			m.proxyLinkedCurX, m.proxyLinkedCurY, idRange, st.count, st.up, st.dead,
			st.v6Yes, st.v6UDPYes, st.v6No, st.v6Unknown+st.v6NotProbed,
			st.udpOK, st.udpFail)
		if tui.StringWidth(line) > w {
			line = fmt.Sprintf("[%d,%d] %s(%d) %dd | v6:%dy(%du6) | udp:%df",
				m.proxyLinkedCurX, m.proxyLinkedCurY, idRange, st.count, st.dead, st.v6Yes, st.v6UDPYes, st.udpFail)
		}
	case hasIPv6:
		line = fmt.Sprintf("[%d,%d] %s (%d): %d up %d dead | v6: %d yes (%d udp6) %d no %d unk  Enter",
			m.proxyLinkedCurX, m.proxyLinkedCurY, idRange, st.count, st.up, st.dead,
			st.v6Yes, st.v6UDPYes, st.v6No, st.v6Unknown+st.v6NotProbed)
	case hasUDP:
		line = fmt.Sprintf("[%d,%d] %s (%d): %d up %d dead | udp: %d ok %d fail %d unk  Enter",
			m.proxyLinkedCurX, m.proxyLinkedCurY, idRange, st.count, st.up, st.dead,
			st.udpOK, st.udpFail, st.udpUnknown+st.udpUnch)
	default:
		line = fmt.Sprintf("[%d,%d] %s (%d): %d up %d drop %d conn %d dead  Enter popup  x single",
			m.proxyLinkedCurX, m.proxyLinkedCurY, idRange, st.count, st.up, st.degraded, st.connecting, st.dead)
	}
	b.Put(tui.Truncate(line, w, th.ASCII), 0, y, th.Accent)
}

func (m *topModel) clampLinkedCursor(cols, rows int) {
	if cols <= 0 || rows <= 0 {
		m.proxyLinkedCurX, m.proxyLinkedCurY = 0, 0
		return
	}
	if m.proxyLinkedCurX < 0 {
		m.proxyLinkedCurX = 0
	} else if m.proxyLinkedCurX >= cols {
		m.proxyLinkedCurX = cols - 1
	}
	if m.proxyLinkedCurY < 0 {
		m.proxyLinkedCurY = 0
	} else if m.proxyLinkedCurY >= rows {
		m.proxyLinkedCurY = rows - 1
	}
}

// moveLinkedCursor moves the linked cursor by (dx, dy) within the active linked
// map dimensions and returns true if the cursor position changed.
func (m *topModel) moveLinkedCursor(dx, dy int) bool {
	s := m.proxyLinkedState
	if s.cols <= 0 || s.rows <= 0 {
		return false
	}
	nx := min(max(m.proxyLinkedCurX+dx, 0), s.cols-1)
	ny := min(max(m.proxyLinkedCurY+dy, 0), s.rows-1)
	if nx == m.proxyLinkedCurX && ny == m.proxyLinkedCurY {
		return false
	}
	m.proxyLinkedCurX, m.proxyLinkedCurY = nx, ny
	return true
}

// linkedCellAt maps a screen coordinate (sx, sy) to a linked-grid cell (cx, cy)
// if it lands inside any of the visible linked map panes.
func (m *topModel) linkedCellAt(sx, sy int) (cx, cy int, ok bool) {
	if !m.proxyHeatmapLinked || len(m.proxyLinkedState.panes) == 0 {
		return 0, 0, false
	}
	lx := sx - m.proxyPopupRect.X
	ly := sy - m.proxyPopupRect.Y
	for _, pane := range m.proxyLinkedState.panes {
		if lx >= pane.rect.X && lx < pane.rect.X+pane.rect.W &&
			ly >= pane.rect.Y && ly < pane.rect.Y+pane.rect.H {
			return lx - pane.rect.X, ly - pane.rect.Y, true
		}
	}
	return 0, 0, false
}

// openLinkedPopupAt opens the group detail popup for the current linked cursor.
func (m *topModel) openLinkedPopupAt(sx, sy int) bool {
	s := m.proxyLinkedState
	if !m.proxyHeatmapLinked || s.cols <= 0 || s.rows <= 0 || len(s.pool) == 0 {
		return false
	}
	pos := m.proxyLinkedCurX*s.rows + m.proxyLinkedCurY
	start, end := linkedGroupRange(len(s.pool), pos, s.cols*s.rows)
	if start >= end {
		m.proxyPopup = false
		return false
	}
	indices := make([]int, 0, end-start)
	for _, c := range s.pool[start:end] {
		indices = append(indices, c.index)
	}
	m.proxyPopup = true
	m.proxyPopupFetch = true
	m.proxyPopupX, m.proxyPopupY = sx, sy
	m.proxyPopupIndices = indices
	return true
}

// drawLinkedProxyPopup renders the exact-count + ID-range popup for the
// selected group in the linked maps view.
func (m *topModel) drawLinkedProxyPopup(b *tui.Buffer) {
	s := m.proxyLinkedState
	if s.cols <= 0 || s.rows <= 0 || len(s.pool) == 0 {
		m.drawProxyPopup(b)
		return
	}
	r := m.proxyPopupRect.Intersect(b.Rect())
	if r.W < 10 || r.H < 5 {
		return
	}
	pos := m.proxyLinkedCurX*s.rows + m.proxyLinkedCurY
	st := m.linkedGroupSummary(s.pool, pos, s.cols*s.rows)
	if st.count == 0 {
		return
	}
	hasIPv6, hasUDP := m.linkedAvailableMaps()
	idRange := fmt.Sprintf("#%d", st.firstID)
	if st.lastID != st.firstID {
		idRange = fmt.Sprintf("#%d..#%d", st.firstID, st.lastID)
	}
	maxInner := r.W - 2
	lines := []string{
		fmt.Sprintf("Group [%d,%d]  %s  (%d proxies)", m.proxyLinkedCurX, m.proxyLinkedCurY, idRange, st.count),
	}
	healthLine := fmt.Sprintf("Health: %d up, %d dead, %d drop, %d conn, %d park", st.up, st.dead, st.degraded, st.connecting, st.parked)
	if tui.StringWidth(healthLine) > maxInner {
		lines = append(lines,
			fmt.Sprintf("Health: %d up, %d dead, %d drop", st.up, st.dead, st.degraded),
			fmt.Sprintf("  conn %d, park %d", st.connecting, st.parked),
		)
	} else {
		lines = append(lines, healthLine)
	}
	if hasIPv6 {
		v6Line := fmt.Sprintf("IPv6: %d yes (%d udp6 ok, %d no, %d unch), %d no, %d unk, %d unp",
			st.v6Yes, st.v6UDPYes, st.v6UDPNo, st.v6UDPUnch, st.v6No, st.v6Unknown, st.v6NotProbed)
		if tui.StringWidth(v6Line) > maxInner {
			lines = append(lines,
				fmt.Sprintf("IPv6: %d yes (%d udp6 ok, %d no, %d unch)", st.v6Yes, st.v6UDPYes, st.v6UDPNo, st.v6UDPUnch),
				fmt.Sprintf("  %d no, %d unk, %d unp", st.v6No, st.v6Unknown, st.v6NotProbed),
			)
		} else {
			lines = append(lines, v6Line)
		}
	}
	if hasUDP {
		lines = append(lines, fmt.Sprintf("UDP: %d ok, %d fail, %d unk, %d unch",
			st.udpOK, st.udpFail, st.udpUnknown, st.udpUnch))
	}
	lines = append(lines, "Shared location does not prove shared identity.")

	// Add up to 2 notable member rows when height allows (IPv6 UDP ok first,
	// then IPv6 yes, then worst health).
	if r.H-2 > len(lines) {
		start, end := linkedGroupRange(len(s.pool), pos, s.cols*s.rows)
		members := append([]proxyCell(nil), s.pool[start:end]...)
		sort.SliceStable(members, func(i, j int) bool {
			li, ri := m.proxyIPv6ClassFor(members[i]), m.proxyIPv6ClassFor(members[j])
			if li != ri {
				return li > ri
			}
			return proxyCellSeverity(members[i].state) > proxyCellSeverity(members[j].state)
		})
		limit := min(2, r.H-2-len(lines))
		for i := 0; i < len(members) && i < limit; i++ {
			c := members[i]
			udpTxt := "?"
			if d, ok := m.proxyDetail[c.index]; ok {
				udpTxt = proxyUDPDisplay(d.UDP)
			}
			row := fmt.Sprintf("proxy[%d] %s  udp %s  %s", c.index, proxyCellStateName(c.state), udpTxt, m.proxyIPv6Compact(c.index))
			lines = append(lines, row)
		}
	}

	// When the full summary does not fit, use a compact layout that still
	// shows health, IPv6, UDP and the identity disclaimer in the available rows.
	if r.H-2 > 0 && len(lines) > r.H-2 {
		compact := []string{
			fmt.Sprintf("G[%d,%d] %s (%d)  H:%du %dd %ddr %dc %dp",
				m.proxyLinkedCurX, m.proxyLinkedCurY, idRange, st.count,
				st.up, st.dead, st.degraded, st.connecting, st.parked),
		}
		if hasIPv6 {
			compact = append(compact, fmt.Sprintf("v6: %dy(%dok %dno %du) %dn %d? %d-",
				st.v6Yes, st.v6UDPYes, st.v6UDPNo, st.v6UDPUnch, st.v6No, st.v6Unknown, st.v6NotProbed))
		}
		if hasUDP {
			compact = append(compact, fmt.Sprintf("udp: %dok %dfail %d? %du",
				st.udpOK, st.udpFail, st.udpUnknown, st.udpUnch))
		}
		compact = append(compact, "Shared location does not prove shared identity.")
		lines = compact
	}

	w := 0
	for _, line := range lines {
		w = max(w, tui.StringWidth(line))
	}
	w, h := min(r.W, w+2), min(r.H, len(lines)+2)
	x := r.X + (r.W-w)/2
	y := r.Y + (r.H-h)/2
	panel := b.Sub(tui.Rect{X: x, Y: y, W: w, H: h})
	panel.Fill(panel.Rect(), ' ', tui.Style{})
	in := tui.DrawBox(panel, "Group", m.theme.Frame, m.theme.Border, m.theme.Accent, m.theme.ASCII)
	for i, line := range lines {
		if i >= in.Height() {
			break
		}
		in.Put(tui.Truncate(line, in.Width(), m.theme.ASCII), 0, i, tui.Style{})
	}
}
