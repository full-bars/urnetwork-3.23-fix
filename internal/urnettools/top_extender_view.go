package urnettools

import (
	"strings"

	"github.com/urnetwork/connect/internal/tui"
)

// top_extender_view.go is how the Extender rows stay readable where they do not
// fit: hovering a cut row shows it whole, the wheel scrolls rows below the box,
// the pop-out wraps long rows, and the Bytes page lists every status row.

// topExtenderCut is one row of the Extender box whose value did not fit, with
// the screen row it is drawn on.
type topExtenderCut struct {
	y    int
	text string
}

// wrapFull breaks text into lines of at most width cells and drops nothing. It
// breaks at spaces, and inside a word only when the word alone is too long.
func wrapFull(text string, width int) []string {
	if width < 1 {
		return nil
	}
	var lines []string
	cur := ""
	for _, word := range strings.Fields(text) {
		if cur != "" && tui.StringWidth(cur+" "+word) <= width {
			cur += " " + word
			continue
		}
		if cur != "" {
			lines = append(lines, cur)
		}
		cur = ""
		for _, r := range word {
			if cur != "" && tui.StringWidth(cur+string(r)) > width {
				lines = append(lines, cur)
				cur = ""
			}
			cur += string(r)
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	return lines
}

// drawExtender draws the Extender box. Rows past the bottom are reached with
// the wheel, and a row too long for the box is kept for the hover tip.
func (m *topModel) drawExtender(b *tui.Buffer) {
	th := m.theme
	rows := extenderBoxRowsForHeight(m.extender, m.now(), th.ASCII, b.Height())
	if len(rows) == 0 {
		b.Put("no data", 0, 0, th.Dim)
		return
	}
	// Unscrolled, the box keeps one row for each carrier. Scrolling walks the
	// whole list.
	all := extenderBoxRowsForHeight(m.extender, m.now(), th.ASCII, -1)
	m.extScrollMax = max(0, len(all)-b.Height())
	m.extScroll = min(max(m.extScroll, 0), m.extScrollMax)
	if m.extScroll > 0 {
		rows = all[m.extScroll:]
	}
	for y, row := range rows {
		if y >= b.Height() {
			return
		}
		col := 8
		if len(row.key) >= col {
			col = len(row.key) + 1
		}
		m.kvAt(b, col, y, row.key, row.value, m.style(row.level))
		if tui.StringWidth(row.value) > b.Width()-col {
			m.extCuts = append(m.extCuts, topExtenderCut{m.extRect.Y + y, strings.TrimSpace(row.key) + "  " + row.value})
		}
	}
}

// extenderTipAt is the screen row of the cut Extender row under the pointer,
// or -1.
func (m *topModel) extenderTipAt(x, y int) int {
	r := m.extRect
	if x < r.X || x >= r.X+r.W {
		return -1
	}
	for _, c := range m.extCuts {
		if c.y == y {
			return y
		}
	}
	return -1
}

// drawExtenderTip shows the whole of the hovered row in a small box under it,
// or over it when there is no room below. The box grows to the left, so it can
// be wider than the side column.
func (m *topModel) drawExtenderTip(b *tui.Buffer) {
	text := ""
	for _, c := range m.extCuts {
		if c.y == m.extTipY {
			text = c.text
		}
	}
	if text == "" {
		return
	}
	th := m.theme
	w := min(tui.StringWidth(text)+2, b.Width())
	lines := wrapFull(text, w-2)
	h := len(lines) + 2
	y := m.extTipY + 1
	if y+h > b.Height() {
		y = max(0, m.extTipY-h)
	}
	x := max(0, min(m.extRect.X+m.extRect.W+1, b.Width())-w)
	box := b.Sub(tui.Rect{X: x, Y: y, W: w, H: h})
	in := tui.DrawBox(box, "", th.Frame, th.Border, th.Accent, th.ASCII)
	in.Fill(in.Rect(), ' ', tui.Style{})
	for i, line := range lines {
		in.Put(line, 0, i, tui.Style{})
	}
}

// extenderStatusRows is every Extender row except the byte rows,
// which the Bytes page already draws.
func extenderStatusRows(m *topModel) []topExtenderRow {
	r := m.extender
	r.CarrierBytes = nil
	r.ServiceBytes = nil
	return extenderBoxRowsFor(r, m.now(), m.theme.ASCII)
}

// drawBytesExtenderStatus lists the Extender status from row y down, whole
// lines only. A wide page uses two columns.
func (m *topModel) drawBytesExtenderStatus(box *tui.Buffer, y int) {
	th := m.theme
	w, h := box.Width(), box.Height()
	if !m.hasExtender() || y >= h-1 || w < 20 {
		return
	}
	rows := extenderStatusRows(m)
	if len(rows) == 0 {
		return
	}
	box.Put("Extender status", 0, y, th.Accent)
	y++

	const keyW = 9
	cols, colW := 1, w
	if w >= 100 {
		cols, colW = 2, (w-2)/2
	}
	type line struct {
		key, value string
		level      topLevel
	}
	var lines []line
	for _, row := range rows {
		for i, part := range wrapFull(row.value, colW-keyW) {
			key := ""
			if i == 0 {
				key = row.key
			}
			lines = append(lines, line{key, part, row.level})
		}
	}
	perCol := (len(lines) + cols - 1) / cols
	room := h - y
	hidden := 0
	if perCol > room {
		perCol = max(0, room-1)
		hidden = len(lines) - perCol*cols
	}
	for i, l := range lines {
		col := i / max(perCol, 1)
		if perCol == 0 || col >= cols {
			break
		}
		x, ly := col*(colW+2), y+i%perCol
		box.Put(l.key, x, ly, th.Dim)
		box.Put(l.value, x+keyW, ly, m.style(l.level))
	}
	if hidden > 0 {
		box.Put(tui.Truncate("more rows: make the terminal taller", w, th.ASCII), 0, y+perCol, th.Dim)
	}
}
