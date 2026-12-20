package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
	"github.com/urnetwork/connect/internal/tui/tcellui"
)

func pressSpecial(m *topModel, k tcellui.Key) topEffect {
	return m.handle(tcellui.Event{Kind: tcellui.EventKey, Key: k})
}

func menuModel(t *testing.T) (*topModel, string) {
	t.Helper()
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.apply(0, topFlowing(t), nil)
	m.settingsPath = filepath.Join(t.TempDir(), "urnet-tools", "top.conf")
	return m, m.settingsPath
}

func TestTopMenuOpensAndClosesWithoutQuitting(t *testing.T) {
	m, _ := menuModel(t)
	pressKey(m, 'm')
	if !m.menu {
		t.Fatal("m must open the menu")
	}
	if eff := pressSpecial(m, tcellui.KeyEsc); eff != topNone || m.menu || m.quit {
		t.Fatalf("Esc must close the menu and stay in top (eff=%v menu=%v quit=%v)", eff, m.menu, m.quit)
	}
	pressKey(m, 'm')
	pressKey(m, 'm')
	if m.menu {
		t.Fatal("m again must close it")
	}
}

func TestTopLifetimeResetRequiresConfirmation(t *testing.T) {
	for _, row := range []int{topMenuResetLifetime, topMenuResetClients} {
		m, _ := menuModel(t)
		pressKey(m, 'm')
		m.menuSel = row
		pressSpecial(m, tcellui.KeyEnter)
		if !m.resetLifetimeConfirm {
			t.Fatalf("row %d: reset should require confirmation", row)
		}
		pressKey(m, 'r')
		if m.resetLifetimeConfirm || m.menuNote != "reset cancelled" {
			t.Fatalf("row %d: lowercase confirmation must cancel: %q", row, m.menuNote)
		}
		pressSpecial(m, tcellui.KeyEnter)
		pressSpecial(m, tcellui.KeyEsc)
		if m.resetLifetimeConfirm || m.menuNote != "reset cancelled" {
			t.Fatalf("row %d: escape must cancel: %q", row, m.menuNote)
		}
		pressSpecial(m, tcellui.KeyEnter)
		if eff := pressSpecial(m, tcellui.KeyCtrlC); eff != topQuit {
			t.Fatalf("row %d: ctrl-c during confirmation must quit, got %v", row, eff)
		}
	}
}

func TestTopMenuStillQuitsWithQAndCtrlC(t *testing.T) {
	for name, ev := range map[string]tcellui.Event{
		"q":      {Kind: tcellui.EventRune, Rune: 'q'},
		"ctrl-c": {Kind: tcellui.EventKey, Key: tcellui.KeyCtrlC},
	} {
		m, _ := menuModel(t)
		pressKey(m, 'm')
		if eff := m.handle(ev); eff != topQuit {
			t.Errorf("%s in the menu must quit, got %v", name, eff)
		}
	}
}

// The menu owns the keyboard while it is open: a stray w or g must not toggle
// the screen behind it.
func TestTopMenuSwallowsOtherKeys(t *testing.T) {
	m, _ := menuModel(t)
	m.rt.gOK = true
	m.rt.ok = true
	pressKey(m, 'm')
	for _, r := range []rune{'w', 'g', '?', '+', '-'} {
		pressKey(m, r)
	}
	pressSpecial(m, tcellui.KeyTab)
	if m.winLevel != topGraphWindowDefault || m.rt.showing || m.help || m.interval != topDefaultInterval || m.cur != 0 {
		t.Fatalf("keys leaked through the menu: level=%q goroutines=%v help=%v interval=%v", topGraphWindowNames[m.winLevel], m.rt.showing, m.help, m.interval)
	}
}

