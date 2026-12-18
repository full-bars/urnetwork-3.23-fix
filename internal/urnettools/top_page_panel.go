package urnettools

import (
	"fmt"
	"math"
	"math/bits"
	"strings"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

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
	for i, x := range centers {
		in.Put(labels[i], x-len(labels[i])/2, 1, styles[i])
		cx, cy := float64(x*2), 18.0
		canvas.arc(cx, cy, radius, 0, 1, th.Dim)
		canvas.arc(cx, cy, radius, 0, vals[i], styles[i])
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
	for i, x := range centers {
		for _, tick := range panelTicks(i == 1) {
			px, py := panelPoint(float64(x*2), 18, radius+9, tick.fraction)
			in.Put(tick.label, int(math.Round(px/2-float64(len(tick.label))/2)), int(math.Floor(py/4)), th.Dim)
		}
	}
	m.systemText(in, 9, "CPU split by subsystem: not available yet", th.Dim)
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
		y := 14 + i
		label := fmt.Sprintf("Extender %s  %s/s ", row.name, tui.Bytes(float64(row.value)))
		if !m.hasExtender() {
			label = "Extender " + row.name + "  unavailable "
		}
		in.Put(label, 0, y, th.Warn)
		width := min(20, max(0, w-len(label)))
		in.Put(strings.Repeat(bar, int(math.Round(panelLevel(float64(row.value)/1e6)*float64(width)))), len(label), y, th.Warn)
	}
	link := "Link H1/H3: unavailable"
	if _, live, _, _, ok := m.transportsData(); ok && live != nil {
		counts := func(ts ...*LiveTransport) string {
			var n int64
			found := false
			for _, t := range ts {
				if t != nil && t.Up != nil {
					n += *t.Up
					found = true
				}
			}
			if !found {
				return "-"
			}
			return fmt.Sprint(n)
		}
		link = "Link connections H1 " + counts(live.H1WebSocket, live.H1Plus) + "  H3 " + counts(live.H3)
	}
	m.systemText(in, 16, link, th.Dim)
	sockets := "Socket RX/TX: unavailable"
	if available {
		sockets = fmt.Sprintf("Socket RX %s/s  TX %s/s", tui.Bytes(rx), tui.Bytes(tx))
	}
	m.systemText(in, 17, sockets+"  Coverage incomplete", th.Dim)
}
