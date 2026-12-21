package urnettools

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// The IPv6 UDP footer and legend must account for every IPv6 yes proxy as ok,
// unchecked or no UDP. A never-tried UDP result (empty IPv6UDP) is unchecked
// alongside explicit unknown results, both in the detail fallback and when the
// snapshot supplies the counts.
func TestHeatmapIPv6UDPUncheckedIncludesNeverTried(t *testing.T) {
	makeModel := func() *topModel {
		m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
		m.colorDepth = tui.DepthTrue
		m.proxyCells = []proxyCell{
			{index: 0, state: connect.ProxyCellUp, bucket: 1},
			{index: 1, state: connect.ProxyCellUp, bucket: 1},
			{index: 2, state: connect.ProxyCellUp, bucket: 1},
			{index: 3, state: connect.ProxyCellUp, bucket: 1},
			{index: 4, state: connect.ProxyCellUp, bucket: 1},
			{index: 5, state: connect.ProxyCellUp, bucket: 1},
		}
		m.proxyDetail = map[int]ProxyCellDetail{
			0: {Index: 0, State: connect.ProxyCellUp, UDP: "direct"},
			1: {Index: 1, State: connect.ProxyCellUp, IPv6: "yes", IPv6UDP: "yes"},
			2: {Index: 2, State: connect.ProxyCellUp, IPv6: "yes", IPv6UDP: "unknown"},
			3: {Index: 3, State: connect.ProxyCellUp, IPv6: "yes", IPv6UDP: ""},
			4: {Index: 4, State: connect.ProxyCellUp, IPv6: "yes", IPv6UDP: "no"},
			5: {Index: 5, State: connect.ProxyCellUp, IPv6: "no"},
		}
		return m
	}
	check := func(t *testing.T, m *topModel, wantFooter, wantLegend []string) {
		t.Helper()
		fb := tui.New(120, 2)
		m.drawIPv6LayerFooter(fb, 0)
		footer := fb.String()
		for _, want := range wantFooter {
			if !strings.Contains(footer, want) {
				t.Errorf("IPv6 footer missing %q:\n%s", want, footer)
			}
		}
		lb := tui.New(88, 2)
		m.drawProxyIPv6Legend(lb, 0)
		legend := lb.String()
		for _, want := range wantLegend {
			if !strings.Contains(legend, want) {
				t.Errorf("IPv6 legend missing %q:\n%s", want, legend)
			}
		}
	}

	t.Run("detail fallback", func(t *testing.T) {
		m := makeModel()
		m.snap = &NodeSnapshot{}
		check(t, m,
			[]string{"1 ok  2 unchecked  1 no UDP"},
			[]string{"4 yes", "(udp: 1 ok, 2 unch, 1 no)"},
		)
	})

	t.Run("snapshot residual", func(t *testing.T) {
		m := makeModel()
		m.snap = &NodeSnapshot{}
		m.snap.Proxies.IPv6 = &SnapshotProxyIPv6{Yes: 5, No: 1, UDPYes: 2, UDPNo: 1, UDPUnknown: 1}
		check(t, m,
			[]string{"2 ok  2 unchecked  1 no UDP"},
			[]string{"5 yes", "(udp: 2 ok, 2 unch, 1 no)"},
		)
	})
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
				if s == heatmapSonar {
					arm := float64(sm.now().UnixNano()) / 1e9
					for i, c := range sm.proxyCells[:2] {
						want := sonarFade(sm.proxyCellStyleFor(c, c.bucket), sonarGlow(sonarAge(arm, sonarAngle(i, len(sm.proxyCells))))).FG
						if fg == want {
							sawIPv6Color = true
						}
					}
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
		"1 - 9, 0         go to a page",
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

func TestHeatmapIPv6AuroraMonoUsesIPv6Symbols(t *testing.T) {
	m := newTestModel(tui.MonoTheme(), topProviders(1), &fakeClock{t: topBase})
	m.proxyHeatmapStyle = heatmapAurora
	m.proxyHeatmapIPv6 = true
	m.proxyCells = []proxyCell{
		{index: 1, state: connect.ProxyCellUp, bucket: 3},
		{index: 2, state: connect.ProxyCellUp, bucket: 3},
		{index: 3, state: connect.ProxyCellDead, bucket: 3},
	}
	m.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, IPv6: "yes", IPv6UDP: "yes"},
		2: {Index: 2, IPv6: "no"},
		3: {Index: 3, IPv6: "yes", IPv6UDP: "yes"},
	}
	b := tui.New(24, 6)
	m.drawProxyAurora(b)
	var body strings.Builder
	for y := 0; y < b.Height()-1; y++ {
		for x := 0; x < b.Width(); x++ {
			body.WriteRune(b.Cell(x, y).Rune)
		}
	}
	got := body.String()
	for _, want := range []rune{'6', '.', 'x'} {
		if !strings.ContainsRune(got, want) {
			t.Fatalf("mono aurora IPv6 layer missing symbol %q in %q", want, got)
		}
	}
	for _, bad := range []rune{':', '+', '#'} {
		if strings.ContainsRune(got, bad) {
			t.Fatalf("mono aurora IPv6 layer used ASCII intensity glyph %q in %q", bad, got)
		}
	}

	// Non-mono ASCII theme still renders ASCII intensity glyphs.
	asciiTheme := tui.DefaultTheme()
	asciiTheme.ASCII = true
	mASCII := newTestModel(asciiTheme, topProviders(1), &fakeClock{t: topBase})
	mASCII.proxyHeatmapStyle = heatmapAurora
	mASCII.proxyHeatmapIPv6 = true
	mASCII.proxyCells = m.proxyCells
	mASCII.proxyDetail = m.proxyDetail
	bASCII := tui.New(24, 6)
	mASCII.drawProxyAurora(bASCII)
	sawWave := false
	for y := 0; y < bASCII.Height()-1; y++ {
		for x := 0; x < bASCII.Width(); x++ {
			switch bASCII.Cell(x, y).Rune {
			case '.', ':', '+', '#':
				sawWave = true
			}
		}
	}
	if !sawWave {
		t.Fatalf("non-mono ASCII aurora IPv6 layer did not use wave intensity glyphs")
	}
}

