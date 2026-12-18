package urnettools

import (
	"fmt"
	"math"
	"strings"

	"github.com/urnetwork/connect/internal/tui"
)

// flowCPUOrder is the row order of the CPU list: the panel classes with Idle
// before Other.
var flowCPUOrder = []int{0, 1, 2, 3, 4, 5, 6, 8, 7}

// flowWrap breaks text into lines of at most width cells, on spaces.
func flowWrap(text string, width int) []string {
	if width < 4 {
		return nil
	}
	var lines []string
	cur := ""
	for _, word := range strings.Fields(text) {
		switch {
		case cur == "":
			cur = word
		case tui.StringWidth(cur)+1+tui.StringWidth(word) <= width:
			cur += " " + word
		default:
			lines = append(lines, cur)
			cur = word
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	return lines
}

// flowSocketRates are the counted socket rates, "-" when unknown.
func (m *topModel) flowSocketRates() (rx, tx string) {
	rx, tx = "-", "-"
	txs, rxs, _, _, _, _, ok := m.directionData(false)
	if ok && len(rxs) > 0 {
		rx = tui.Rate(remoteAverage(rxs))
	}
	if ok && len(txs) > 0 {
		tx = tui.Rate(remoteAverage(txs))
	}
	return rx, tx
}

// flowCPURows draws the CPU subsystem list into b from row y: a header, the
// sample line or the state text, and one row per subsystem.
func (m *topModel) flowCPURows(b *tui.Buffer, x, y, width int) {
	th := m.theme
	b.Put(tui.Truncate("What the host spends CPU on", width, th.ASCII), x, y, th.Accent)
	if status := panelCPUStatus(m.panelCPU); status != "" {
		b.Put(status, x, y+1, th.Dim)
		return
	}
	b.Put(fmt.Sprintf("%d samples, %d s old", m.panelCPU.Samples, m.panelCPU.AgeMS/1000), x, y+1, th.Dim)
	bar := "▬"
	if th.ASCII {
		bar = "#"
	}
	for row, i := range flowCPUOrder {
		class := panelCPUClasses[i]
		tenths := panelCPUValue(m.panelCPU, class.key)
		st := panelCPUStyle(th, i)
		name := th.Dim
		if class.key != "idle" {
			name = tui.Style{}
		}
		b.Put(fmt.Sprintf("%-10s", class.name), x, y+2+row, name)
		b.Put(fmt.Sprintf("%3d%%", (tenths+5)/10), x+10, y+2+row, tui.Style{})
		b.Put(strings.Repeat(bar, int(math.Round(float64(tenths)/1000*9))), x+15, y+2+row, st)
	}
}

// drawFlowInfo draws the three info areas of the wide page under the gold
// lanes: link and socket rates on the left, the CPU list inside the host box
// and the lane reading help on the right.
func (m *topModel) drawFlowInfo(in *tui.Buffer, g flowGeo, goldBottom int) {
	th := m.theme
	hostBottom := max(in.Height()-1, 0)
	y := max(goldBottom+1, hostBottom-11)
	m.flowCPURows(in, g.hx+2, y, g.hw-3)

	h1rx, h1tx, h3rx, h3tx := m.flowPlatformRates()
	leftW := max(g.hx-3, 0)
	put := func(text string, row int, st tui.Style) {
		in.Put(tui.Truncate(text, leftW, th.ASCII), 1, y+row, st)
	}
	put("Link to URnetwork", 2, th.Accent)
	put("H1  "+h1rx+" / "+h1tx, 3, th.Graph)
	put("H3  "+h3rx+" / "+h3tx, 4, th.Graph)
	put("in / out, control not split yet", 5, th.Dim)
	rx, tx := m.flowSocketRates()
	put("All counted sockets", 7, th.Accent)
	put("RX "+rx+"  TX "+tx, 8, th.Graph)
	put("Coverage incomplete", 9, th.Warn)

	rightX := g.rx - 2
	in.Put("How to read the lanes", rightX, y+2, th.Accent)
	for i, line := range flowWrap("Dots move with traffic. Faster and denser dots mean a higher rate. A still lane has no traffic.", in.Width()-rightX-1) {
		in.Put(line, rightX, y+3+i, th.Dim)
	}
}

// drawFlowCompactInfo draws the narrow page's CPU line, link line, coverage
// line and legend from row y.
func (m *topModel) drawFlowCompactInfo(in *tui.Buffer, y int) {
	th := m.theme
	w := in.Width() - 2
	if status := panelCPUStatus(m.panelCPU); status != "" {
		in.Put(tui.Truncate("CPU  "+status, w, th.ASCII), 1, y, th.Dim)
	} else {
		parts := []string{"CPU"}
		for _, i := range []int{0, 2, 6, 8, 7} {
			class := panelCPUClasses[i]
			parts = append(parts, fmt.Sprintf("%s %d%%", class.name, (panelCPUValue(m.panelCPU, class.key)+5)/10))
		}
		in.Put(tui.Truncate(strings.Join(parts, "  "), w, th.ASCII), 1, y, th.Graph)
	}
	_, _, h3rx, h3tx := m.flowPlatformRates()
	rx, tx := m.flowSocketRates()
	in.Put(tui.Truncate("Link H3 "+h3rx+" / "+h3tx+"  Sockets RX "+rx+" TX "+tx, w, th.ASCII), 1, y+1, th.Graph)
	in.Put("Coverage incomplete", 1, y+2, th.Warn)
	in.Put(tui.Truncate("OUT = request leaving for a website. BACK = reply to the user.", w, th.ASCII), 1, y+3, th.Dim)
}
