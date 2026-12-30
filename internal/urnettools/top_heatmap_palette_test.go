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
						if col == pal.Dead || (style == heatmapSonar && col == sonarFade(tui.Style{FG: pal.Dead}, .55).FG) {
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

func TestHeatmapAuroraDeadPromotionWithoutUpProxyUsesUncheckedUDP(t *testing.T) {
	pal := tui.HeatmapPaletteDepth(tui.DepthTrue)
	inRamp := func(ramp [8]tui.Color, col tui.Color) bool {
		for _, c := range ramp {
			if c == col {
				return true
			}
		}
		return false
	}

	// Group of 1 Dead + 1 Parked (w=6 -> groups=1): a tile is dead only when
	// every member is dead, so it shows parked. There is no Up proxy, so no
	// up color may appear.
	mNoUp := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	mNoUp.colorDepth = tui.DepthTrue
	mNoUp.proxyHeatmapStyle = heatmapAurora
	mNoUp.proxyCells = []proxyCell{
		{index: 1, state: connect.ProxyCellDead, bucket: 0},
		{index: 2, state: connect.ProxyCellParked, bucket: 0},
	}
	bNoUp := tui.New(6, 4)
	mNoUp.drawProxyAurora(bNoUp)
	for y := 0; y < bNoUp.Height()-1; y++ {
		for x := 0; x < bNoUp.Width(); x++ {
			fg := bNoUp.Cell(x, y).Style.FG
			if inRamp(pal.UpUDPOKRamp, fg) || inRamp(pal.UpUncheckedRamp, fg) {
				t.Fatalf("Dead+Parked group painted up color %+v at (%d,%d)", fg, x, y)
			}
			if want := mNoUp.proxyCellStyle(connect.ProxyCellParked, 0).FG; fg != want {
				t.Fatalf("Dead+Parked group painted %+v at (%d,%d), want parked %+v", fg, x, y, want)
			}
		}
	}

	// Group of 1 Dead + 1 Up (UDP ok): keeps its UDP-OK class when promoted.
	mWithUp := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	mWithUp.colorDepth = tui.DepthTrue
	mWithUp.proxyHeatmapStyle = heatmapAurora
	mWithUp.proxyCells = []proxyCell{
		{index: 1, state: connect.ProxyCellDead, bucket: 0},
		{index: 2, state: connect.ProxyCellUp, bucket: 0},
	}
	mWithUp.proxyDetail = map[int]ProxyCellDetail{
		2: {Index: 2, UDP: "ok"},
	}
	bWithUp := tui.New(6, 4)
	mWithUp.drawProxyAurora(bWithUp)
	for y := 0; y < bWithUp.Height()-1; y++ {
		for x := 0; x < bWithUp.Width(); x++ {
			fg := bWithUp.Cell(x, y).Style.FG
			if !inRamp(pal.UpUDPOKRamp, fg) {
				t.Fatalf("promoted Dead+Up(ok) group painted %+v at (%d,%d), want UpUDPOKRamp", fg, x, y)
			}
		}
	}
}

func TestHeatmapTimelineParkedGroupNotUDPOK(t *testing.T) {
	pal := tui.HeatmapPaletteDepth(tui.DepthTrue)
	inRamp := func(ramp [8]tui.Color, col tui.Color) bool {
		for _, c := range ramp {
			if c == col {
				return true
			}
		}
		return false
	}

	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.colorDepth = tui.DepthTrue
	m.proxyHeatmapStyle = heatmapTimeline
	m.proxyCells = []proxyCell{
		{index: 1, state: connect.ProxyCellParked, bucket: 0},
		{index: 2, state: connect.ProxyCellParked, bucket: 0},
	}
	b := tui.New(20, 2)
	m.drawProxyTimeline(b)
	if len(m.proxyTimeline) != 1 || len(m.proxyTimeline[0].cells) != 1 {
		t.Fatalf("unexpected timeline samples: %+v", m.proxyTimeline)
	}
	gotCell := m.proxyTimeline[0].cells[0]
	if gotCell.state != connect.ProxyCellParked {
		t.Fatalf("all-parked timeline group state = %d, want Parked (%d)", gotCell.state, connect.ProxyCellParked)
	}
	if gotCell.udp != proxyUDPClassUnchecked {
		t.Fatalf("all-parked timeline group udp = %d, want unchecked (%d)", gotCell.udp, proxyUDPClassUnchecked)
	}
	labelW := min(b.Width()/2, 12)
	fg := b.Cell(labelW, 0).Style.FG
	if inRamp(pal.UpUDPOKRamp, fg) {
		t.Fatalf("all-parked timeline group painted UDP-OK color %+v", fg)
	}
	if fg != pal.Parked {
		t.Fatalf("all-parked timeline group painted %+v, want Parked %+v", fg, pal.Parked)
	}

	// Up proxies with udp="ok" must still select the UDP-OK ramp.
	mUp := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	mUp.colorDepth = tui.DepthTrue
	mUp.proxyHeatmapStyle = heatmapTimeline
	mUp.proxyCells = []proxyCell{
		{index: 1, state: connect.ProxyCellUp, bucket: 0},
		{index: 2, state: connect.ProxyCellUp, bucket: 0},
	}
	mUp.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, UDP: "ok"},
		2: {Index: 2, UDP: "ok"},
	}
	bUp := tui.New(20, 2)
	mUp.drawProxyTimeline(bUp)
	if got := mUp.proxyTimeline[0].cells[0].udp; got != proxyUDPClassOK {
		t.Fatalf("up(ok) timeline group udp = %d, want ok (%d)", got, proxyUDPClassOK)
	}
	if fg := bUp.Cell(labelW, 0).Style.FG; !inRamp(pal.UpUDPOKRamp, fg) {
		t.Fatalf("up(ok) timeline group painted %+v, want UpUDPOKRamp", fg)
	}
}