// The new themes are reachable through the settings store: a saved top.conf
// naming them loads back as that choice, not as nothing.
func TestLoadTopSettingsAcceptsNewThemes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "top.conf")
	for _, name := range []string{"high-contrast", "colorblind"} {
		if err := os.WriteFile(path, []byte("theme = "+name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := loadTopSettings(path); got.Theme != name {
			t.Errorf("theme %q did not load: %+v", name, got)
		}
	}
}

func TestTopMenuCyclesTheme(t *testing.T) {
	m, path := menuModel(t)
	pressKey(m, 'm')
	names := tui.ThemeNames()
	if m.theme.Name != names[0] {
		t.Fatalf("test starts on %q", m.theme.Name)
	}
	pressSpecial(m, tcellui.KeyRight)
	if m.theme.Name != names[1] {
		t.Fatalf("Right -> %q, want %q", m.theme.Name, names[1])
	}
	pressSpecial(m, tcellui.KeyLeft)
	pressSpecial(m, tcellui.KeyLeft) // wraps to the last
	if m.theme.Name != names[len(names)-1] {
		t.Fatalf("Left from the first must wrap to %q, got %q", names[len(names)-1], m.theme.Name)
	}
	if got := loadTopSettings(path); got.Theme != names[len(names)-1] {
		t.Fatalf("the choice was not saved: %+v", got)
	}
}

func TestTopMenuCyclesGraphStyleAndItShowsOnScreen(t *testing.T) {
	m, path := menuModel(t)
	pressKey(m, 'm')
	pressKey(m, 'j') // select the graph row
	if m.menuSel != topMenuGraph {
		t.Fatalf("sel = %d", m.menuSel)
	}
	pressKey(m, 'l')
	if m.graph != tui.GraphBlock {
		t.Fatalf("graph = %v, want block", m.graph)
	}
	pressSpecial(m, tcellui.KeyEsc)
	txt, _ := showOnSim(t, m, 120, 40)
	if !strings.Contains(txt, "█") || strings.ContainsAny(txt, "⣀⣿⣴") {
		t.Fatalf("block style not drawn:\n%s", txt)
	}
	m.graph = tui.GraphBraille
	txt, _ = showOnSim(t, m, 120, 40)
	if !strings.ContainsAny(txt, "⣀⣿⣴") {
		t.Fatal("braille not drawn")
	}
	if got := loadTopSettings(path); got.Graph != "block" {
		t.Fatalf("saved graph = %+v", got)
	}
}

func TestTopMenuSelectionWraps(t *testing.T) {
	m, _ := menuModel(t)
	pressKey(m, 'm')
	pressKey(m, 'k')
	if m.menuSel != topMenuRows-1 {
		t.Fatalf("up from the first row = %d", m.menuSel)
	}
	pressKey(m, 'j')
	if m.menuSel != 0 {
		t.Fatalf("down from the last row = %d", m.menuSel)
	}
}

func TestTopMenuThemeChangeRecolorsTheScreen(t *testing.T) {
	m, _ := menuModel(t)
	before := tui.New(120, 40)
	m.render(before)
	pressKey(m, 'm')
	pressSpecial(m, tcellui.KeyRight) // default -> neon
	pressSpecial(m, tcellui.KeyEsc)
	after := tui.New(120, 40)
	m.render(after)
	// A theme changes color, not layout: the text is the same.
	if before.String() != after.String() {
		t.Fatal("changing the theme changed the text on screen")
	}
	th := m.theme
	if th.Name != "neon" {
		t.Fatalf("theme after one right press = %q, want neon", th.Name)
	}
	found := false
	w, h := after.Width(), after.Height()
	for y := 0; y < h && !found; y++ {
		for x := 0; x < w; x++ {
			c := after.Cell(x, y)
			if c.Rune != ' ' && (c.Style.FG == th.BillableGraph.History.FG || c.Style.FG == th.Graph.FG) {
				found = true
				break
			}
		}
	}
	if !found {
		t.Fatalf("%s's graph color appears nowhere on the screen", th.Name)
	}
}

func TestTopMenuThemeLockedByEnvironment(t *testing.T) {
	m, path := menuModel(t)
	m.theme = tui.MonoTheme()
	m.themeLocked = true
	pressKey(m, 'm')
	pressSpecial(m, tcellui.KeyRight)
	if m.theme.Name != "mono" {
		t.Fatalf("NO_COLOR must not be overridden by the menu, theme = %q", m.theme.Name)
	}
	if m.menuNote == "" {
		t.Error("the menu must say why nothing changed")
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("a refused change must not be saved")
	}
	// A saved theme must not override the environment either.
	m.applySettings(topSettings{Theme: "nord"})
	if m.theme.Name != "mono" {
		t.Fatalf("saved theme overrode the environment: %q", m.theme.Name)
	}
	if got := m.settings().Theme; got != "nord" {
		t.Fatalf("layout save changed preference: %q", got)
	}
}

func TestTopMenuSaveFailureIsReported(t *testing.T) {
	m, _ := menuModel(t)
	// A path under a regular file cannot be created.
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	m.settingsPath = filepath.Join(f, "sub", "top.conf")
	pressKey(m, 'm')
	pressSpecial(m, tcellui.KeyRight)
	if !strings.HasPrefix(m.menuNote, "could not save") {
		t.Fatalf("note = %q", m.menuNote)
	}
	if m.theme.Name == "default" {
		t.Fatal("a failed save must not undo the change on screen")
	}
}

func TestTopMenuNoPathMeansNoPersistence(t *testing.T) {
	m, _ := menuModel(t)
	m.settingsPath = ""
	pressKey(m, 'm')
	pressSpecial(m, tcellui.KeyRight)
	if m.menuNote != "" {
		t.Fatalf("no path is not an error: %q", m.menuNote)
	}
}

func TestTopSettingsRoundTripAndForgiveness(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a", "top.conf")
	got := loadTopSettings(path)
	if got.Theme != "" || got.Graph != "" || got.LayoutSideWidth != 0 || got.LayoutDividers != nil {
		t.Fatalf("missing file = %+v", got)
	}
	if err := saveTopSettings(path, topSettings{Theme: "dracula", Graph: "tty"}); err != nil {
		t.Fatal(err)
	}
	got = loadTopSettings(path)
	if got.Theme != "dracula" || got.Graph != "tty" || got.LayoutSideWidth != 0 || got.LayoutDividers != nil {
		t.Fatalf("round trip = %+v", got)
	}
	// No temp files left beside it.
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("leftovers: %v", entries)
	}
	// Garbage, stale names and comments are ignored, valid lines kept.
	os.WriteFile(path, []byte("# hi\n\nnonsense\ntheme = vaporwave\ngraph = \"block\"\nunknown = 1\ntheme=nord\n"), 0o644)
	if got := loadTopSettings(path); got.Theme != "nord" || got.Graph != "block" {
		t.Fatalf("forgiving read = %+v", got)
	}
	os.WriteFile(path, []byte{0xff, 0x00, '='}, 0o644)
	if got := loadTopSettings(path); got.Theme != "" || got.Graph != "" {
		t.Fatalf("binary garbage = %+v", got)
	}
}