func TestHeatmapIPv6DenseMonoGridUsesIPv6Symbols(t *testing.T) {
	m := newTestModel(tui.MonoTheme(), topProviders(1), &fakeClock{t: topBase})
	m.proxyHeatmapIPv6 = true
	m.proxyCells = make([]proxyCell, 200)
	m.proxyDetail = make(map[int]ProxyCellDetail, 200)
	for i := 0; i < 200; i++ {
		idx := i + 1
		switch {
		case i < 70:
			m.proxyCells[i] = proxyCell{index: idx, state: connect.ProxyCellUp, bucket: 2}
			m.proxyDetail[idx] = ProxyCellDetail{Index: idx, IPv6: "yes", IPv6UDP: "yes"}
		case i < 140:
			m.proxyCells[i] = proxyCell{index: idx, state: connect.ProxyCellUp, bucket: 2}
			m.proxyDetail[idx] = ProxyCellDetail{Index: idx, IPv6: "no"}
		default:
			m.proxyCells[i] = proxyCell{index: idx, state: connect.ProxyCellDead, bucket: 0}
			m.proxyDetail[idx] = ProxyCellDetail{Index: idx, IPv6: "yes", IPv6UDP: "yes"}
		}
	}
	b := tui.New(20, 6)
	m.drawProxyGrid(b)
	var grid strings.Builder
	for y := 0; y < b.Height()-1; y++ {
		for x := 0; x < b.Width(); x++ {
			grid.WriteRune(b.Cell(x, y).Rune)
		}
	}
	got := grid.String()
	for _, want := range []rune{'6', '.', 'x'} {
		if !strings.ContainsRune(got, want) {
			t.Fatalf("dense mono IPv6 grid missing symbol %q in %q", want, got)
		}
	}
	if strings.ContainsRune(got, '█') {
		t.Fatalf("dense mono IPv6 grid fell back to solid block in %q", got)
	}
}