func TestHeatmapDenseParkedCellsNotUDPOK(t *testing.T) {
	pal := tui.HeatmapPaletteDepth(tui.DepthTrue)
	inRamp := func(ramp [8]tui.Color, col tui.Color) bool {
		for _, c := range ramp {
			if c == col {
				return true
			}
		}
		return false
	}

	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.colorDepth = tui.DepthTrue
	m.proxyCells = []proxyCell{
		{index: 1, state: connect.ProxyCellParked, bucket: 0},
		{index: 2, state: connect.ProxyCellParked, bucket: 0},
	}
	b := tui.New(1, 2)
	m.drawProxyGrid(b)
	c := b.Cell(0, 0)
	if c.Style.FG != pal.Parked || c.Style.BG != pal.Parked {
		t.Fatalf("dense parked cell got FG=%+v BG=%+v, want Parked %+v on both halves", c.Style.FG, c.Style.BG, pal.Parked)
	}

	mUp := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	mUp.colorDepth = tui.DepthTrue
	mUp.proxyCells = []proxyCell{
		{index: 1, state: connect.ProxyCellUp, bucket: 0},
		{index: 2, state: connect.ProxyCellUp, bucket: 0},
	}
	mUp.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, UDP: "ok"},
		2: {Index: 2, UDP: "ok"},
	}
	bUp := tui.New(1, 2)
	mUp.drawProxyGrid(bUp)
	cUp := bUp.Cell(0, 0)
	if !inRamp(pal.UpUDPOKRamp, cUp.Style.FG) || !inRamp(pal.UpUDPOKRamp, cUp.Style.BG) {
		t.Fatalf("dense up(ok) cell got FG=%+v BG=%+v, want UpUDPOKRamp on both halves", cUp.Style.FG, cUp.Style.BG)
	}
}

func TestHelpOverlayDistinguishesHealthAndIPv6MonoSymbols(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.help = true
	b := tui.New(100, 30)
	m.drawHelp(b)
	var out string
	for y := 0; y < b.Height(); y++ {
		for x := 0; x < b.Width(); x++ {
			r := b.Cell(x, y).Rune
			if r == 0 {
				r = ' '
			}
			out += string(r)
		}
		out += "\n"
	}
	for _, want := range []string{"blocks", "6 v ! . ? x"} {
		if !containsString(out, want) {
			t.Fatalf("help overlay missing %q:\n%s", want, out)
		}
	}
}

func containsString(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
