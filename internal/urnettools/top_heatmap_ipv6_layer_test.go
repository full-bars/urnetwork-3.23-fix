package urnettools

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
	"github.com/urnetwork/connect/internal/tui/tcellui"
)

func TestHeatmapIPv6LayerToggleRoundTripAndNotPersisted(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 100)
	dir := t.TempDir()
	m.settingsPath = filepath.Join(dir, "top.conf")
	if m.proxyHeatmapIPv6 {
		t.Fatal("IPv6 layer should be off by default")
	}
	if m.page != 0 {
		t.Fatalf("initial page = %d, want 0", m.page)
	}

	// Pressing h toggles IPv6 layer on without changing page.
	pressRune(m, 'h')
	if !m.proxyHeatmapIPv6 {
		t.Fatal("first press of h did not enable IPv6 layer")
	}
	if m.page != 0 {
		t.Fatalf("h changed page to %d, want 0", m.page)
	}

	// Settings save must not persist the layer choice.
	m.saveSettings()
	reloaded := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	reloaded.applySettings(loadTopSettings(m.settingsPath))
	if reloaded.proxyHeatmapIPv6 {
		t.Fatal("IPv6 layer must not be persisted in top.conf")
	}

	// Second press of h returns to health layer.
	pressRune(m, 'h')
	if m.proxyHeatmapIPv6 {
		t.Fatal("second press of h did not return to health layer")
	}

	// Overlays own input while open: h must not toggle behind them.
	for name, open := range map[string]func(*topModel){
		"help":     func(m *topModel) { m.help = true },
		"menu":     func(m *topModel) { m.menu = true },
		"panel":    func(m *topModel) { m.panel = "alerts" },
		"overview": func(m *topModel) { m.overview = true },
		"about":    func(m *topModel) { m.about = true },
	} {
		om := topHeatGridModel(t, tui.DefaultTheme(), 10)
		open(om)
		pressRune(om, 'h')
		if om.proxyHeatmapIPv6 {
			t.Errorf("key h toggled IPv6 layer while %s was open", name)
		}
	}
}

func TestHeatmapIPv6LayerCellColorsPerStateAndDepth(t *testing.T) {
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
				m.proxyHeatmapIPv6 = true
				m.proxyDetail = map[int]ProxyCellDetail{
					1: {Index: 1, IPv6: "yes", IPv6UDP: "yes"},
					2: {Index: 2, IPv6: "yes", IPv6UDP: ""},
					3: {Index: 3, IPv6: "yes", IPv6UDP: "unknown"},
					4: {Index: 4, IPv6: "yes", IPv6UDP: "no"},
					5: {Index: 5, IPv6: "yes", IPv6UDP: "mismatch"},
					6: {Index: 6, IPv6: "no"},
					7: {Index: 7, IPv6: "unknown"},
					8: {Index: 8, IPv6: "yes", IPv6UDP: "yes"},
				}
				pal := tui.HeatmapPaletteDepth(depth)
				cases := []struct {
					name string
					cell proxyCell
					want tui.Color
				}{
					{"ipv6_yes_udp_ok", proxyCell{index: 1, state: connect.ProxyCellUp}, pal.IPv6YesUDPOK},
					{"ipv6_yes_udp_unchecked", proxyCell{index: 2, state: connect.ProxyCellUp}, pal.IPv6YesUnchecked},
					{"ipv6_yes_udp_unknown", proxyCell{index: 3, state: connect.ProxyCellUp}, pal.IPv6YesUnchecked},
					{"ipv6_yes_no_udp_lime", proxyCell{index: 4, state: connect.ProxyCellUp}, pal.IPv6YesNoUDP},
					{"ipv6_yes_mismatch_lime", proxyCell{index: 5, state: connect.ProxyCellUp}, pal.IPv6YesNoUDP},
					{"ipv6_no", proxyCell{index: 6, state: connect.ProxyCellUp}, pal.IPv6No},
					{"ipv6_unknown", proxyCell{index: 7, state: connect.ProxyCellUp}, pal.IPv6Unknown},
					{"ipv6_not_probed", proxyCell{index: 99, state: connect.ProxyCellUp}, pal.IPv6Unknown},
					{"dead_keeps_dead_color", proxyCell{index: 8, state: connect.ProxyCellDead}, pal.Dead},
				}
				for _, tc := range cases {
					got := m.proxyCellStyleFor(tc.cell, 0)
					if got.FG != tc.want {
						t.Errorf("depth=%d %s: FG=%+v, want %+v", depth, tc.name, got.FG, tc.want)
					}
				}
			})
		}
	}
}

