package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func colorHex(c Color) string {
	r, g, b := c.Components()
	return fmt.Sprintf("#%02x%02x%02x", r, g, b)
}

func TestThemeMenuOrderIncludesCoreThemes(t *testing.T) {
	names := ThemeNames()
	wantPrefix := []string{"default", "neon", "amber", "ice", "high-contrast", "colorblind"}
	if len(names) < len(wantPrefix)+1 {
		t.Fatalf("ThemeNames() too short: %v", names)
	}
	for i, want := range wantPrefix {
		if names[i] != want {
			t.Errorf("ThemeNames()[%d] = %q, want %q (full list: %v)", i, names[i], want, names)
		}
	}
	if names[len(names)-1] != "mono" {
		t.Errorf("ThemeNames()[last] = %q, want mono", names[len(names)-1])
	}
}

func TestGraphSeriesContrastAndMonotonicity(t *testing.T) {
	const black = "#000000"
	for _, name := range ThemeNames() {
		if name == "mono" {
			continue
		}
		th, ok := ThemeByNameDepth(name, DepthTrue)
		if !ok {
			t.Fatalf("ThemeByNameDepth(%q, DepthTrue) failed", name)
		}
		for _, s := range []struct {
			label string
			pal   GraphSeriesColors
		}{
			{"billable", th.BillableGraph},
			{"total", th.TotalGraph},
		} {
			roles := []struct {
				role string
				st   Style
				min  float64
			}{
				{"HistoryDim", s.pal.HistoryDim, 2.0},
				{"HistoryMid", s.pal.HistoryMid, 3.0},
				{"History", s.pal.History, 4.5},
				{"Live", s.pal.Live, 4.5},
				{"Peak", s.pal.Peak, 4.5},
			}
			for _, r := range roles {
				if r.st.FG.Kind != ColorRGB {
					t.Errorf("%s %s %s is not truecolor RGB: %+v", name, s.label, r.role, r.st.FG)
					continue
				}
				h := colorHex(r.st.FG)
				cr := contrastRatio(h, black)
				if cr < r.min {
					t.Errorf("%s %s %s (%s): WCAG contrast on black = %.2f, want >= %.1f", name, s.label, r.role, h, cr, r.min)
				}
			}
			if s.pal.Zero.FG.Kind != ColorRGB {
				t.Errorf("%s %s Zero is not truecolor RGB: %+v", name, s.label, s.pal.Zero.FG)
			}
			lDim := relativeLuminance(colorHex(s.pal.HistoryDim.FG))
			lMid := relativeLuminance(colorHex(s.pal.HistoryMid.FG))
			lHist := relativeLuminance(colorHex(s.pal.History.FG))
			lLive := relativeLuminance(colorHex(s.pal.Live.FG))
			if !(lDim < lMid && lMid < lHist && lHist < lLive) {
				t.Errorf("%s %s luminance not strictly increasing: dim=%.4f mid=%.4f hist=%.4f live=%.4f",
					name, s.label, lDim, lMid, lHist, lLive)
			}
		}
		if th.BillableGraph.History.FG == th.TotalGraph.History.FG {
			t.Errorf("%s: BillableGraph.History and TotalGraph.History share %s", name, colorHex(th.BillableGraph.History.FG))
		}
		if th.BillableGraph.Live.FG == th.TotalGraph.Live.FG {
			t.Errorf("%s: BillableGraph.Live and TotalGraph.Live share %s", name, colorHex(th.BillableGraph.Live.FG))
		}
	}
}

func TestGraphSeriesDepthDegradation(t *testing.T) {
	for _, name := range ThemeNames() {
		if name == "mono" {
			continue
		}
		for _, tc := range []struct {
			depth Depth
			kind  ColorKind
		}{
			{DepthTrue, ColorRGB},
			{Depth256, Color256},
			{Depth16, Color16},
		} {
			th, ok := ThemeByNameDepth(name, tc.depth)
			if !ok {
				t.Fatalf("ThemeByNameDepth(%q, %v) failed", name, tc.depth)
			}
			for _, st := range []Style{
				th.BillableGraph.HistoryDim, th.BillableGraph.HistoryMid, th.BillableGraph.History,
				th.BillableGraph.Live, th.BillableGraph.Peak, th.BillableGraph.Zero,
				th.TotalGraph.HistoryDim, th.TotalGraph.HistoryMid, th.TotalGraph.History,
				th.TotalGraph.Live, th.TotalGraph.Peak, th.TotalGraph.Zero,
			} {
				if st.FG.Kind != tc.kind {
					t.Errorf("%s depth=%v: got kind %v, want %v (%+v)", name, tc.depth, st.FG.Kind, tc.kind, st.FG)
				}
			}
		}
	}
	// Verify ThemeFromEnv respects COLORTERM vs 256-color TERM.
	thTrue := ThemeFromEnv(func(k string) string {
		if k == "TERM" {
			return "xterm-256color"
		}
		if k == "COLORTERM" {
			return "truecolor"
		}
		return ""
	})
	if thTrue.BillableGraph.History.FG.Kind != ColorRGB {
		t.Fatalf("COLORTERM=truecolor should yield RGB graph colors, got %+v", thTrue.BillableGraph.History.FG)
	}
	th256 := ThemeFromEnv(func(k string) string {
		if k == "TERM" {
			return "xterm-256color"
		}
		return ""
	})
	if th256.BillableGraph.History.FG.Kind != Color256 {
		t.Fatalf("TERM=xterm-256color without COLORTERM should degrade graph colors to 256, got %+v", th256.BillableGraph.History.FG)
	}
}

func TestDumpGraphPalettesTable(t *testing.T) {
	outPath := os.Getenv("URTOP_PALETTES_OUT")
	if outPath == "" {
		t.Skip("set URTOP_PALETTES_OUT to dump palette contrast table")
	}
	const black = "#000000"
	var sb strings.Builder
	sb.WriteString("# urtop graph series palettes and WCAG 2.1 contrast ratios on black (#000000)\n\n")
	fmt.Fprintf(&sb, "%-15s %-8s | %-15s %-15s %-15s %-15s %-15s %-15s\n",
		"theme", "series", "HistoryDim(>=2)", "HistoryMid(>=3)", "History(>=4.5)", "Live(>=4.5)", "Peak(>=4.5)", "Zero")
	sb.WriteString(strings.Repeat("-", 128) + "\n")
	cell := func(st Style) string {
		h := colorHex(st.FG)
		return fmt.Sprintf("%s %.2f", h, contrastRatio(h, black))
	}
	for _, name := range ThemeNames() {
		if name == "mono" {
			fmt.Fprintf(&sb, "%-15s %-8s | %s\n", "mono", "all", "(uncolored ASCII)")
			continue
		}
		th, _ := ThemeByNameDepth(name, DepthTrue)
		for _, s := range []struct {
			label string
			pal   GraphSeriesColors
		}{
			{"billable", th.BillableGraph},
			{"total", th.TotalGraph},
		} {
			fmt.Fprintf(&sb, "%-15s %-8s | %-15s %-15s %-15s %-15s %-15s %-15s\n",
				name, s.label,
				cell(s.pal.HistoryDim), cell(s.pal.HistoryMid), cell(s.pal.History),
				cell(s.pal.Live), cell(s.pal.Peak), cell(s.pal.Zero))
		}
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(outPath, []byte(sb.String()), 0o644); err != nil {
		t.Fatalf("write palettes: %v", err)
	}
}
