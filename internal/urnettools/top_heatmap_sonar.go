package urnettools

import (
	"fmt"
	"math"
	"sort"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
)

func sonarAngle(i, n int) float64 {
	if n <= 0 {
		return -math.Pi / 2
	}
	return float64(i)*2*math.Pi/float64(n) - math.Pi/2
}
func sonarAge(arm, angle float64) float64 {
	a := math.Mod(arm-angle, 2*math.Pi)
	if a < 0 {
		a += 2 * math.Pi
	}
	return a
}
func sonarGlow(age float64) float64 { return math.Max(.18, 1-age/(2*math.Pi*.7)) }
func sonarWedge(age, length float64) float64 {
	if age >= length {
		return 0
	}
	return 1 - age/length
}
func sonarScanAngle(checked, total int) float64 {
	if total <= 0 {
		return sonarAngle(0, 1)
	}
	return sonarAngle(min(max(checked, 0), total), total)
}
func sonarPosition(cx, cy, rx, ry float64, i, n int, c proxyCell) (int, int) {
	r := .5
	if c.state == connect.ProxyCellUp {
		r = .22 + .78*float64(min(c.bucket, 7))/7
	}
	a := sonarAngle(i, n)
	return int(math.Round(cx + math.Cos(a)*rx*r)), int(math.Round(cy + math.Sin(a)*ry*r))
}
func sonarTiny(w, h int) bool { return w < 24 || h < 6 }
func sonarResult(c proxyUDPClass) rune {
	switch c {
	case proxyUDPClassOK:
		return '●'
	case proxyUDPClassNoUDP:
		return '×'
	default:
		return '◐'
	}
}
func sonarFade(s tui.Style, glow float64) tui.Style {
	if s.FG.Kind == tui.ColorRGB {
		r, g, b := s.FG.Components()
		s.FG = tui.RGB(uint8(float64(r)*glow), uint8(float64(g)*glow), uint8(float64(b)*glow))
	} else if s.FG.Kind != tui.ColorDefault && glow < .55 {
		s = s.With(tui.AttrDim)
	}
	return s
}

