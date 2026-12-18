package urnettools

import (
	"math"
	"strings"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// flowReading is the billable rate pair the Lanes page draws, with the state
// the lanes need: stale data and a rate that is known to be zero.
type flowReading struct {
	out, back float64
	known     bool
	stale     bool
	connStale bool
}

func (m *topModel) flowReading() flowReading {
	r := flowReading{}
	up, down, _, _, newest, _, ok := m.directionData(true)
	// History whose newest sample is older than the graph window is not current,
	// as on the remote panel, even when the provider keeps answering.
	if ok && len(up) > 0 && len(down) > 0 && m.now().Sub(newest) < m.remoteWindow() {
		r.known = true
		r.out, r.back = remoteAverage(up), remoteAverage(down)
	}
	r.connStale = m.snap == nil || m.conn == topDisconnected || (!m.snapAt.IsZero() && m.now().Sub(m.snapAt) > 3*max(m.interval, time.Second))
	r.stale = r.connStale || !r.known
	return r
}

// flowGeo is the column layout of the wide Lanes page: two end boxes and the
// host box between them.
type flowGeo struct{ lw, hx, hw, rx int }

func flowGeometry(w int) flowGeo {
	lw := 20
	hw := 28
	if w >= 110 {
		hw = 31
	}
	return flowGeo{lw: lw, hx: (w - hw) / 2, hw: hw, rx: w - lw}
}

func (m *topModel) flowGlyphs() (track, head, dot, headL string) {
	if m.theme.ASCII {
		return "-", ">", "*", "<"
	}
	return "─", "▶", "●", "◀"
}

func flowCentered(in *tui.Buffer, text string, x, w, y int, st tui.Style, ascii bool) {
	text = tui.Truncate(text, w, ascii)
	in.Put(text, x+max((w-tui.StringWidth(text))/2, 0), y, st)
}

// flowEndpoint draws a rounded box of height h with a title row and plain
// lines under it.
func (m *topModel) flowEndpoint(in *tui.Buffer, x, y, w, h int, title string, lines []string, titleStyle tui.Style) {
	th := m.theme
	box := tui.DrawBox(in.Sub(tui.Rect{X: x, Y: y, W: w, H: h}), "", th.Frame, th.Border, th.Accent, th.ASCII)
	flowCentered(box, title, 0, box.Width(), 0, titleStyle, th.ASCII)
	for i, line := range lines {
		flowCentered(box, line, 0, box.Width(), 1+i, th.Dim, th.ASCII)
	}
}

// flowLane draws one lane from x0 to x1 on row y. dir is 1 for left to right
// and -1 for right to left. The dots follow the rate on the panel level scale
// and move with the model clock. A known zero rate keeps one arrowhead. Stale
// data draws still dim dots.
func (m *topModel) flowLane(in *tui.Buffer, x0, x1, y int, rate float64, stale bool, dir int, style tui.Style) {
	th := m.theme
	n := x1 - x0 + 1
	if n < 3 {
		return
	}
	track, head, dot, headL := m.flowGlyphs()
	in.Put(strings.Repeat(track, n), x0, y, th.Border)
	headX, arrow := x1, head
	if dir < 0 {
		headX, arrow = x0, headL
	}
	cell := func(i int) int {
		if dir < 0 {
			return x1 - i
		}
		return x0 + i
	}
	if stale {
		in.Put(arrow, headX, y, th.Dim)
		for i := 1; i <= 5; i++ {
			in.Put(dot, cell(i*(n-1)/6), y, th.Dim)
		}
		return
	}
	in.Put(arrow, headX, y, style)
	if rate <= 0 {
		return
	}
	level := panelLevel(rate / 1048576)
	count := min(2+int(math.Round(level*float64(n)/4)), (n-1)/2)
	if count < 1 {
		return
	}
	spacing := float64(n-1) / float64(count)
	speed := 3 + level*12
	offset := math.Mod(float64(m.now().UnixMilli())/1000*speed, spacing)
	for i := 0; i < count; i++ {
		c := int(float64(i)*spacing + offset)
		if c >= n-1 {
			continue
		}
		in.Put(dot, cell(c), y, style)
	}
}

func flowPaid(name string, v float64, stale bool) string {
	if stale {
		return name + " no data"
	}
	return name + " " + tui.Rate(v) + " paid"
}

func flowRate(v float64, stale bool) string {
	if stale {
		return "no data"
	}
	return tui.Rate(v)
}

// flowWideHeight is the inner height the wide page needs. The gold lanes start
// at row 12 and grow with the carriers. The info areas start one row below
// them and take 11 rows, the CPU list being the tallest. The host box needs one
// more row below the list for its bottom border.
func (m *topModel) flowWideHeight() int {
	shown := min(len(m.flowCarriers()), flowMaxCarrierPairs)
	return 12 + max(5, 2+2*shown) + 1 + 11 + 1
}

func (m *topModel) drawFlowPage(b *tui.Buffer, content tui.Rect) {
	th := m.theme
	in := tui.DrawBox(b.Sub(content), "Lanes", th.Frame, th.Border, th.Accent, th.ASCII)
	m.record("box:flow", content)
	w := in.Width()
	r := m.flowReading()
	if w < 100 || in.Height() < m.flowWideHeight() {
		m.drawFlowCompact(in, r)
		return
	}
	g := flowGeometry(w)
	in.Put(tui.Truncate("Reading guide: OUT = a user's request leaving this host for a website.  BACK = the reply returning to the user.", w-2, th.ASCII), 1, 0, th.Dim)
	in.Put(tui.Truncate("Green lanes are paid (billable). Gold lanes are relayed by extender, bytes only.", w-2, th.ASCII), 1, 1, th.Dim)
	const top = 3
	m.flowEndpoint(in, 0, top, g.lw, 5, "URNETWORK", []string{"users' traffic", "arrives here"}, th.Accent)
	m.flowEndpoint(in, g.rx, top, g.lw, 5, "THE INTERNET", []string{"websites, apps,", "games"}, th.Accent)
	m.drawFlowHost(in, g, r)
	goldBottom := m.drawFlowGold(in, g, 12, r)
	m.drawFlowInfo(in, g, goldBottom)
	lx0, lx1 := g.lw, g.rx-1
	m.flowLane(in, lx0, lx1, top+1, r.out, r.stale, 1, th.OK)
	m.flowLane(in, lx0, lx1, top+3, r.back, r.stale, -1, th.OK)
	labelW := max(g.hx-g.lw-3, 0)
	in.Put(tui.Truncate(flowPaid("OUT", r.out, r.stale), labelW, th.ASCII), g.lw+2, top, th.OK)
	in.Put(tui.Truncate(flowPaid("BACK", r.back, r.stale), labelW, th.ASCII), g.lw+2, top+4, th.OK)
	rightW := max(g.rx-g.hx-g.hw-3, 0)
	in.Put(tui.Truncate("to websites", rightW, th.ASCII), g.hx+g.hw+2, top, th.Dim)
	in.Put(tui.Truncate("from websites", rightW, th.ASCII), g.hx+g.hw+2, top+4, th.Dim)
}

// drawFlowHost draws the middle box. It starts empty and grows as the page
// gains rows.
func (m *topModel) drawFlowHost(in *tui.Buffer, g flowGeo, r flowReading) {
	th := m.theme
	box := tui.DrawBox(in.Sub(tui.Rect{X: g.hx, Y: 3, W: g.hw, H: max(in.Height()-3, 9)}), "", th.Frame, th.Border, th.Accent, th.ASCII)
	flowCentered(box, "THIS HOST", 0, box.Width(), 1, th.Accent, th.ASCII)
	m.flowBar(box, 0, box.Width(), 6, r)
}

// flowVerdict names the balance of the two paid directions. Two rates within
// 15 percent of their sum are balanced.
func flowVerdict(out, back float64, stale bool) string {
	total := out + back
	switch {
	case stale:
		return "no data"
	case total <= 0 || math.Abs(back-out)/total < .15:
		return "balanced"
	case out > back:
		return "mostly OUT to the internet"
	default:
		return "mostly BACK to users"
	}
}

// flowBar draws the balance bar into b at row y, spanning x to x+w. OUT sits
// at the left end and BACK at the right end. The filled part grows from the
// centre mark to the left for OUT and to the right for BACK, on the panel
// level scale. The verdict goes on the next row.
func (m *topModel) flowBar(b *tui.Buffer, x, w, y int, r flowReading) {
	th := m.theme
	track := w - 9
	if track%2 == 0 {
		track--
	}
	if track < 5 {
		return
	}
	half := track / 2
	start := x + (w-(track+9))/2 + 4
	mid := start + half
	line, fill, centre := "─", "▬", "┃"
	if th.ASCII {
		line, fill, centre = "-", "=", "|"
	}
	b.Put("OUT", start-4, y, th.OK)
	b.Put("BACK", start+track+1, y, th.Graph)
	b.Put(strings.Repeat(line, track), start, y, th.Border)
	if !r.stale {
		lo := int(math.Round(panelLevel(r.out/1048576) * float64(half)))
		hi := int(math.Round(panelLevel(r.back/1048576) * float64(half)))
		b.Put(strings.Repeat(fill, lo), mid-lo, y, th.OK)
		b.Put(strings.Repeat(fill, hi), mid+1, y, th.Graph)
	}
	b.Put(centre, mid, y, th.Dim)
	style := th.Accent
	if r.stale {
		style = th.Warn
	}
	flowCentered(b, flowVerdict(r.out, r.back, r.stale), x, w, y+1, style, th.ASCII)
}

// flowCompactHostHeadingWidth is the narrowest width that keeps THIS HOST
// between URNETWORK and THE INTERNET on the first row without touching either.
const flowCompactHostHeadingWidth = 37

// drawFlowCompact is the narrow layout: one column with the lanes.
func (m *topModel) drawFlowCompact(in *tui.Buffer, r flowReading) {
	th := m.theme
	w := in.Width()
	if w < 20 || in.Height() < 8 {
		in.Put("Lanes need more room", 0, 0, th.Dim)
		return
	}
	// Each label gets its own cells. A heading or note that does not fit beside
	// its neighbour moves to a free row, or is left out when no row is free.
	const urnet, host, inet = "URNETWORK", "THIS HOST", "THE INTERNET"
	in.Put(urnet, 1, 0, th.Accent)
	switch {
	case w >= flowCompactHostHeadingWidth:
		flowCentered(in, host, 0, w, 0, th.Accent, th.ASCII)
		in.Put(inet, w-len(inet)-1, 0, th.Accent)
	case w >= 1+len(urnet)+1+len(inet)+1:
		in.Put(inet, w-len(inet)-1, 0, th.Accent)
	default:
		in.Put(inet, max(w-len(inet)-1, 1), 3, th.Accent)
	}
	const outNote, backNote = "requests to websites", "replies from websites"
	outText, backText := flowPaid("OUT", r.out, r.stale), flowPaid("BACK", r.back, r.stale)
	in.Put(outText, 1, 1, th.OK)
	switch {
	case 1+len(outText)+1+len(outNote)+1 <= w:
		in.Put(outNote, w-len(outNote)-1, 1, th.Dim)
	case w >= 24:
		in.Put(tui.Truncate(outNote, w-2, th.ASCII), 1, 3, th.Dim)
	}
	m.flowLane(in, 1, w-2, 2, r.out, r.stale, 1, th.OK)
	m.flowLane(in, 1, w-2, 4, r.back, r.stale, -1, th.OK)
	in.Put(backText, 1, 5, th.OK)
	switch {
	case 1+len(backText)+1+len(backNote)+1 <= w:
		in.Put(backNote, w-len(backNote)-1, 5, th.Dim)
	case w >= 24:
		in.Put(tui.Truncate(backNote, w-2, th.ASCII), 1, 6, th.Dim)
	}
	m.flowBar(in, 1, w-2, 7, r)
	m.drawFlowGoldCompact(in, 10, r)
	m.drawFlowCompactInfo(in, 15)
}

func (m *topModel) flowPlatformRates() (string, string, string, string) {
	prev, cur, ok := m.transportsHistory.window()
	if !ok || cur.at <= prev.at {
		return "-", "-", "-", "-"
	}
	seconds := float64(cur.at-prev.at) / float64(time.Second)
	// A transport with a missing counter or a counter that went backwards has
	// no rate. H1 is the sum of its two transports, as on the Gauges page, so
	// it shows "-" only when neither has a rate.
	rate := func(before, after *LiveTransport) (rx, tx float64, ok bool) {
		if before == nil || after == nil || after.BytesRx < before.BytesRx || after.BytesTx < before.BytesTx {
			return 0, 0, false
		}
		return float64(after.BytesRx-before.BytesRx) / seconds, float64(after.BytesTx-before.BytesTx) / seconds, true
	}
	text := func(rx, tx float64, ok bool) (string, string) {
		if !ok {
			return "-", "-"
		}
		return tui.Rate(rx), tui.Rate(tx)
	}
	wsRx, wsTx, wsOK := rate(prev.transports.H1WebSocket, cur.transports.H1WebSocket)
	plusRx, plusTx, plusOK := rate(prev.transports.H1Plus, cur.transports.H1Plus)
	h1rx, h1tx := text(wsRx+plusRx, wsTx+plusTx, wsOK || plusOK)
	h3rx, h3tx := text(rate(prev.transports.H3, cur.transports.H3))
	return h1rx, h1tx, h3rx, h3tx
}