func TestHeatmapIPv6ColorblindGridUsesIPv6Symbols(t *testing.T) {
	// Sparse grid: IPv6 "no" and "unknown" must be distinguished by symbol,
	// not both drawn as a dim dot.
	mSparse := newTestModel(mustTheme(t, "colorblind"), topProviders(1), &fakeClock{t: topBase})
	mSparse.proxyHeatmapIPv6 = true
	mSparse.proxyCells = []proxyCell{
		{index: 1, state: connect.ProxyCellUp, bucket: 2},
		{index: 2, state: connect.ProxyCellUp, bucket: 2},
		{index: 3, state: connect.ProxyCellUp, bucket: 2},
		{index: 4, state: connect.ProxyCellDead, bucket: 0},
	}
	mSparse.proxyDetail = map[int]ProxyCellDetail{
		1: {Index: 1, IPv6: "yes", IPv6UDP: "yes"},
		2: {Index: 2, IPv6: "no"},
		3: {Index: 3, IPv6: "unknown"},
		4: {Index: 4, IPv6: "yes", IPv6UDP: "yes"},
	}
	bSparse := tui.New(20, 6)
	mSparse.drawProxyGrid(bSparse)
	var sparseGrid strings.Builder
	for y := 0; y < bSparse.Height()-1; y++ {
		for x := 0; x < bSparse.Width(); x++ {
			sparseGrid.WriteRune(bSparse.Cell(x, y).Rune)
		}
	}
	gotSparse := sparseGrid.String()
	for _, want := range []rune{'6', '.', '?', 'x'} {
		if !strings.ContainsRune(gotSparse, want) {
			t.Fatalf("sparse colorblind IPv6 grid missing symbol %q in %q", want, gotSparse)
		}
	}
	if strings.ContainsRune(gotSparse, '∙') {
		t.Fatalf("sparse colorblind IPv6 grid used ambiguous dot in %q", gotSparse)
	}

	// Dense grid: must also use IPv6 symbols rather than solid/half blocks.
	mDense := newTestModel(mustTheme(t, "colorblind"), topProviders(1), &fakeClock{t: topBase})
	mDense.proxyHeatmapIPv6 = true
	mDense.proxyCells = make([]proxyCell, 200)
	mDense.proxyDetail = make(map[int]ProxyCellDetail, 200)
	for i := 0; i < 200; i++ {
		idx := i + 1
		switch {
		case i < 50:
			mDense.proxyCells[i] = proxyCell{index: idx, state: connect.ProxyCellUp, bucket: 2}
			mDense.proxyDetail[idx] = ProxyCellDetail{Index: idx, IPv6: "yes", IPv6UDP: "yes"}
		case i < 100:
			mDense.proxyCells[i] = proxyCell{index: idx, state: connect.ProxyCellUp, bucket: 2}
			mDense.proxyDetail[idx] = ProxyCellDetail{Index: idx, IPv6: "no"}
		case i < 150:
			mDense.proxyCells[i] = proxyCell{index: idx, state: connect.ProxyCellUp, bucket: 2}
			mDense.proxyDetail[idx] = ProxyCellDetail{Index: idx, IPv6: "unknown"}
		default:
			mDense.proxyCells[i] = proxyCell{index: idx, state: connect.ProxyCellDead, bucket: 0}
			mDense.proxyDetail[idx] = ProxyCellDetail{Index: idx, IPv6: "yes", IPv6UDP: "yes"}
		}
	}
	bDense := tui.New(20, 6)
	mDense.drawProxyGrid(bDense)
	var denseGrid strings.Builder
	for y := 0; y < bDense.Height()-1; y++ {
		for x := 0; x < bDense.Width(); x++ {
			denseGrid.WriteRune(bDense.Cell(x, y).Rune)
		}
	}
	gotDense := denseGrid.String()
	for _, want := range []rune{'6', '.', '?', 'x'} {
		if !strings.ContainsRune(gotDense, want) {
			t.Fatalf("dense colorblind IPv6 grid missing symbol %q in %q", want, gotDense)
		}
	}
	for _, bad := range []rune{'█', '▀', '▄'} {
		if strings.ContainsRune(gotDense, bad) {
			t.Fatalf("dense colorblind IPv6 grid used block glyph %q in %q", bad, gotDense)
		}
	}
}

func TestHeatmapIPv6LayerFetchStaysPendingDuringThrottle(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 20)
	m.proxyDetailAt = topBase

	pressRune(m, 'h')
	if !m.proxyLayerFetch {
		t.Fatal("pressing h did not request a proxy detail fetch")
	}

	// At +2s, the 5s throttle blocks dispatch; the request must stay pending.
	if m.wantProxyDetail(topBase.Add(2 * time.Second)) {
		t.Fatal("wantProxyDetail dispatched before 5s throttle elapsed")
	}
	if !m.proxyLayerFetch {
		t.Fatal("proxyLayerFetch was cleared while throttle blocked dispatch")
	}

	// At +5s, the pending request dispatches and clears itself.
	if !m.wantProxyDetail(topBase.Add(5 * time.Second)) {
		t.Fatal("wantProxyDetail did not dispatch once 5s throttle elapsed")
	}
	if m.proxyLayerFetch {
		t.Fatal("proxyLayerFetch remained set after dispatch")
	}
}

func TestHeatmapIPv6TitleMatchesGridFallback(t *testing.T) {
	m := topHeatGridModel(t, tui.DefaultTheme(), 100)
	m.snap.Proxies.UDP = &SnapshotProxyUDP{OK: 80, Unchecked: 20}
	m.snap.Proxies.IPv6 = &SnapshotProxyIPv6{Yes: 10, No: 90}
	pressRune(m, 'h')

	// At 80x20 the Proxies box is too short for the grid + coverage rows and
	// falls back to health bars, so the title must stay "Proxies".
	small := tui.New(80, 20)
	renderFresh(m, small)
	smallText := small.String()
	if !strings.Contains(smallText, "dropped") {
		t.Fatalf("expected 80x16 frame to fall back to health bars:\n%s", smallText)
	}
	if strings.Contains(smallText, "Proxies [IPv6]") {
		t.Fatalf("small frame showed IPv6 title despite health-bar fallback:\n%s", smallText)
	}
	if !strings.Contains(smallText, "Proxies") {
		t.Fatalf("small frame missing Proxies title:\n%s", smallText)
	}

	// At 120x40 the grid renders, so the IPv6 title must appear.
	large := tui.New(120, 40)
	renderFresh(m, large)
	if !strings.Contains(large.String(), "Proxies [IPv6]") {
		t.Fatalf("large frame missing Proxies [IPv6] title when grid renders")
	}
}
