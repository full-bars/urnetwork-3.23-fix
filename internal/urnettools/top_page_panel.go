package urnettools

import (
	"fmt"
	"math"
	"math/bits"
	"sort"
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

func panelCPUStyle(th tui.Theme, index int) tui.Style {
	if th.Name == "default" {
		return th.Accent.Fg(panelCPUClasses[index].color)
	}
	styles := []tui.Style{th.Bad, th.Warn, th.Accent, th.OK, th.Warn, th.Graph, th.Warn, th.Accent, th.Dim}
	return styles[index%len(styles)]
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
		!stale && extenderBps > 100000, !stale && busy > .85,
		valid && panelCPUValue(w, "idle") < 150}
}

// Gauges layouts. The full layout writes down to row 33 (the socket row), the
// compact one down to row 18 (the trip line), so each needs one row more.
const (
	panelFullRows    = 34
	panelCompactRows = 19
	panelFullWidth   = 90
)

// panelCompact picks the compact layout when the full one does not fit.
func panelCompact(rows, w int) bool { return rows < panelFullRows || w < panelFullWidth }

// panelCarrierBars sizes each of the two carrier bars so the whole row, with
// its values, unit and live count, fits in w cells. Bars shrink first and drop
// out when even the text alone is too wide to share the row with them.
func panelCarrierBars(w, n int, name string, c ExtenderCarrierBytes) int {
	text := fmt.Sprintf("%-8s IN  %.1f OUT  %.1f MiB/s %d live", name, float64(c.RateInBps)/1048576, float64(c.RateOutBps)/1048576, c.LiveConns)
	return max(0, min(n, (w-len([]rune(text)))/2))
}

// panelNeedle gives the needle position and whether it shows a live reading.
// The CPU dial reads from the provider window or the host CPU, so cpuOK says if
// either one has a measurement. A needle without one rests dimmed at zero.
func panelNeedle(stale, cpuDial, cpuOK bool, value float64) (float64, bool) {
	if stale || (cpuDial && !cpuOK) {
		return 0, false
	}
	return value, true
}

func (m *topModel) cpuStatus(w *panelCPUWindow) string {
	if w == nil {
		if m.panelCPUFailure != "" {
			return m.panelCPUFailure
		}
		if m.panelCPU != nil {
			return "Sample expired"
		}
	}
	return panelCPUStatus(w)
}