// The layout keys round trip like the theme ones, and a corrupt file reads as
// the default layout.
func TestTopLayoutSettingsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "top.conf")
	if got := loadTopSettings(path); got.LayoutSideWidth != 0 || got.LayoutDividers != nil {
		t.Fatalf("missing file = %+v", got)
	}
	err := saveTopSettings(path, topSettings{LayoutSideWidth: 38, LayoutDividers: map[string]int{"left:proxies": 22, "side:resources": 12}})
	if err != nil {
		t.Fatal(err)
	}
	got := loadTopSettings(path)
	if got.LayoutSideWidth != 38 {
		t.Fatalf("side width = %d", got.LayoutSideWidth)
	}
	if got.LayoutDividers["left:proxies"] != 22 || got.LayoutDividers["side:resources"] != 12 {
		t.Fatalf("dividers = %v", got.LayoutDividers)
	}
	if len(got.LayoutDividers) != 2 {
		t.Fatalf("extra dividers = %v", got.LayoutDividers)
	}
	// A corrupt layout line reads as no layout, not a crash.
	os.WriteFile(path, []byte("layout.side_width = lots\nlayout.divider.left:proxies = -3\nlayout.side_width = 33\n"), 0o644)
	if got := loadTopSettings(path); got.LayoutSideWidth != 33 || got.LayoutDividers != nil {
		t.Fatalf("forgiving read = %+v", got)
	}
}

func TestTopSettingsApplyAtStart(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.applySettings(topSettings{Theme: "gruvbox", Graph: "tty"})
	if m.theme.Name != "gruvbox" || m.graph != tui.GraphTTY {
		t.Fatalf("theme=%q graph=%v", m.theme.Name, m.graph)
	}
	m.applySettings(topSettings{Theme: "nope", Graph: "nope"})
	if m.theme.Name != "gruvbox" || m.graph != tui.GraphTTY {
		t.Fatal("unknown names must leave the current choice alone")
	}
}

func TestTopMenuGoldenScreens(t *testing.T) {
	clock := &fakeClock{t: topBase}
	cases := []struct {
		name string
		th   tui.Theme
		set  func(m *topModel)
	}{
		{"top_menu_100x30", tui.DefaultTheme(), func(m *topModel) { pressKey(m, 'm') }},
		{"top_menu_graph_block_100x30", tui.DefaultTheme(), func(m *topModel) {
			pressKey(m, 'm')
			pressKey(m, 'j')
			pressKey(m, 'l')
		}},
		{"top_menu_mono_100x30", tui.MonoTheme(), func(m *topModel) {
			m.themeLocked = true
			pressKey(m, 'm')
			pressKey(m, 'l')
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clock.t = topBase
			m := newTestModel(c.th, topProviders(1), clock)
			m.apply(0, topFlowing(t), nil)
			c.set(m)
			got, _ := showOnSim(t, m, 100, 30)
			assertGolden(t, c.name, got)
		})
	}
}

func TestTopMenuFitsSmallTerminals(t *testing.T) {
	clock := &fakeClock{t: topBase}
	for _, sz := range [][2]int{{40, 8}, {50, 12}, {72, 20}, {30, 6}} {
		m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
		m.apply(0, topFlowing(t), nil)
		pressKey(m, 'm')
		got, _ := showOnSim(t, m, sz[0], sz[1])
		for i, line := range strings.Split(strings.TrimRight(got, "\n"), "\n") {
			if w := tui.StringWidth(line); w > sz[0] {
				t.Fatalf("%dx%d: row %d is %d wide", sz[0], sz[1], i, w)
			}
		}
	}
}

func TestTopMenuResetLayoutPersists(t *testing.T) {
	m, path := menuModel(t)
	m.layout = topLayout{SideWidth: 45, Dividers: map[string]int{"side:resources": 9, "left:events": 20}}
	m.saveSettings()
	pressKey(m, 'm')
	m.menuSel = topMenuResetLayout
	pressSpecial(m, tcellui.KeyEnter)
	if m.layout.SideWidth != 0 || len(m.layout.Dividers) != 0 || m.menuNote != "layout reset" {
		t.Fatalf("layout reset: %+v %q", m.layout, m.menuNote)
	}
	saved := loadTopSettings(path)
	if saved.LayoutSideWidth != 0 || len(saved.LayoutDividers) != 0 {
		t.Fatalf("saved layout = %+v", saved)
	}
}
