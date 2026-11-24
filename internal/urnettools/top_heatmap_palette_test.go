package urnettools

import (
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
)

func TestHeatmapPaletteAHealthLayerPerStateAndDepth(t *testing.T) {
	for _, themeName := range []string{"default", "neon"} {
		for _, depth := range []tui.Depth{tui.DepthTrue, tui.Depth256, tui.Depth16} {
			t.Run(themeName, func(t *testing.T) {
				var th tui.Theme
				if themeName == "neon" {
					th = tui.NeonThemeDepth(depth)
				} else {
					th = tui.DefaultTheme()
				}
				m := newTestModel(th, topProviders(1), &fakeClock{t: topBase})
				m.colorDepth = depth
				m.proxyDetail = map[int]ProxyCellDetail{
					1: {Index: 1, UDP: "ok"},
					2: {Index: 2, UDP: "unchecked"},
					3: {Index: 3, UDP: "no_relay"},
					4: {Index: 4, UDP: "mismatch"},
					5: {Index: 5, UDP: "unknown"},
				}
				pal := tui.HeatmapPaletteDepth(depth)

				cases := []struct {
					name string
					cell proxyCell
					want tui.Color
				}{
					{"up_udp_ok", proxyCell{index: 1, state: connect.ProxyCellUp, bucket: 0}, pal.UpUDPOK},
					{"up_unchecked", proxyCell{index: 2, state: connect.ProxyCellUp, bucket: 0}, pal.UpUnchecked},
					{"up_no_relay", proxyCell{index: 3, state: connect.ProxyCellUp, bucket: 0}, pal.UpNoUDP},
					{"up_mismatch", proxyCell{index: 4, state: connect.ProxyCellUp, bucket: 0}, pal.UpNoUDP},
					{"up_unknown_udp", proxyCell{index: 5, state: connect.ProxyCellUp, bucket: 0}, pal.UpUnchecked},
					{"up_no_detail", proxyCell{index: 99, state: connect.ProxyCellUp, bucket: 0}, pal.UpUnchecked},
					{"dead", proxyCell{index: 1, state: connect.ProxyCellDead, bucket: 0}, pal.Dead},
					{"connecting", proxyCell{index: 1, state: connect.ProxyCellConnecting, bucket: 0}, pal.Connecting},
					{"degraded", proxyCell{index: 1, state: connect.ProxyCellDegraded, bucket: 0}, pal.Degraded},
					{"parked", proxyCell{index: 1, state: connect.ProxyCellParked, bucket: 0}, pal.Parked},
				}
				for _, tc := range cases {
					got := m.proxyCellStyleFor(tc.cell, tc.cell.bucket)
					if got.FG != tc.want {
						t.Errorf("depth=%d %s: FG=%+v, want %+v", depth, tc.name, got.FG, tc.want)
					}
				}
			})
		}
	}
}

func TestHeatmapPaletteAAppliesAcrossAllStylesNoRedDead(t *testing.T) {
	pal := tui.HeatmapPaletteDepth(tui.DepthTrue)
	for _, style := range heatmapStyles {
		t.Run(style.String(), func(t *testing.T) {
			m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
			m.proxyHeatmapStyle = style
			m.proxyCells = []proxyCell{
				{index: 1, state: connect.ProxyCellDead, bucket: 0},
				{index: 2, state: connect.ProxyCellDead, bucket: 0},
				{index: 3, state: connect.ProxyCellUp, bucket: 0},
				{index: 4, state: connect.ProxyCellUp, bucket: 0},
			}
			m.proxyDetail = map[int]ProxyCellDetail{
				3: {Index: 3, UDP: "ok"},
				4: {Index: 4, UDP: "no_relay"},
			}
			b := tui.New(60, 12)
			m.drawProxyHeatmap(b)

			sawDead := false
			for y := 0; y < b.Height()-1; y++ {
				for x := 0; x < b.Width(); x++ {
					c := b.Cell(x, y)
					for _, col := range []tui.Color{c.Style.FG, c.Style.BG} {
						if col == tui.Xterm(196) || col == tui.Ansi(1) || col == tui.Ansi(9) {
							t.Fatalf("%s painted legacy red %+v at (%d,%d)", style, col, x, y)
						}
						if col == pal.Dead {
							sawDead = true
						}
					}
				}
			}
			if !sawDead {
				t.Errorf("%s did not paint any cell with Palette A dead %+v", style, pal.Dead)
			}
		})
	}
}

func TestHeatmapPaletteAPreservesMonoASCIIAndColorblind(t *testing.T) {
	mono := newTestModel(tui.MonoTheme(), topProviders(1), &fakeClock{t: topBase})
	mono.proxyCells = []proxyCell{
		{index: 1, state: connect.ProxyCellUp, bucket: 0},
		{index: 2, state: connect.ProxyCellDead, bucket: 0},
	}
	mono.proxyDetail = map[int]ProxyCellDetail{1: {Index: 1, UDP: "ok"}}
	for _, c := range mono.proxyCells {
		st := mono.proxyCellStyleFor(c, c.bucket)
		if st.FG.Kind != tui.ColorDefault || st.BG.Kind != tui.ColorDefault {
			t.Errorf("mono cell %+v got color %+v", c, st)
		}
	}

	cb := newTestModel(mustTheme(t, "colorblind"), topProviders(1), &fakeClock{t: topBase})
	cb.proxyDetail = map[int]ProxyCellDetail{1: {Index: 1, UDP: "ok"}}
	if got := cb.proxyCellStyleFor(proxyCell{index: 1, state: connect.ProxyCellUp}, 0); got.FG != cb.theme.OK.FG {
		t.Errorf("colorblind up FG=%+v, want theme OK %+v", got.FG, cb.theme.OK.FG)
	}
	if got := cb.proxyCellStyleFor(proxyCell{index: 2, state: connect.ProxyCellDead}, 0); got.FG != cb.theme.Bad.FG {
		t.Errorf("colorblind dead FG=%+v, want theme Bad %+v", got.FG, cb.theme.Bad.FG)
	}
}
