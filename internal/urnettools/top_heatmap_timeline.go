package urnettools

import (
	"fmt"
	"sort"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
)

type proxyTimelineCell struct {
	state     uint8
	bucket    uint8
	maxBucket uint8
	udp       proxyUDPClass
	ipv6      proxyIPv6Class
}

type proxyTimelineSample struct {
	minute int64
	cells  []proxyTimelineCell
}

// drawProxyTimeline records per-index-range activity once per minute while visible.
func (m *topModel) drawProxyTimeline(b *tui.Buffer) {
	w, h := b.Width(), b.Height()-1
	if w < 1 || h < 1 || len(m.proxyCells) == 0 {
		return
	}
	m.proxyGridW, m.proxyGridH = 0, 0
	groups := min(len(m.proxyCells), h)
	if groups != m.proxyTimelineGroups {
		m.proxyTimeline, m.proxyTimelineGroups = nil, groups
	}
	cells := append([]proxyCell(nil), m.proxyCells...)
	sort.Slice(cells, func(i, j int) bool { return cells[i].index < cells[j].index })
	now := m.now()
	minute := now.Unix() / int64(time.Minute/time.Second)
	if len(m.proxyTimeline) == 0 || m.proxyTimeline[len(m.proxyTimeline)-1].minute != minute {
		s := proxyTimelineSample{minute: minute, cells: make([]proxyTimelineCell, groups)}
		for g := 0; g < groups; g++ {
			start, end := g*len(cells)/groups, (g+1)*len(cells)/groups
			total := 0
			s.cells[g].udp = proxyUDPClassUnchecked
			hasMember, hasUp, hasV6 := false, false, false
			for _, c := range cells[start:end] {
				total += int(c.bucket)
				if gb := m.proxyGlowBucket(c, now); gb > s.cells[g].maxBucket {
					s.cells[g].maxBucket = gb
				}
				if c.state == connect.ProxyCellUp {
					u := m.proxyUDPClassFor(c.index)
					if !hasUp || u > s.cells[g].udp {
						s.cells[g].udp, hasUp = u, true
					}
				}
				v6 := m.proxyIPv6ClassFor(c)
				if !hasV6 || v6 > s.cells[g].ipv6 {
					s.cells[g].ipv6, hasV6 = v6, true
				}
				if !hasMember || proxyCellSeverity(c.state) > proxyCellSeverity(s.cells[g].state) {
					s.cells[g].state, hasMember = c.state, true
				}
			}
			s.cells[g].bucket = uint8(total / (end - start))
		}
		m.proxyTimeline = append(m.proxyTimeline, s)
	}
	labelW := min(w/2, 12)
	capacity := max(1, w-labelW)
	if len(m.proxyTimeline) > capacity {
		m.proxyTimeline = append([]proxyTimelineSample(nil), m.proxyTimeline[len(m.proxyTimeline)-capacity:]...)
	}
	groupPhaseIndex := make([]int, groups)
	groupFlashing := make([]bool, groups)
	for g := 0; g < groups; g++ {
		start, end := g*len(cells)/groups, (g+1)*len(cells)/groups
		groupPhaseIndex[g] = cells[start].index
		for _, c := range cells[start:end] {
			if m.proxyCellFlashing(c.index, c.state, now) {
				groupFlashing[g] = true
				break
			}
		}
	}
	visibleUp, flashingCells := 0, 0
	liveCol := len(m.proxyTimeline) - 1
	for g := 0; g < groups; g++ {
		for x, s := range m.proxyTimeline {
			if s.cells[g].state == connect.ProxyCellUp {
				visibleUp++
				if x == liveCol && groupFlashing[g] {
					flashingCells++
				}
			}
		}
	}
	allowFlash := m.motionMode() != "off" && proxyFlashFrameAllowed(flashingCells, visibleUp)
	for g := 0; g < groups; g++ {
		start, end := g*len(cells)/groups, (g+1)*len(cells)/groups
		label := fmt.Sprintf("%d-%d", cells[start].index, cells[end-1].index)
		for x, r := range label {
			if x >= labelW {
				break
			}
			b.Set(x, g, tui.Cell{Rune: r, Style: m.theme.Dim})
		}
		for x, s := range m.proxyTimeline {
			c := s.cells[g]
			glyph := []rune{'░', '▒', '▓', '█'}[min(3, int(c.bucket)/2)]
			if m.theme.ASCII {
				glyph = []rune{'.', ':', '+', '#'}[min(3, int(c.bucket)/2)]
			}
			if m.theme.Name == "mono" || m.theme.Name == "colorblind" {
				if m.proxyHeatmapIPv6 {
					glyph = proxyIPv6ASCII(c.ipv6)
				} else {
					glyph = proxyCellASCII(c.state)
				}
			}
			style := m.proxyCellStyleWithUDP(c.state, c.bucket, c.udp)
			if m.proxyHeatmapIPv6 {
				style = m.proxyIPv6Style(c.ipv6)
			} else {
				motionBucket := c.maxBucket
				if motionBucket == 0 {
					motionBucket = c.bucket
				}
				style = m.applyProxyMotionStyle(style, groupPhaseIndex[g], c.state, motionBucket, allowFlash && x == liveCol && groupFlashing[g], now)
			}
			b.Set(labelW+x, g, tui.Cell{Rune: glyph, Style: style})
		}
	}
	if m.proxyHeatmapIPv6 {
		m.drawProxyIPv6Legend(b, h)
		return
	}
	b.Put("Timeline", 0, h, m.theme.Dim)
}
