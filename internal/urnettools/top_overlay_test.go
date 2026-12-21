package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
	"github.com/urnetwork/connect/internal/tui/tcellui"
)

func overlayModelWithRatio(t *testing.T, ratio float64, theme tui.Theme, mode string) *topModel {
	t.Helper()
	m, clock := liveModel(t, time.Second)
	m.theme = theme
	m.graph = tui.GraphBraille
	m.graphMode = mode
	m.winLevel = topGraphWindowDefault
	const mib = 1 << 20
	for i := 0; i < 60; i++ {
		b := (0.8 + float64((i%7)*3)/10.0) * mib
		switch {
		case i == 18:
			b = 4.0 * mib
		case i == 42:
			b = 3.2 * mib
		}
		tot := b * ratio
		if i == 28 {
			// Give Total an unbilled spike of its own so T and B peaks sit apart.
			tot = b * ratio * 1.45
		}
		at := topBase.Add(time.Duration(i+1) * time.Second)
		m.winRing.push(at.UnixNano(), time.Second, b, tot)
	}
	clock.t = topBase.Add(time.Minute)
	return m
}

func TestTopOverlayToggleMenuAndResetLayout(t *testing.T) {
	m, path := menuModel(t)
	if got := m.currentGraphMode(); got != topGraphModeSplit {
		t.Fatalf("default graph mode = %q, want %q", got, topGraphModeSplit)
	}
	// Saving defaults must not write a non-split graph.mode into a fresh config.
	m.saveSettings()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "graph.mode") {
		t.Fatalf("default split mode should not write graph.mode:\n%s", raw)
	}

	// O cycles split -> overlay -> overlay-mirrored -> tide -> split and persists each step.
	pressKey(m, 'O')
	if m.currentGraphMode() != topGraphModeOverlay {
		t.Fatalf("after first O: mode = %q, want %q", m.currentGraphMode(), topGraphModeOverlay)
	}
	if got := loadTopSettings(path).GraphMode; got != topGraphModeOverlay {
		t.Fatalf("saved mode = %q, want %q", got, topGraphModeOverlay)
	}

	pressKey(m, 'O')
	if m.currentGraphMode() != topGraphModeOverlayMirrored {
		t.Fatalf("after second O: mode = %q, want %q", m.currentGraphMode(), topGraphModeOverlayMirrored)
	}
	if got := loadTopSettings(path).GraphMode; got != topGraphModeOverlayMirrored {
		t.Fatalf("saved mode = %q, want %q", got, topGraphModeOverlayMirrored)
	}

	pressKey(m, 'O')
	if m.currentGraphMode() != topGraphModeTide || loadTopSettings(path).GraphMode != topGraphModeTide {
		t.Fatal("third O did not persist tide")
	}
	pressKey(m, 'O')
	if m.currentGraphMode() != topGraphModeSplit {
		t.Fatalf("after fourth O: mode = %q, want %q", m.currentGraphMode(), topGraphModeSplit)
	}
	if got := loadTopSettings(path).GraphMode; got != "" {
		t.Fatalf("saved split mode = %q, want empty", got)
	}

	// Menu Graphs row cycles the mode too.
	pressKey(m, 'm')
	m.menuSel = topMenuGraphMode
	pressSpecial(m, tcellui.KeyRight)
	if m.currentGraphMode() != topGraphModeOverlay {
		t.Fatalf("menu Right: mode = %q, want %q", m.currentGraphMode(), topGraphModeOverlay)
	}
	pressSpecial(m, tcellui.KeyRight)
	pressSpecial(m, tcellui.KeyRight)
	if m.currentGraphMode() != topGraphModeTide {
		t.Fatal("menu missed tide")
	}
	// Reset layout must also reset graphs back to split.
	m.layout.SideWidth = 36
	m.menuSel = topMenuResetLayout
	pressSpecial(m, tcellui.KeyEnter)
	if m.currentGraphMode() != topGraphModeSplit {
		t.Fatalf("Reset layout did not reset graph mode: got %q", m.currentGraphMode())
	}
	if m.layout.SideWidth != 0 {
		t.Fatalf("Reset layout did not clear SideWidth: got %d", m.layout.SideWidth)
	}
	if got := loadTopSettings(path).GraphMode; got != "" {
		t.Fatalf("Reset layout persisted non-split graph mode: %q", got)
	}

	// Unknown graph.mode in top.conf falls back to split.
	if err := os.WriteFile(path, []byte("graph.mode = bogus\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reloaded, _ := menuModel(t)
	reloaded.applySettings(loadTopSettings(path))
	if reloaded.currentGraphMode() != topGraphModeSplit {
		t.Fatalf("unknown graph.mode loaded as %q, want split", reloaded.currentGraphMode())
	}
}

func TestTopOverlayGoldenFrames(t *testing.T) {
	colorblind, ok := tui.ThemeByName("colorblind")
	if !ok {
		t.Fatal("colorblind theme not found")
	}
	mono := tui.MonoTheme()
	def := tui.DefaultTheme()

	cases := []struct {
		name  string
		ratio float64
		theme tui.Theme
		mode  string
		w, h  int
		mono  bool
	}{
		{"3x_overlay_default_80x24", 3, def, topGraphModeOverlay, 80, 24, false},
		{"3x_overlay_default_200x40", 3, def, topGraphModeOverlay, 200, 40, false},
		{"3x_overlay_mono_80x24", 3, mono, topGraphModeOverlay, 80, 24, true},
		{"3x_overlay_colorblind_80x24", 3, colorblind, topGraphModeOverlay, 80, 24, false},
		{"3x_overlay_colorblind_200x40", 3, colorblind, topGraphModeOverlay, 200, 40, false},
		{"3x_mirrored_default_80x24", 3, def, topGraphModeOverlayMirrored, 80, 24, false},
		{"3x_mirrored_default_200x40", 3, def, topGraphModeOverlayMirrored, 200, 40, false},
		{"30x_overlay_default_80x24", 30, def, topGraphModeOverlay, 80, 24, false},
		{"30x_overlay_default_200x40", 30, def, topGraphModeOverlay, 200, 40, false},
		{"30x_overlay_mono_200x40", 30, mono, topGraphModeOverlay, 200, 40, true},
		{"30x_mirrored_default_200x40", 30, def, topGraphModeOverlayMirrored, 200, 40, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := overlayModelWithRatio(t, tc.ratio, tc.theme, tc.mode)
			got, _ := showOnSim(t, m, tc.w, tc.h)
			assertGolden(t, "top_overlay_"+tc.name, got)
			for _, line := range strings.Split(strings.TrimRight(got, "\n"), "\n") {
				if tui.StringWidth(line) > tc.w {
					t.Fatalf("frame exceeds %d columns: %q", tc.w, line)
				}
			}
			if !strings.Contains(got, "Total / Billable") {
				t.Fatalf("expected overlay title in frame:\n%s", got)
			}
			if !strings.Contains(got, "T ") || !strings.Contains(got, "B ") {
				t.Fatalf("expected T and B trace labels in frame:\n%s", got)
			}
			if tc.mono {
				frame := tui.New(tc.w, tc.h)
				renderFresh(m, frame)
				for y := 0; y < frame.Height(); y++ {
					for x := 0; x < frame.Width(); x++ {
						if st := frame.Cell(x, y).Style; st != (tui.Style{}) {
							t.Fatalf("mono frame has styled cell at (%d,%d): %+v", x, y, st)
						}
					}
				}
			}
		})
	}
}

func TestTopOverlayDumpFixtures(t *testing.T) {
	dir := os.Getenv("URTOP_OVERLAY_DUMP_DIR")
	if dir == "" {
		t.Skip("set URTOP_OVERLAY_DUMP_DIR to write before/after text fixtures")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	def := tui.DefaultTheme()
	for _, ratio := range []struct {
		label string
		val   float64
	}{{"3x", 3}, {"30x", 30}} {
		for _, size := range []struct {
			label string
			w, h  int
		}{{"80x24", 80, 24}, {"200x40", 200, 40}} {
			for _, mode := range []struct {
				label string
				val   string
			}{
				{"before_split", topGraphModeSplit},
				{"after_overlay", topGraphModeOverlay},
				{"after_overlay_mirrored", topGraphModeOverlayMirrored},
			} {
				m := overlayModelWithRatio(t, ratio.val, def, mode.val)
				got, _ := showOnSim(t, m, size.w, size.h)
				name := ratio.label + "_" + size.label + "_" + mode.label + ".txt"
				if err := os.WriteFile(filepath.Join(dir, name), []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}