func (m *topModel) drawProxySonar(b *tui.Buffer) { m.drawSonar(b, nil) }
func (m *topModel) drawSonar(b *tui.Buffer, scan *SnapshotProxyScan) {
	w, h := b.Width(), b.Height()
	if sonarTiny(w, h) {
		m.drawProxyGrid(b)
		return
	}
	if len(m.proxyCells) == 0 {
		return
	}
	m.sonarVisible = true
	m.proxyGridW, m.proxyGridH = 0, 0
	cells := append([]proxyCell(nil), m.proxyCells...)
	sort.Slice(cells, func(i, j int) bool { return cells[i].index < cells[j].index })
	cx, cy := float64(w-1)/2, float64(h-2)/2
	ry := math.Min(float64(h-2)/2, float64(w-1)/2/2.05)
	rx := ry * 2.05
	put := func(x, y int, r rune, s tui.Style) {
		if x >= 0 && x < w && y >= 0 && y < h-1 {
			b.Set(x, y, tui.Cell{Rune: r, Style: s})
		}
	}
	ascii := m.theme.ASCII || m.theme.Name == "mono" || m.theme.Name == "colorblind"
	ring := '·'
	if m.theme.ASCII {
		ring = '.'
	}
	arm := float64(m.now().UnixNano()) / 1e9
	length := 1.1
	wedgeStyle := m.theme.OK
	if scan != nil {
		arm = sonarScanAngle(scan.Checked, scan.Total) + .05
		length = .7
		wedgeStyle = m.theme.Graph
	}
	// In the scan view a proxy still to be checked is a dim dot too, so the
	// rings are drawn fainter to keep the two apart.
	ringStyle := m.theme.Dim
	if scan != nil {
		ringStyle = sonarFade(ringStyle, .5)
	}
	for y := 0; y < h-1; y++ {
		for x := 0; x < w; x++ {
			dx, dy := (float64(x)-cx)/rx, (float64(y)-cy)/ry
			d := math.Hypot(dx, dy)
			for k := 1; k <= 3; k++ {
				if math.Abs(d-float64(k)/3) < .6/rx {
					put(x, y, ring, ringStyle)
				}
			}
			if d <= 1 && d >= .02 {
				a := sonarWedge(sonarAge(arm, math.Atan2(dy, dx)), length)
				if a > 0 {
					glyph := '·'
					if a > .66 {
						glyph = '▒'
					} else if a > .33 {
						glyph = '░'
					}
					if m.theme.ASCII {
						glyph = '.'
						if a > .66 {
							glyph = '#'
						} else if a > .33 {
							glyph = ':'
						}
					}
					put(x, y, glyph, sonarFade(wedgeStyle, .25+.55*a))
				}
			}
		}
	}
	points := make([]proxyHeatmapPoint, len(cells))
	for i, c := range cells {
		x, y := sonarPosition(cx, cy, rx, ry, i, len(cells), c)
		points[i] = proxyHeatmapPoint{x: x, y: y}
	}
	var shown map[proxyHeatmapPoint]uint8
	if scan == nil {
		shown = m.proxySharedDotStates(cells, points)
	}
	for i, c := range cells {
		x, y := points[i].x, points[i].y
		if shown != nil && c.state != shown[points[i]] {
			continue
		}
		glyph := '·'
		st := m.proxyCellStyleFor(c, c.bucket)
		if scan != nil {
			switch {
			case i < scan.Checked:
				cls := m.proxyUDPClassFor(c.index)
				glyph = sonarResult(cls)
				switch cls {
				case proxyUDPClassOK:
					st = m.theme.OK
				case proxyUDPClassNoUDP:
					st = m.theme.Bad
				default:
					st = m.theme.Warn
				}
				if ascii {
					if m.proxyHeatmapIPv6 {
						glyph = proxyIPv6ASCII(m.proxyIPv6ClassFor(c))
					} else {
						glyph = proxyCellASCII(c.state)
					}
				}
			case i == scan.Checked:
				glyph = '◉'
				st = m.theme.Accent
				if ascii {
					glyph = '@'
				}
			default:
				glyph = ring
				st = m.theme.Dim
			}
		} else {
			if c.state == connect.ProxyCellDead {
				glyph = '○'
			} else if c.bucket >= 5 {
				glyph = '●'
			} else if c.bucket > 0 {
				glyph = '•'
			}
			if ascii {
				if m.proxyHeatmapIPv6 {
					glyph = proxyIPv6ASCII(m.proxyIPv6ClassFor(c))
				} else {
					glyph = proxyCellASCII(c.state)
				}
			}
			glow := .55
			if c.state == connect.ProxyCellUp && c.bucket > 0 {
				glow = sonarGlow(sonarAge(arm, sonarAngle(i, len(cells))))
			}
			st = sonarFade(st, glow)
		}
		put(x, y, glyph, st)
	}
	if scan != nil {
		for j, s := range []string{"scanning", fmt.Sprintf("%d/%d", scan.Checked, scan.Total)} {
			y := int(math.Round(cy-.5)) + j
			x := int(math.Round(cx - float64(len(s))/2))
			for _, r := range s {
				// The count is the progress readout, so it is not dimmed.
				st := m.theme.Dim
				if j == 1 {
					st = tui.Style{}
				}
				put(x, y, r, st)
				x++
			}
		}
	} else {
		put(int(math.Round(cx)), int(math.Round(cy)), '+', m.theme.Dim)
		for i, s := range []string{"low", "mid", "high"} {
			y := int(math.Round(cy - ry*float64(i+1)/3))
			x := int(math.Round(cx)) + 1
			for _, r := range s {
				put(x, y, r, m.theme.Dim)
				x++
			}
		}
	}
	if m.proxyHeatmapIPv6 {
		m.drawProxyIPv6Legend(b, h-1)
	} else {
		b.Put("Sonar", 0, h-1, m.theme.Dim)
	}
}
