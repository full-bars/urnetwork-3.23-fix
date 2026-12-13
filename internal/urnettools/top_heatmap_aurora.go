package urnettools

import (
	"math"
	"sort"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
)

// drawProxyAurora paints waves across contiguous proxy index ranges.
func (m *topModel) drawProxyAurora(b *tui.Buffer) {
	w, h := b.Width(), b.Height()
	if w == 0 || h < 2 || len(m.proxyCells) == 0 {
		return
	}
	m.proxyHeatmapHits = make(map[proxyHeatmapPoint][]int)
	// The classic grid hit test does not describe these index ranges.
	m.proxyGridW, m.proxyGridH = 0, 0
	cells := append([]proxyCell(nil), m.proxyCells...)
	sort.Slice(cells, func(i, j int) bool { return cells[i].index < cells[j].index })
	groups := min(len(cells), max(1, w/4))
	type summary struct {
		state      uint8
		bucket     uint8
		maxBucket  uint8
		phaseIndex int
		flashing   bool
		udp        proxyUDPClass
		hasUp      bool
		ipv6       proxyIPv6Class
		hasV6      bool
	}
	sums := make([]summary, groups)
	now := m.now()
	visibleUp, flashingCells := 0, 0
	for g := range sums {
		start, end := g*len(cells)/groups, (g+1)*len(cells)/groups
		sums[g].phaseIndex = cells[start].index
		dead, total := 0, 0
		nonDeadState := uint8(connect.ProxyCellUp)
		for _, c := range cells[start:end] {
			if c.state == connect.ProxyCellDead {
				dead++
			} else if c.state != connect.ProxyCellParked && proxyCellSeverity(c.state) > proxyCellSeverity(nonDeadState) {
				nonDeadState = c.state
			}
			if c.state == connect.ProxyCellUp {
				u := m.proxyUDPClassFor(c.index)
				if !sums[g].hasUp || u > sums[g].udp {
					sums[g].udp, sums[g].hasUp = u, true
				}
				if m.proxyCellFlashing(c.index, c.state, now) {
					sums[g].flashing = true
				}
			}
			v6 := m.proxyIPv6ClassFor(c)
			if !sums[g].hasV6 || v6 > sums[g].ipv6 {
				sums[g].ipv6, sums[g].hasV6 = v6, true
			}
			gb := m.proxyGlowBucket(c, now)
			total += int(gb)
			if gb > sums[g].maxBucket {
				sums[g].maxBucket = gb
			}
			if proxyCellSeverity(c.state) > proxyCellSeverity(sums[g].state) {
				sums[g].state = c.state
			}
		}
		sums[g].bucket = uint8(total / (end - start))
		if dead*2 <= end-start && sums[g].state == connect.ProxyCellDead {
			sums[g].state = nonDeadState
			if !sums[g].hasUp {
				sums[g].udp = proxyUDPClassUnchecked
			}
		}
		if sums[g].state == connect.ProxyCellUp {
			visibleUp++
			if sums[g].flashing {
				flashingCells++
			}
		}
	}
	allowFlash := m.motionMode() != "off" && proxyFlashFrameAllowed(flashingCells, visibleUp)
	phase := float64(now.UnixNano()) / 1e9 * 0.8
	hitGroups := make([][]int, groups)
	for g := range hitGroups {
		start, end := g*len(cells)/groups, (g+1)*len(cells)/groups
		hitGroups[g] = make([]int, end-start)
		for i, c := range cells[start:end] {
			hitGroups[g][i] = c.index
		}
	}
	for y := 0; y < h-1; y++ {
		for x := 0; x < w; x++ {
			g := x * groups / w
			s := sums[g]
			m.proxyHeatmapHits[proxyHeatmapPoint{x: x, y: y}] = hitGroups[g]
			wave := (math.Sin(float64(x)*0.17+float64(y)*0.42-phase) + 1) / 2
			level := min(3, int(wave*1.5+float64(s.bucket)/3))
			var glyph rune
			var style tui.Style
			if m.proxyHeatmapIPv6 {
				style = m.proxyIPv6Style(s.ipv6)
				if m.theme.Name == "mono" || m.theme.Name == "colorblind" {
					glyph = proxyIPv6ASCII(s.ipv6)
				} else if m.theme.ASCII {
					glyph = []rune{'.', ':', '+', '#'}[level]
				} else {
					glyph = []rune{'░', '▒', '▓', '█'}[level]
				}
			} else {
				style = m.proxyCellStyleWithUDP(s.state, uint8(level*2), s.udp)
				style = m.applyProxyMotionStyle(style, s.phaseIndex, s.state, s.maxBucket, allowFlash && s.flashing, now)
				if m.theme.ASCII {
					glyph = []rune{'.', ':', '+', '#'}[level]
				} else if m.theme.Name == "mono" || m.theme.Name == "colorblind" {
					glyph = proxyCellASCII(s.state)
				} else {
					glyph = []rune{'░', '▒', '▓', '█'}[level]
				}
			}
			b.Set(x, y, tui.Cell{Rune: glyph, Style: style})
		}
	}
	if m.proxyHeatmapIPv6 {
		m.drawProxyIPv6Legend(b, h-1)
		return
	}
	b.Put("Aurora", 0, h-1, m.theme.Dim)
}