func TestHeatmapIPv6LayerYesNoUDPGetsLimeCellInGrid(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.proxyHeatmapIPv6 = true
	m.proxyCells = []proxyCell{
		{index: 1, state: connect.ProxyCellUp, bucket: 2},
		{index: 2, state: connect.ProxyCellUp, bucket: 2},
		{index: 3, state: connect.ProxyCellDead, bucket: 0},
	}
	m.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, IPv6: "yes", IPv6UDP: "no"},
		2: {Index: 2, IPv6: "yes", IPv6UDP: "yes"},
		3: {Index: 3, IPv6: "yes", IPv6UDP: "yes"},
	}
	b := tui.New(40, 6)
	m.drawProxyGrid(b)

	pal := tui.HeatmapPaletteDepth(tui.DepthTrue)
	layout := newProxyGridLayout(len(m.proxyCells), 40, 5)
	x1, y1, _ := layout.cellFor(0)
	x2, y2, _ := layout.cellFor(1)
	x3, y3, _ := layout.cellFor(2)
	if got := b.Cell(x1, y1).Style.FG; got != pal.IPv6YesNoUDP {
		t.Fatalf("proxy 1 (IPv6 yes, no UDP) FG = %+v, want lime %+v", got, pal.IPv6YesNoUDP)
	}
	if got := b.Cell(x2, y2).Style.FG; got != pal.IPv6YesUDPOK {
		t.Fatalf("proxy 2 (IPv6 yes, UDP ok) FG = %+v, want blue %+v", got, pal.IPv6YesUDPOK)
	}
	if got := b.Cell(x3, y3).Style.FG; got != pal.Dead {
		t.Fatalf("proxy 3 (dead) FG = %+v, want dead %+v", got, pal.Dead)
	}
}

func TestHeatmapIPv6LayerLegendSwitchesAndMatchesColors(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 100)
	m.snap.Proxies.IPv6 = &SnapshotProxyIPv6{
		Yes:        12,
		No:         70,
		Unknown:    4,
		NotProbed:  10,
		UDPYes:     7,
		UDPNo:      2,
		UDPUnknown: 3,
	}

	// Health layer legend
	bHealth := tui.New(88, 12)
	m.drawProxyGrid(bHealth)
	healthRow := strings.Split(bHealth.String(), "\n")[11]
	if !strings.Contains(healthRow, "up") || !strings.Contains(healthRow, "dead") {
		t.Fatalf("health legend missing health states: %q", healthRow)
	}

	// Toggle to IPv6 layer
	pressRune(m, 'h')
	bV6 := tui.New(88, 12)
	m.drawProxyGrid(bV6)
	v6Row := strings.Split(bV6.String(), "\n")[11]
	for _, want := range []string{"IPv6", "12 yes", "70 no", "4 unknown", "10 not probed", "7 ok", "3 unch", "2 no"} {
		if !strings.Contains(v6Row, want) {
			t.Fatalf("IPv6 legend missing %q: %q", want, v6Row)
		}
	}

	// Verify legend colors match the IPv6 palette.
	pal := tui.HeatmapPaletteDepth(tui.DepthTrue)
	sawYesBlue, sawUnchBlue, sawLime, sawNoSlate := false, false, false, false
	for x := 0; x < bV6.Width(); x++ {
		switch bV6.Cell(x, 11).Style.FG {
		case pal.IPv6YesUDPOK:
			sawYesBlue = true
		case pal.IPv6YesUnchecked:
			sawUnchBlue = true
		case pal.IPv6YesNoUDP:
			sawLime = true
		case pal.IPv6No:
			sawNoSlate = true
		}
	}
	if !sawYesBlue || !sawUnchBlue || !sawLime || !sawNoSlate {
		t.Fatalf("IPv6 legend missing matching colors: yesBlue=%v unchBlue=%v lime=%v noSlate=%v row=%q",
			sawYesBlue, sawUnchBlue, sawLime, sawNoSlate, v6Row)
	}
}

