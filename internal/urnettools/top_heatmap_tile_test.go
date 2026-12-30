package urnettools

import (
	"math/rand"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
)

// liveFleetPool is the mix of a large live pool: 1342 up, 794 dropped, 3894
// connecting and 8493 dead, in a fixed shuffled order.
func liveFleetPool() []proxyCell {
	var states []uint8
	for _, mix := range []struct {
		state uint8
		n     int
	}{
		{connect.ProxyCellUp, 1342},
		{connect.ProxyCellDegraded, 794},
		{connect.ProxyCellConnecting, 3894},
		{connect.ProxyCellDead, 8493},
	} {
		for i := 0; i < mix.n; i++ {
			states = append(states, mix.state)
		}
	}
	rand.New(rand.NewSource(1)).Shuffle(len(states), func(i, j int) {
		states[i], states[j] = states[j], states[i]
	})
	return makeProxyCells(states)
}

// A tile that holds many proxies must not turn gray while some of them are
// live. An ASCII or mono theme draws one glyph per state: '.' up, 'x' dead.
func TestHeatmapSmallPanelKeepsLiveProxiesVisible(t *testing.T) {
	for _, style := range []struct {
		name  string
		style heatmapStyle
	}{
		{"glow", heatmapGlow},
		{"aurora", heatmapAurora},
		{"sonar", heatmapSonar},
		{"locality", heatmapLocality},
		{"blocks", heatmapBlocks},
		{"timeline", heatmapTimeline},
	} {
		t.Run(style.name, func(t *testing.T) {
			th := tui.MonoTheme()
			switch style.style {
			case heatmapGlow:
				// The mono grid shows state by style only.
				th = tui.DefaultTheme()
				th.ASCII = true
			case heatmapAurora:
				// An ASCII theme makes aurora draw brightness, so use a
				// theme that draws state glyphs.
				th = tui.DefaultTheme()
				th.Name = "colorblind"
			}
			m := topHeatGridModel(t, th, 1)
			m.proxyHeatmapStyle = style.style
			m.proxyCells = liveFleetPool()
			b := tui.New(40, 8)
			m.drawProxyHeatmap(b)

			up, dead := 0, 0
			// The last row is the legend.
			for y := 0; y < b.Height()-1; y++ {
				for x := 0; x < b.Width(); x++ {
					switch b.Cell(x, y).Rune {
					case '.':
						up++
					case 'x':
						dead++
					}
				}
			}
			if up < 5 || dead > 0 {
				t.Fatalf("up tiles = %d, dead tiles = %d, want live tiles and no dead-only tile:\n%s", up, dead, b.String())
			}
		})
	}
}

// The default theme packs two tiles into one screen cell and colors each half.
func TestHeatmapPackedGridKeepsLiveProxiesVisible(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 1)
	m.colorDepth = tui.DepthTrue
	m.proxyCells = liveFleetPool()
	b := tui.New(40, 8)
	m.drawProxyHeatmap(b)

	upRamp := map[tui.Color]bool{}
	for _, color := range tui.HeatmapPaletteDepth(tui.DepthTrue).UpUncheckedRamp {
		upRamp[color] = true
	}
	deadFG := m.proxyCellStyle(connect.ProxyCellDead, 0).FG
	up, dead := 0, 0
	for y := 0; y < b.Height()-1; y++ {
		for x := 0; x < b.Width(); x++ {
			style := b.Cell(x, y).Style
			for _, color := range []tui.Color{style.FG, style.BG} {
				switch {
				case upRamp[color]:
					up++
				case color == deadFG:
					dead++
				}
			}
		}
	}
	if up < 100 || dead > 0 {
		t.Fatalf("up halves = %d, dead halves = %d, want live halves and no dead-only tile", up, dead)
	}
}

func TestProxyTileState(t *testing.T) {
	const (
		up   = connect.ProxyCellUp
		drop = connect.ProxyCellDegraded
		conn = connect.ProxyCellConnecting
		dead = connect.ProxyCellDead
		park = connect.ProxyCellParked
		held = connect.ProxyCellHeld
	)
	for _, c := range []struct {
		members []uint8
		want    uint8
	}{
		{[]uint8{dead, dead}, dead},
		{[]uint8{dead, up}, up},
		{[]uint8{dead, drop}, drop},
		{[]uint8{dead, conn}, conn},
		{[]uint8{dead, park}, park},
		{[]uint8{conn, up}, up},
		{[]uint8{up, drop}, drop},
		{[]uint8{up, up, drop}, up},
		{[]uint8{conn, held, park}, conn},
		{[]uint8{held, park}, held},
	} {
		var tally proxyTileTally
		for _, s := range c.members {
			tally.add(s)
		}
		if got := tally.state(); got != c.want {
			t.Fatalf("tile %v = %s, want %s", c.members, proxyCellStateName(got), proxyCellStateName(c.want))
		}
	}
}