func panelCPUStatus(w *panelCPUWindow) string {
	if w == nil {
		return "Waiting for first sample"
	}
	switch w.State {
	case "ok":
		return ""
	case "warming":
		return "Collecting"
	case "busy":
		return "Profiler busy"
	default:
		return "Unavailable on this provider"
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
	th, cpu := m.theme, m.cpuWin()
	in := tui.DrawBox(b.Sub(content), "Gauges", th.Frame, th.Border, th.Accent, th.ASCII)
	m.record("box:panel", content)
	w := in.Width()
	if w < 30 || in.Height() < panelCompactRows {
		m.systemText(in, 0, "Gauges need more room", th.Dim)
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
		m.systemText(in, 0, "OUT = request to a website.  BACK = reply to the user.  Green and blue dials are paid.  Gold = relayed by extender.", th.Dim)
	}
	centers := []int{w / 6, w / 2, 5 * w / 6}
	labels := []string{"OUT", "CPU BUSY", "BACK"}
	styles := []tui.Style{th.OK, th.Accent, th.Graph}
	if cpu != nil && cpu.State == "ok" {
		busy = math.Max(0, math.Min(1, 1-float64(panelCPUValue(cpu, "idle"))/1000))
		cpuOK = true
	}
	vals := []float64{panelLevel(out / 1048576), math.Min(1, math.Max(0, busy)), panelLevel(back / 1048576)}
	texts := []string{"-", "-", "-"}
	if available && !stale {
		texts[0], texts[2] = fmt.Sprintf("%.1f MiB/s", out/1048576), fmt.Sprintf("%.1f MiB/s", back/1048576)
	}
	if cpuOK && !stale {
		texts[1] = systemPercent(busy)
	}
	canvas := panelCanvas{b: in, dots: make(map[[2]int]panelDot)}
	radius := math.Min(float64(w)/4, 24)
	compact := panelCompact(in.Height(), w)
	if compact {
		radius = 14
	} else {
		labels = []string{"OUT TO THE INTERNET", "CPU BUSY", "BACK TO USERS"}
	}
	cyRow := 10
	if compact {
		cyRow = 6
	}
	for i, x := range centers {
		in.Put(labels[i], x-len(labels[i])/2, 1, styles[i])
		cx, cy := float64(x*2+1), float64(cyRow*4+2)
		canvas.arc(cx, cy, radius, 0, 1, th.Border)
		canvas.arc(cx, cy, radius-2, 0, 1, th.Border)
		if !stale && i == 1 && cpu != nil && cpu.State == "ok" {
			start := 0.0
			for classIndex, class := range panelCPUClasses {
				if class.key == "idle" {
					continue
				}
				end := math.Min(vals[i], start+float64(panelCPUValue(cpu, class.key))/1000)
				if end > start {
					for _, rr := range []float64{radius, radius - 1.5, radius - 3} {
						canvas.arc(cx, cy, rr, start, end, panelCPUStyle(th, classIndex))
					}
				}
				start = end
			}
		} else {
			if !stale && available && i != 1 {
				for _, rr := range []float64{radius, radius - 1.5, radius - 3} {
					canvas.arc(cx, cy, rr, 0, vals[i], styles[i])
				}
			}
		}
		for _, tick := range panelTicks(i == 1) {
			x0, y0 := panelPoint(cx, cy, radius+2, tick.fraction)
			x1, y1 := panelPoint(cx, cy, radius+5, tick.fraction)
			canvas.line(x0, y0, x1, y1, th.Dim)
		}
		// A traffic dial without a direction block has no reading. A reported
		// zero is a reading and keeps its live needle.
		needle, live := panelNeedle(stale || (i != 1 && !available), i == 1, cpuOK, vals[i])
		needleStyle := th.Accent
		if !live {
			needleStyle = th.Dim
		}
		nx, ny := panelPoint(cx, cy, radius*.78, needle)
		canvas.line(cx, cy, nx, ny, needleStyle)
		for _, d := range [][2]int{{0, 0}, {1, 0}, {-1, 0}, {0, 1}, {0, -1}} {
			canvas.dot(int(cx)+d[0], int(cy)+d[1], needleStyle)
		}
		if i == 1 {
			canvas.arc(cx, cy, radius+3, .85, 1, th.Bad)
		}
		parts := strings.SplitN(texts[i], " ", 2)
		in.Put(parts[0], x-len(parts[0])/2, cyRow+2, styles[i])
		if len(parts) > 1 {
			in.Put(parts[1], x-len(parts[1])/2, cyRow+3, th.Dim)
		} else if i == 1 {
			in.Put("busy", x-2, cyRow+3, th.Dim)
		}
	}
	canvas.flush(th.ASCII)
	if compact {
		in.Put(strings.Repeat(" ", w), 0, 1, th.Dim)
	}
	if !compact {
		for i, subtitle := range []string{"requests to websites", "where the host spends its time", "replies from websites"} {
			in.Put(subtitle, centers[i]-len(subtitle)/2, 2, th.Dim)
		}
	}
	if stale {
		m.systemText(in, 0, "STALE DATA", th.Warn)
	} else {
		m.systemText(in, 0, "OUT = request to a website.  BACK = reply to the user.  Green and blue dials are paid.  Gold = relayed by extender.", th.Dim)
	}
	for i, x := range centers {
		in.Put(labels[i], x-len(labels[i])/2, 1, styles[i])
	}
	for i, x := range centers {
		for _, tick := range panelTicks(i == 1) {
			px, py := panelPoint(float64(x*2+1), float64(cyRow*4+2), radius+9, tick.fraction)
			ty := int(math.Floor(py / 4))
			if ty > 1 {
				in.Put(tick.label, int(math.Round(px/2-float64(len(tick.label))/2)), ty, th.Dim)
			}
		}
	}
	legendY := 17
	if compact {
		legendY = 14
	}
	if status := m.cpuStatus(cpu); status != "" && !compact {
		drawCPUStatus(in, legendY, status, th)
	} else if !compact {
		width := max(1, w/5)
		for i, class := range panelCPUClasses {
			x, y := (i%5)*width, legendY+i/5
			block := "■"
			if th.ASCII {
				block = "*"
			}
			in.Put(block, x, y, panelCPUStyle(th, i))
			text := fmt.Sprintf("%d%% %s", (panelCPUValue(cpu, class.key)+5)/10, class.name)
			in.Put(text, x+2, y, th.Dim)
		}
	}
	if compact {
		if status := m.cpuStatus(cpu); status != "" {
			drawCPUStatus(in, 11, status, th)
		} else {
			for i, class := range panelCPUClasses[:5] {
				text := fmt.Sprintf("%d%% %s", (panelCPUValue(cpu, class.key)+5)/10, class.name)
				in.Put(text, i*(w/5), 11, panelCPUStyle(th, i))
			}
		}
	} else if cpu != nil && cpu.State == "ok" {
		in.Put(fmt.Sprintf("%d samples, %d s old", cpu.Samples, cpu.AgeMS/1000), 0, 19, th.Dim)
	}
	mid, half := w/2, min(w/2-3, 38)
	meterY := 21
	if compact {
		meterY = 12
	}
	if !compact {
		in.Put("POWER METER  OUT to the left, BACK to the right, same scale as the dials", mid-half, meterY-1, th.Dim)
	}
	bar, empty := "█", "─"
	if th.ASCII {
		bar, empty = "=", "-"
	}
	in.Put(strings.Repeat(empty, 2*half+1), mid-half, meterY, th.Dim)
	if available && !stale {
		left, right := int(math.Round(vals[0]*float64(half))), int(math.Round(vals[2]*float64(half)))
		in.Put(strings.Repeat(bar, left), mid-left, meterY, th.OK)
		in.Put(strings.Repeat(bar, right), mid+1, meterY, th.Graph)
	}
	in.Put("|", mid, meterY, th.Accent)
	if !compact {
		for _, value := range []float64{1, 5, 10, 20, 40} {
			distance := int(math.Round(panelLevel(value) * float64(half)))
			label := fmt.Sprintf("%.0f", value)
			in.Put(label, mid-distance-len(label)/2, meterY+1, th.Dim)
			in.Put(label, mid+distance-len(label)/2, meterY+1, th.Dim)
		}
		in.Put("0", mid, meterY+1, th.Dim)
		in.Put("OUT", mid-half, meterY+2, th.OK)
		in.Put("BACK", mid+half-3, meterY+2, th.Graph)
	}
	verdict := flowVerdict(out, back, stale || !available)
	verdictY := meterY + 2
	if compact {
		verdictY = meterY + 1
	}
	in.Put(verdict, mid-len(verdict)/2, verdictY, th.Accent)
	var ein, eout uint64
	for _, c := range m.extender.CarrierBytes {
		ein += c.RateInBps
		eout += c.RateOutBps
	}
	carrierY := 24
	if compact {
		carrierY = 14
	}
	if !compact {
		in.Put("RELAYED BY EXTENDER  bytes only", 0, carrierY, th.Warn)
	}
	carriers := append([]ExtenderCarrierBytes(nil), m.extender.CarrierBytes...)
	sort.SliceStable(carriers, func(i, j int) bool {
		return carriers[i].RateInBps+carriers[i].RateOutBps > carriers[j].RateInBps+carriers[j].RateOutBps
	})
	if len(carriers) == 0 {
		if compact {
			in.Put("Extender unavailable", 0, carrierY, th.Dim)
		} else {
			in.Put("unavailable", 32, carrierY, th.Dim)
		}
	}
	limit := 6
	if compact {
		limit = 3
	}
	if len(carriers) > limit {
		overflowY := carrierY
		if compact {
			overflowY--
		}
		in.Put(fmt.Sprintf("+%d more", len(carriers)-limit), w-9, overflowY, th.Dim)
	}
	for i, c := range carriers {
		if i >= limit {
			break
		}
		name := c.Carrier
		switch name {
		case "tcp-443", "udp-443", "udp-4053", "udp-53":
			name = strings.ReplaceAll(name, "-", " ")
		}
		n := 30
		if compact {
			n = 6
		}
		n = panelCarrierBars(w, n, name, c)
		gauge := func(v uint64) string {
			k := int(math.Round(panelLevel(float64(v)/1048576) * float64(n)))
			return strings.Repeat(bar, k) + strings.Repeat(empty, n-k)
		}
		line := fmt.Sprintf("%-8s IN %s %.1f OUT %s %.1f MiB/s %d live", name, gauge(c.RateInBps), float64(c.RateInBps)/1048576, gauge(c.RateOutBps), float64(c.RateOutBps)/1048576, c.LiveConns)
		row := carrierY + 1 + i
		if compact {
			row--
		}
		in.Put(line, 0, row, th.Warn)
	}
	lamps := panelLampStates(stale, cpu, ein+eout, busy)
	names := []string{"STALE DATA", "COVERAGE", "GC HIGH", "EXTENDER ACTIVE", "CPU HIGH", "IDLE LOW"}
	lampY, tripY, socketY := 31, 32, 33
	if compact {
		names = []string{"STALE", "COVERAGE", "GC", "EXT", "CPU HI", "IDLE LOW"}
		lampY, tripY, socketY = 17, 18, 18
	}
	x := 0
	for i, name := range names {
		style, mark := th.Dim, "●"
		if th.ASCII {
			mark = "*"
		}
		if lamps[i] {
			style = th.Warn
		}
		text := mark + " " + name + "  "
		in.Put(text, x, lampY, style)
		x += len([]rune(text))
	}
	link := "TRIP  LINK H1 - / -  H3 - / -"
	compactLink := "TRIP H1 -/- H3 -/-"
	if prev, cur, ok := m.transportsHistory.window(); ok && cur.at > prev.at {
		seconds := float64(cur.at-prev.at) / float64(time.Second)
		// A transport with a missing record or a reset counter has no rate.
		// A valid unchanged counter is a measured zero.
		rate := func(a, b *LiveTransport) (rx, tx float64, ok bool) {
			if a == nil || b == nil || b.BytesRx < a.BytesRx || b.BytesTx < a.BytesTx {
				return 0, 0, false
			}
			return float64(b.BytesRx-a.BytesRx) / seconds, float64(b.BytesTx-a.BytesTx) / seconds, true
		}
		mib := func(v float64, ok bool) string {
			if !ok {
				return "-"
			}
			return fmt.Sprintf("%.1f", v/1048576)
		}
		wsRx, wsTx, wsOK := rate(prev.transports.H1WebSocket, cur.transports.H1WebSocket)
		plusRx, plusTx, plusOK := rate(prev.transports.H1Plus, cur.transports.H1Plus)
		h3rx, h3tx, h3OK := rate(prev.transports.H3, cur.transports.H3)
		h1OK := wsOK || plusOK
		h1rx, h1tx := mib(wsRx+plusRx, h1OK), mib(wsTx+plusTx, h1OK)
		h3rxText, h3txText := mib(h3rx, h3OK), mib(h3tx, h3OK)
		link = fmt.Sprintf("TRIP  LINK H1 %s / %s  H3 %s / %s MiB/s", h1rx, h1tx, h3rxText, h3txText)
		compactLink = fmt.Sprintf("TRIP H1 %s/%s H3 %s/%s", h1rx, h1tx, h3rxText, h3txText)
	}
	if !compact {
		m.systemText(in, tripY, link, th.Dim)
	}
	sockets := "      SOCKETS RX -  TX -"
	if available && !stale {
		sockets = fmt.Sprintf("      SOCKETS RX %.1f  TX %.1f MiB/s", rx/1048576, tx/1048576)
	}
	if compact {
		sockets = strings.TrimSpace(sockets)
		m.systemText(in, tripY, compactLink+"  "+sockets, th.Dim)
	} else {
		m.systemText(in, socketY, sockets+"  coverage incomplete", th.Dim)
	}
}

func drawCPUStatus(in *tui.Buffer, y int, status string, th tui.Theme) {
	line := tui.Truncate("CPU breakdown  "+status, in.Width(), th.ASCII)
	in.Put(line, (in.Width()-tui.StringWidth(line))/2, y, th.Dim)
}