func TestHeatmapIPv6LayerHitTestingPopupAndAllStyles(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 900)
	m.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, Addr: "198.51.100.1:1080", UDP: "ok", IPv6: "yes", IPv6UDP: "no", IPv6Exit: "2001:db8::1"},
	}

	// Render full frame in health layer and capture hit test.
	bHealth := tui.New(120, 40)
	renderFresh(m, bHealth)
	healthW, healthH := m.proxyGridW, m.proxyGridH
	healthHit := m.proxyCellAt(1, 0)

	// Toggle IPv6 layer and verify identical grid dimensions and hit test.
	pressRune(m, 'h')
	bV6 := tui.New(120, 40)
	renderFresh(m, bV6)
	if m.proxyGridW != healthW || m.proxyGridH != healthH {
		t.Fatalf("grid size changed on layer toggle: health=%dx%d ipv6=%dx%d", healthW, healthH, m.proxyGridW, m.proxyGridH)
	}
	v6Hit := m.proxyCellAt(1, 0)
	if len(v6Hit) == 0 || len(v6Hit) != len(healthHit) || v6Hit[0] != healthHit[0] {
		t.Fatalf("hit test differed between layers: health=%v ipv6=%v", healthHit, v6Hit)
	}

	// Popup opens on click in IPv6 layer and includes IPv6 exit and IPv6 UDP.
	m.mouseHandle(mouseEv(tcellui.MousePress, tcellui.MouseLeft, m.proxyPopupRect.X+1, m.proxyPopupRect.Y))
	if !m.proxyPopup {
		t.Fatal("click in IPv6 layer did not open proxy popup")
	}
	info := strings.Join(m.proxyCellInfo(1), "\n")
	if !strings.Contains(info, "IPv6 exit: yes (2001:db8::1)") || !strings.Contains(info, "IPv6 UDP: no UDP") {
		t.Fatalf("popup missing IPv6 lines:\n%s", info)
	}

	// Every heatmap style draws in the IPv6 layer without panics and keeps the m menu working.
	pal := tui.HeatmapPaletteDepth(tui.DepthTrue)
	for _, s := range heatmapStyles {
		sm := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
		sm.proxyHeatmapStyle = s
		sm.proxyHeatmapIPv6 = true
		sm.proxyCells = []proxyCell{
			{index: 1, state: connect.ProxyCellUp, bucket: 3},
			{index: 2, state: connect.ProxyCellUp, bucket: 3},
			{index: 3, state: connect.ProxyCellDead, bucket: 0},
		}
		sm.proxyDetail = map[int]ProxyCellDetail{
			1: {Index: 1, IPv6: "yes", IPv6UDP: "no"},
			2: {Index: 2, IPv6: "yes", IPv6UDP: "yes"},
		}
		b := tui.New(60, 12)
		sm.drawProxyHeatmap(b)
		sawIPv6Color := false
		for y := 0; y < b.Height()-1; y++ {
			for x := 0; x < b.Width(); x++ {
				fg := b.Cell(x, y).Style.FG
				if fg == pal.IPv6YesNoUDP || fg == pal.IPv6YesUDPOK {
					sawIPv6Color = true
				}
			}
		}
		if !sawIPv6Color {
			t.Errorf("style %s in IPv6 layer did not paint any IPv6 color", s)
		}
	}

	// Menu still cycles heatmap styles while IPv6 layer is active.
	m.proxyPopup = false
	pressRune(m, 'm')
	if !m.menu {
		t.Fatal("m did not open menu in IPv6 layer")
	}
	m.menuSel = topMenuHeatmap
	m.menuCycle(1)
	if m.proxyHeatmapStyle != heatmapAurora {
		t.Fatalf("menu cycle in IPv6 layer gave style %v, want Aurora", m.proxyHeatmapStyle)
	}
}

func TestHeatmapHelpMentionsKeyHAndPalette(t *testing.T) {
	joined := strings.Join(helpLines, "\n")
	for _, want := range []string{
		"1 - 9            go to a page",
		"h                toggle Proxies heatmap between health and IPv6",
		"IPv6 layer (h):",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("helpLines missing %q", want)
		}
	}
}

func TestTopProxyGridLayersGolden120x40(t *testing.T) {
	makeModel := func() *topModel {
		m := topHeatGridModel(t, tui.DefaultTheme(), 900)
		m.snap.Proxies.UDP = &SnapshotProxyUDP{
			OK:        610,
			NoRelay:   42,
			Mismatch:  8,
			Unknown:   10,
			Unchecked: 158,
		}
		m.snap.Proxies.IPv6 = &SnapshotProxyIPv6{
			Yes:        120,
			No:         500,
			Unknown:    60,
			NotProbed:  148,
			UDPYes:     85,
			UDPNo:      15,
			UDPUnknown: 20,
		}
		m.proxyDetail = make(map[int]ProxyCellDetail, len(m.proxyCells))
		for _, c := range m.proxyCells {
			if c.index == 0 {
				continue
			}
			d := ProxyCellDetail{Index: c.index, UDP: "unchecked", IPv6: "unknown"}
			switch c.index % 10 {
			case 0, 1, 2, 3, 4, 5:
				d.UDP = "ok"
			case 6:
				d.UDP = "no_relay"
			}
			switch c.index % 7 {
			case 0:
				d.IPv6, d.IPv6UDP = "yes", "yes"
			case 1:
				d.IPv6, d.IPv6UDP = "yes", "no"
			case 2:
				d.IPv6, d.IPv6UDP = "yes", "unknown"
			case 3, 4, 5:
				d.IPv6 = "no"
			}
			m.proxyDetail[c.index] = d
		}
		return m
	}

	mHealth := makeModel()
	healthGot, _ := showOnSim(t, mHealth, 120, 40)
	assertGolden(t, "top_proxy_grid_health_120x40", healthGot)

	mIPv6 := makeModel()
	pressRune(mIPv6, 'h')
	ipv6Got, _ := showOnSim(t, mIPv6, 120, 40)
	assertGolden(t, "top_proxy_grid_ipv6_120x40", ipv6Got)
}
