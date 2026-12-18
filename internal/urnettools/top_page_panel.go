package urnettools

import (
	"fmt"
	"math"
	"math/bits"
	"strings"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// panelCPUWindow mirrors the optional cpu_window control response.
type panelCPUWindow struct {
	State     string        `json:"state"`
	AgeMS     int           `json:"age_ms"`
	Samples   int           `json:"samples"`
	Lost      int           `json:"lost"`
	Truncated bool          `json:"truncated"`
	Rows      []panelCPURow `json:"rows"`
}
type panelCPURow struct {
	Class  string `json:"class"`
	Tenths int    `json:"tenths"`
}
type panelCPUSource interface {
	FetchCPUWindow(Provider) (*panelCPUWindow, error)
}

func panelCPUValidState(state string) bool {
	switch state {
	case "ok", "warming", "busy", "unavailable":
		return true
	default:
		return false
	}
}

func panelCPUFixture() *panelCPUWindow {
	return &panelCPUWindow{State: "ok", Samples: 280, Rows: []panelCPURow{{"h3", 250}, {"h1", 40}, {"tls", 120}, {"proxy_dial", 30}, {"extender", 20}, {"contracts", 30}, {"gc", 70}, {"idle", 310}, {"other", 130}}}
}

var panelCPUClasses = []struct {
	key, name string
	color     tui.Color
}{
	{"h3", "H3", tui.RGB(255, 122, 144)}, {"h1", "H1", tui.RGB(255, 157, 108)}, {"tls", "TLS", tui.RGB(224, 124, 255)},
	{"proxy_dial", "Proxy dial", tui.RGB(143, 220, 122)}, {"extender", "Extender", tui.RGB(242, 193, 78)}, {"contracts", "Contracts", tui.RGB(79, 209, 184)},
	{"gc", "GC", tui.RGB(183, 156, 255)}, {"other", "Other", tui.RGB(154, 167, 189)}, {"idle", "Idle", tui.RGB(59, 69, 88)},
}

func panelCPUValue(w *panelCPUWindow, key string) int {
	if w == nil {
		return 0
	}
	for _, row := range w.Rows {
		if row.Class == key {
			return max(0, row.Tenths)
		}
	}
	return 0
}

func panelLampStates(stale bool, w *panelCPUWindow, extenderBps uint64, busy float64) [6]bool {
	valid := !stale && w != nil && w.State == "ok"
	return [6]bool{stale, true, valid && panelCPUValue(w, "gc") >= 90,
		!stale && extenderBps > 100000, busy > .85,
		valid && panelCPUValue(w, "idle") < 150}
}
func panelCPUStatus(w *panelCPUWindow) string {
	if w == nil {
		return "CPU split by subsystem: unavailable on this provider"
	}
	switch w.State {
	case "ok":
		return ""
	case "warming":
		return "Collecting"
	case "busy":
		return "Profiler busy"
	default:
		return "CPU split by subsystem: unavailable on this provider"
	}
}

func panelLevel(mbs float64) float64 {
	return math.Min(1, math.Pow(math.Max(0, mbs)/40, .4))
}

func panelAngle(f float64) float64 { return (135 + 270*f) * math.Pi / 180 }

type panelDot struct {
	mask  uint8
	style tui.Style
}

type panelCanvas struct {
	b    *tui.Buffer
	dots map[[2]int]panelDot
}

func (c *panelCanvas) dot(x, y int, style tui.Style) {
	if x < 0 || y < 0 || x >= c.b.Width()*2 || y >= c.b.Height()*4 {
		return
	}
	key := [2]int{x / 2, y / 4}
	d := c.dots[key]
	d.mask |= [2][4]uint8{{1, 2, 4, 64}, {8, 16, 32, 128}}[x%2][y%4]
	d.style = style
	c.dots[key] = d
}

func (c *panelCanvas) arc(cx, cy, radius float64, start, end float64, style tui.Style) {
	for i := 0; i <= 240; i++ {
		f := start + (end-start)*float64(i)/240
		a := panelAngle(f)
		c.dot(int(math.Round(cx+radius*math.Cos(a))), int(math.Round(cy+radius*math.Sin(a)*1.1)), style)
	}
}

func panelPoint(cx, cy, radius, fraction float64) (float64, float64) {
	a := panelAngle(fraction)
	return cx + radius*math.Cos(a), cy + radius*math.Sin(a)*1.1
}

type panelTick struct {
	fraction float64
	label    string
}

func panelTicks(cpu bool) []panelTick {
	if cpu {
		return []panelTick{{0, "0"}, {.25, "25"}, {.5, "50"}, {.75, "75"}, {1, "100"}}
	}
	return []panelTick{{0, "0"}, {panelLevel(1), "1"}, {panelLevel(5), "5"}, {panelLevel(10), "10"}, {panelLevel(20), "20"}, {1, "40"}}
}

func (c *panelCanvas) line(x0, y0, x1, y1 float64, style tui.Style) {
	n := max(1, int(math.Ceil(math.Max(math.Abs(x1-x0), math.Abs(y1-y0)))))
	for i := 0; i <= n; i++ {
		f := float64(i) / float64(n)
		c.dot(int(math.Round(x0+(x1-x0)*f)), int(math.Round(y0+(y1-y0)*f)), style)
	}
}

func (c *panelCanvas) flush(ascii bool) {
	for p, d := range c.dots {
		if c.b.Cell(p[0], p[1]).Rune != ' ' {
			continue
		}
		r := rune(0x2800 + int(d.mask))
		if ascii {
			r = '.'
			if bits.OnesCount8(d.mask) >= 3 {
				r = '*'
			}
		}
		c.b.Set(p[0], p[1], tui.Cell{Rune: r, Style: d.style})
	}
}

func (m *topModel) panelPageAvailable(content tui.Rect) bool { return m.systemPageAvailable(content) }

func (m *topModel) drawPanelPage(b *tui.Buffer, content tui.Rect) {
	th := m.theme
	in := tui.DrawBox(b.Sub(content), "Panel", th.Frame, th.Border, th.Accent, th.ASCII)
	m.record("box:panel", content)
	w := in.Width()
	if w < 30 || in.Height() < 14 {
		m.systemText(in, 0, "Panel needs more room", th.Dim)
		return
	}
	var out, back, rx, tx float64
	available := m.directionAvailable()
	if available {
		d := m.snap.Traffic.Directions
		out, back, rx, tx = d.BillableTx.NowBps, d.BillableRx.NowBps, d.TotalRx.NowBps, d.TotalTx.NowBps
	}
	busy, cpuOK := 0.0, len(m.host.cpu) > 0 && m.snap != nil && m.snap.Resources.Host != nil
	if cpuOK {
		busy = m.host.cpu[len(m.host.cpu)-1]
	}
	stale := m.snap == nil || m.conn == topDisconnected || (!m.snapAt.IsZero() && m.now().Sub(m.snapAt) > 3*max(m.interval, time.Second))
	if stale {
		m.systemText(in, 0, "STALE DATA", th.Warn)
	} else {
		m.systemText(in, 0, "OUT: request to website   BACK: reply to user", th.Dim)
	}
	centers := []int{w / 6, w / 2, 5 * w / 6}
	labels := []string{"OUT", "CPU BUSY", "BACK"}
	styles := []tui.Style{th.OK, th.Accent, th.Graph}
	if m.panelCPU != nil && m.panelCPU.State == "ok" {
		busy = math.Max(0, math.Min(1, 1-float64(panelCPUValue(m.panelCPU, "idle"))/1000))
		cpuOK = true
	}
	vals := []float64{panelLevel(out / 1e6), math.Min(1, math.Max(0, busy)), panelLevel(back / 1e6)}
	texts := []string{"-", "-", "-"}
	if available {
		texts[0], texts[2] = fmt.Sprintf("%.1f MB/s", out/1e6), fmt.Sprintf("%.1f MB/s", back/1e6)
	}
	if cpuOK {
		texts[1] = systemPercent(busy)
	}
	canvas := panelCanvas{b: in, dots: make(map[[2]int]panelDot)}
	radius := math.Min(float64(w)/4, 14)
	compact := in.Height() < 22 || w < 90
	if compact {
		radius = 10
	}
	for i, x := range centers {
		in.Put(labels[i], x-len(labels[i])/2, 1, styles[i])
		cx, cy := float64(x*2), 18.0
		canvas.arc(cx, cy, radius, 0, 1, th.Dim)
		if i == 1 && m.panelCPU != nil && m.panelCPU.State == "ok" {
			start := 0.0
			for _, class := range panelCPUClasses {
				if class.key == "idle" {
					continue
				}
				end := math.Min(vals[i], start+float64(panelCPUValue(m.panelCPU, class.key))/1000)
				if end > start {
					canvas.arc(cx, cy, radius, start, end, th.Accent.Fg(class.color))
				}
				start = end
			}
		} else {
			canvas.arc(cx, cy, radius, 0, vals[i], styles[i])
		}
		for _, tick := range panelTicks(i == 1) {
			x0, y0 := panelPoint(cx, cy, radius+2, tick.fraction)
			x1, y1 := panelPoint(cx, cy, radius+5, tick.fraction)
			canvas.line(x0, y0, x1, y1, th.Dim)
		}
		nx, ny := panelPoint(cx, cy, radius*.78, vals[i])
		canvas.line(cx, cy, nx, ny, th.Accent)
		if i == 1 {
			canvas.arc(cx, cy, radius+2, .85, 1, th.Bad)
		}
		in.Put(texts[i], x-len(texts[i])/2, 5, styles[i])
	}
	canvas.flush(th.ASCII)
	if stale {
		m.systemText(in, 0, "STALE DATA", th.Warn)
	} else {
		m.systemText(in, 0, "OUT: request to website   BACK: reply to user", th.Dim)
	}
	for i, x := range centers {
		in.Put(labels[i], x-len(labels[i])/2, 1, styles[i])
	}
	for i, x := range centers {
		for _, tick := range panelTicks(i == 1) {
			px, py := panelPoint(float64(x*2), 18, radius+9, tick.fraction)
			in.Put(tick.label, int(math.Round(px/2-float64(len(tick.label))/2)), int(math.Floor(py/4)), th.Dim)
		}
	}
	if status := panelCPUStatus(m.panelCPU); status != "" {
		m.systemText(in, 9, status, th.Dim)
	} else {
		width := max(1, w/5)
		for i, class := range panelCPUClasses {
			x, y := (i%5)*width, 9+i/5
			text := fmt.Sprintf("%4.1f%% %s", float64(panelCPUValue(m.panelCPU, class.key))/10, class.name)
			in.Put(text, x, y, th.Accent.Fg(class.color))
		}
	}
	mid, half := w/2, min(w/2-3, 34)
	bar, empty := "█", "─"
	if th.ASCII {
		bar, empty = "=", "-"
	}
	in.Put(strings.Repeat(empty, 2*half+1), mid-half, 11, th.Dim)
	if available {
		left, right := int(math.Round(vals[0]*float64(half))), int(math.Round(vals[2]*float64(half)))
		in.Put(strings.Repeat(bar, left), mid-left, 11, th.OK)
		in.Put(strings.Repeat(bar, right), mid+1, 11, th.Graph)
	}
	in.Put("|", mid, 11, th.Accent)
	in.Put("40 MB/s OUT", mid-half, 12, th.Dim)
	in.Put("0", mid, 12, th.Dim)
	in.Put("BACK 40 MB/s", mid+half-12, 12, th.Dim)
	var ein, eout uint64
	for _, c := range m.extender.CarrierBytes {
		ein += c.RateInBps
		eout += c.RateOutBps
	}
	for i, row := range []struct {
		name  string
		value uint64
	}{{"IN from clients", ein}, {"OUT to clients", eout}} {
		if compact {
			break
		}
		y := 14 + i
		label := fmt.Sprintf("Extender %s  %s/s ", row.name, tui.Bytes(float64(row.value)))
		if !m.hasExtender() {
			label = "Extender " + row.name + "  unavailable "
		}
		in.Put(label, 0, y, th.Warn)
		width := min(20, max(0, w-len(label)))
		in.Put(strings.Repeat(bar, int(math.Round(panelLevel(float64(row.value)/1e6)*float64(width)))), len(label), y, th.Warn)
	}
	if compact {
		text := fmt.Sprintf("Extender IN %s/s  OUT %s/s  relayed by extender, bytes only", tui.Bytes(float64(ein)), tui.Bytes(float64(eout)))
		if !m.hasExtender() {
			text = "Extender IN / OUT unavailable  relayed by extender, bytes only"
		}
		m.systemText(in, 14, text, th.Warn)
	}
	lamps := panelLampStates(stale, m.panelCPU, ein+eout, busy)
	names := []string{"STALE DATA", "COVERAGE", "GC HIGH", "EXTENDER ACTIVE", "CPU HIGH", "IDLE LOW"}
	lampY, tripY, socketY := 17, 19, 20
	if compact {
		names = []string{"STALE", "COVERAGE", "GC", "EXT", "CPU HI", "IDLE LOW"}
		lampY, tripY, socketY = 15, 16, 17
	}
	x := 0
	for i, name := range names {
		style, mark := th.Dim, "."
		if lamps[i] {
			style, mark = th.Warn, "*"
		}
		text := mark + " " + name + "  "
		in.Put(text, x, lampY, style)
		x += len(text)
	}
	link := "TRIP  LINK H1 - / -  H3 - / -"
	if prev, cur, ok := m.transportsHistory.window(); ok && cur.at > prev.at {
		seconds := float64(cur.at-prev.at) / float64(time.Second)
		rate := func(a, b *LiveTransport) (float64, float64) {
			if a == nil || b == nil || b.BytesRx < a.BytesRx || b.BytesTx < a.BytesTx {
				return 0, 0
			}
			return float64(b.BytesRx-a.BytesRx) / seconds, float64(b.BytesTx-a.BytesTx) / seconds
		}
		h1rx, h1tx := rate(prev.transports.H1WebSocket, cur.transports.H1WebSocket)
		prx, ptx := rate(prev.transports.H1Plus, cur.transports.H1Plus)
		h3rx, h3tx := rate(prev.transports.H3, cur.transports.H3)
		link = fmt.Sprintf("TRIP  LINK H1 %s/s / %s/s  H3 %s/s / %s/s", tui.Bytes(h1rx+prx), tui.Bytes(h1tx+ptx), tui.Bytes(h3rx), tui.Bytes(h3tx))
	}
	m.systemText(in, tripY, link, th.Dim)
	sockets := "      SOCKETS RX -  TX -"
	if available {
		sockets = fmt.Sprintf("      SOCKETS RX %s/s  TX %s/s", tui.Bytes(rx), tui.Bytes(tx))
	}
	m.systemText(in, socketY, sockets+"  coverage incomplete", th.Dim)
}
