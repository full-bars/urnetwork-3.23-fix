package urnettools

import (
	"fmt"
	"math"
	"sort"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
)

// drawProxyBlocks lays contiguous index ranges out as health rectangles.
func (m *topModel) drawProxyBlocks(b *tui.Buffer) {
	w, h := b.Width(), b.Height()-1
	if w < 1 || h < 1 || len(m.proxyCells) == 0 {
		return
	}
	m.proxyHeatmapHits = make(map[proxyHeatmapPoint][]int)
	m.proxyGridW, m.proxyGridH = 0, 0
	cells := append([]proxyCell(nil), m.proxyCells...)
	sort.Slice(cells, func(i, j int) bool { return cells[i].index < cells[j].index })
	cols := min(len(cells), max(1, int(math.Sqrt(float64(len(cells))*float64(w)/float64(h*2)))))
	cols = min(cols, max(1, w/8))
	rows := min((len(cells)+cols-1)/cols, max(1, h/3))
	groups := min(len(cells), cols*rows)
	now := m.now()
	type blockTile struct {
		x, y       int
		glyph      rune
		state      uint8
		bucket     uint8
		udp        proxyUDPClass
		ipv6       proxyIPv6Class
		phaseIndex int
		flashing   bool
		indices    []int
	}
	var tiles []blockTile
	visibleUp, flashingCells := 0, 0
	for g := 0; g < groups; g++ {
		x0, x1 := (g%cols)*w/cols, (g%cols+1)*w/cols
		y0, y1 := (g/cols)*h/rows, (g/cols+1)*h/rows
		start, end := g*len(cells)/groups, (g+1)*len(cells)/groups
		up := 0
		for _, c := range cells[start:end] {
			if c.state == connect.ProxyCellUp {
				up++
			}
		}
		label := fmt.Sprintf("%d-%d %d%%", cells[start].index, cells[end-1].index, up*100/(end-start))
		for x := x0; x < x1; x++ {
			b.Set(x, y0, tui.Cell{Rune: '-', Style: m.theme.Dim})
		}
		for i, r := range label {
			if x0+i >= x1 {
				break
			}
			b.Set(x0+i, y0, tui.Cell{Rune: r, Style: m.theme.Dim})
		}
		area := (x1 - x0) * (y1 - y0 - 1)
		for p := 0; p < area; p++ {
			groupSize := end - start
			partStart := p * groupSize / area
			partEnd := (p + 1) * groupSize / area
			if groupSize <= area {
				// Keep the current one-proxy sample when there are enough tiles.
				// A proxy can still occupy several tiles, as before.
				partEnd = partStart + 1
			}
			partStart, partEnd = start+partStart, start+partEnd
			state := cells[partStart].state
			bucket := m.proxyGlowBucket(cells[partStart], now)
			udp := m.proxyUDPClassFor(cells[partStart].index)
			ipv6 := m.proxyIPv6ClassFor(cells[partStart])
			phaseIndex := cells[partStart].index
			flashing := false
			indices := make([]int, 0, partEnd-partStart)
			for _, c := range cells[partStart:partEnd] {
				if proxyCellSeverity(c.state) > proxyCellSeverity(state) {
					state = c.state
				}
				bucket = max(bucket, m.proxyGlowBucket(c, now))
				if c.state == connect.ProxyCellUp {
					if m.proxyUDPClassFor(c.index) > udp {
						udp = m.proxyUDPClassFor(c.index)
					}
					if m.proxyCellFlashing(c.index, c.state, now) {
						flashing = true
					}
				}
				if class := m.proxyIPv6ClassFor(c); class > ipv6 {
					ipv6 = class
				}
				indices = append(indices, c.index)
			}
			glyph := []rune{'░', '▒', '▓', '█'}[min(3, int(bucket)/2)]
			if m.theme.ASCII {
				if m.proxyHeatmapIPv6 {
					glyph = proxyIPv6ASCII(ipv6)
				} else if state == connect.ProxyCellUp {
					glyph = []rune{'.', ':', '+', '#'}[min(3, int(bucket)/2)]
				} else {
					glyph = proxyCellASCII(state)
				}
			}
			if m.theme.Name == "mono" || m.theme.Name == "colorblind" {
				if m.proxyHeatmapIPv6 {
					glyph = proxyIPv6ASCII(ipv6)
				} else {
					glyph = proxyCellASCII(state)
				}
			}
			x, y := x0+p%(x1-x0), y0+1+p/(x1-x0)
			if state == connect.ProxyCellUp {
				visibleUp++
				if flashing {
					flashingCells++
				}
			}
			tiles = append(tiles, blockTile{
				x:          x,
				y:          y,
				glyph:      glyph,
				state:      state,
				bucket:     bucket,
				udp:        udp,
				ipv6:       ipv6,
				phaseIndex: phaseIndex,
				flashing:   flashing,
				indices:    indices,
			})
		}
	}
	allowFlash := m.motionMode() != "off" && proxyFlashFrameAllowed(flashingCells, visibleUp)
	for _, t := range tiles {
		style := m.proxyCellStyleWithUDP(t.state, t.bucket, t.udp)
		if m.proxyHeatmapIPv6 {
			style = m.proxyIPv6Style(t.ipv6)
		} else {
			style = m.applyProxyMotionStyle(style, t.phaseIndex, t.state, t.bucket, allowFlash && t.flashing, now)
		}
		b.Set(t.x, t.y, tui.Cell{Rune: t.glyph, Style: style})
		m.proxyHeatmapHits[proxyHeatmapPoint{x: t.x, y: t.y}] = t.indices
	}
	if m.proxyHeatmapIPv6 {
		m.drawProxyIPv6Legend(b, h)
		return
	}
	b.Put("Blocks", 0, h, m.theme.Dim)
}
