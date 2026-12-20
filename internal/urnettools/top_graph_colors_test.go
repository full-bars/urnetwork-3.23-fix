package urnettools

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// formatColorCode renders a tui.Color in a compact, deterministic form for
// color matrix reports and assertions.
func formatColorCode(c tui.Color) string {
	switch c.Kind {
	case tui.ColorDefault:
		return "default"
	case tui.Color16:
		return fmt.Sprintf("ansi(%d)", c.Value)
	case tui.Color256:
		return fmt.Sprintf("xterm(%d)", c.Value)
	case tui.ColorRGB:
		r, g, b := c.Components()
		return fmt.Sprintf("rgb(#%02x%02x%02x)", r, g, b)
	default:
		return fmt.Sprintf("unknown(%d,%d)", c.Kind, c.Value)
	}
}

// styleSGR returns the ANSI SGR escape sequence for st, or "" for default.
func styleSGR(st tui.Style) string {
	if st == (tui.Style{}) {
		return ""
	}
	var parts []string
	if st.Attrs&tui.AttrBold != 0 {
		parts = append(parts, "1")
	}
	if st.Attrs&tui.AttrDim != 0 {
		parts = append(parts, "2")
	}
	if st.Attrs&tui.AttrItalic != 0 {
		parts = append(parts, "3")
	}
	if st.Attrs&tui.AttrUnderline != 0 {
		parts = append(parts, "4")
	}
	if st.Attrs&tui.AttrReverse != 0 {
		parts = append(parts, "7")
	}
	switch st.FG.Kind {
	case tui.Color16:
		v := st.FG.Value
		if v < 8 {
			parts = append(parts, fmt.Sprintf("%d", 30+v))
		} else {
			parts = append(parts, fmt.Sprintf("%d", 90+(v-8)))
		}
	case tui.Color256:
		parts = append(parts, fmt.Sprintf("38;5;%d", st.FG.Value))
	case tui.ColorRGB:
		r, g, b := st.FG.Components()
		parts = append(parts, fmt.Sprintf("38;2;%d;%d;%d", r, g, b))
	}
	switch st.BG.Kind {
	case tui.Color16:
		v := st.BG.Value
		if v < 8 {
			parts = append(parts, fmt.Sprintf("%d", 40+v))
		} else {
			parts = append(parts, fmt.Sprintf("%d", 100+(v-8)))
		}
	case tui.Color256:
		parts = append(parts, fmt.Sprintf("48;5;%d", st.BG.Value))
	case tui.ColorRGB:
		r, g, b := st.BG.Components()
		parts = append(parts, fmt.Sprintf("48;2;%d;%d;%d", r, g, b))
	}
	if len(parts) == 0 {
		return ""
	}
	return "\x1b[" + strings.Join(parts, ";") + "m"
}

// renderBufferANSI renders a tui.Buffer with ANSI SGR color sequences.
func renderBufferANSI(b *tui.Buffer) string {
	var sb strings.Builder
	for y := 0; y < b.Height(); y++ {
		var cur tui.Style
		styled := false
		for x := 0; x < b.Width(); x++ {
			cell := b.Cell(x, y)
			r := cell.Rune
			if r == 0 {
				r = ' '
			}
			if cell.Style != cur {
				if styled {
					sb.WriteString("\x1b[0m")
					styled = false
				}
				if seq := styleSGR(cell.Style); seq != "" {
					sb.WriteString(seq)
					styled = true
				}
				cur = cell.Style
			}
			sb.WriteRune(r)
		}
		if styled {
			sb.WriteString("\x1b[0m")
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

// newDemoColorModel creates a deterministic Overview demo model at a non-idle
// timestamp for the given theme and graph symbol style.
func newDemoColorModel(t *testing.T, th tui.Theme, sym tui.GraphSymbols, windowHours int) *topModel {
	t.Helper()
	clock := &fakeClock{t: topBase.Add(5 * time.Minute)}
	p := demoProvider()
	m := newTestModel(th, []Provider{p}, clock)
	disableTestMotion(m)
	m.graph = sym
	m.windowHours = windowHours
	src := newDemoTopSource(clock.Now)
	snap, err := src.Fetch(p)
	if err != nil {
		t.Fatalf("demo Fetch failed: %v", err)
	}
	m.apply(m.gen, snap, nil)
	if windowHours > 0 {
		// Seed the window ring with history samples so the zoomed trace path
		// renders history gradient columns as well as the live edge.
		const mib = 1 << 20
		for i := 0; i < 60; i++ {
			at := clock.Now().Add(-time.Duration(60-i) * time.Minute)
			bRate := float64(10+i%25) * mib
			m.winRing.push(at.UnixNano(), time.Minute, bRate, bRate*1.6)
		}
	}
	return m
}

// overviewGraphRects finds the two graph box rectangles (Billable and Total
// traffic) recorded during m.render on the Overview page.
func overviewGraphRects(t *testing.T, m *topModel) (billRect, totalRect tui.Rect) {
	t.Helper()
	for _, r := range m.regions {
		if r.Name == "box:graph" {
			rows := tui.SplitRows(r.Rect, tui.Flex(1), tui.Flex(1))
			return rows[0], rows[1]
		}
	}
	t.Fatal("box:graph hit region not found on Overview")
	return tui.Rect{}, tui.Rect{}
}

// distinctPlotColors returns the sorted distinct foreground colors used by
// non-space runes inside the inner plot area (excluding the 1-cell border).
func distinctPlotColors(b *tui.Buffer, box tui.Rect) []string {
	seen := map[string]bool{}
	x0, y0 := box.X+1, box.Y+1
	x1, y1 := box.X+box.W-1, box.Y+box.H-1
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			cell := b.Cell(x, y)
			if cell.Rune == 0 || cell.Rune == ' ' {
				continue
			}
			seen[formatColorCode(cell.Style.FG)] = true
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestDumpOverviewGraphColorMatrix(t *testing.T) {
	outPath := os.Getenv("URTOP_COLOR_MATRIX_OUT")
	if outPath == "" {
		t.Skip("set URTOP_COLOR_MATRIX_OUT to dump the color matrix")
	}
	t.Setenv("COLORTERM", "truecolor")

	var sb strings.Builder
	sb.WriteString("# Overview demo graph foreground colors (120x36, COLORTERM=truecolor)\n\n")

	for _, mode := range []struct {
		label       string
		windowHours int
	}{
		{"Overview live (demo direction path, windowHours=0)", 0},
		{"Overview 1h zoom (throughput trace path, windowHours=1)", 1},
	} {
		fmt.Fprintf(&sb, "## %s\n\n", mode.label)
		fmt.Fprintf(&sb, "%-16s %-8s | %-44s | %s\n", "theme", "style", "billable_fg", "total_fg")
		sb.WriteString(strings.Repeat("-", 120) + "\n")
		for _, name := range tui.ThemeNames() {
			th, ok := tui.ThemeByName(name)
			if !ok {
				t.Fatalf("missing theme %q", name)
			}
			for _, symName := range tui.GraphSymbolNames {
				sym, _ := tui.GraphSymbolsByName(symName)
				m := newDemoColorModel(t, th, sym, mode.windowHours)
				b := tui.New(120, 36)
				renderFresh(m, b)
				billRect, totalRect := overviewGraphRects(t, m)
				billColors := strings.Join(distinctPlotColors(b, billRect), ", ")
				totalColors := strings.Join(distinctPlotColors(b, totalRect), ", ")
				fmt.Fprintf(&sb, "%-16s %-8s | %-44s | %s\n", name, symName, billColors, totalColors)
			}
		}
		sb.WriteByte('\n')
	}

	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(outPath, []byte(sb.String()), 0o644); err != nil {
		t.Fatalf("write matrix: %v", err)
	}
}

func TestDumpOverviewGraphANSIFrames(t *testing.T) {
	outDir := os.Getenv("URTOP_ANSI_DIR")
	if outDir == "" {
		t.Skip("set URTOP_ANSI_DIR to dump ANSI Overview graph frames")
	}
	t.Setenv("COLORTERM", "truecolor")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for _, name := range tui.ThemeNames() {
		th, ok := tui.ThemeByNameDepth(name, tui.DepthTrue)
		if !ok {
			t.Fatalf("missing theme %q", name)
		}
		m := newDemoColorModel(t, th, tui.GraphBraille, 0)
		b := tui.New(120, 36)
		renderFresh(m, b)
		billRect, totalRect := overviewGraphRects(t, m)
		graphRect := tui.Rect{
			X: billRect.X,
			Y: billRect.Y,
			W: billRect.W,
			H: (totalRect.Y + totalRect.H) - billRect.Y,
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "=== theme: %s (Overview live demo, braille, truecolor) ===\n", name)
		sb.WriteString(renderBufferANSI(b.Sub(graphRect)))
		path := filepath.Join(outDir, "after-"+name+".ansi")
		if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
}

// extractANSISequences returns the ordered list of ANSI SGR escape sequences
// present in s.
func extractANSISequences(s string) string {
	var out []string
	for i := 0; i < len(s); {
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			end := strings.IndexByte(s[i:], 'm')
			if end > 0 {
				out = append(out, s[i:i+end+1])
				i += end + 1
				continue
			}
		}
		i++
	}
	return strings.Join(out, ",")
}

func TestOverviewGraphFollowsThemeInEveryStyle(t *testing.T) {
	t.Setenv("COLORTERM", "truecolor")
	names := tui.ThemeNames()
	themes := make([]tui.Theme, len(names))
	for i, n := range names {
		th, ok := tui.ThemeByName(n)
		if !ok {
			t.Fatalf("missing theme %q", n)
		}
		themes[i] = th
	}

	for _, symName := range tui.GraphSymbolNames {
		sym, _ := tui.GraphSymbolsByName(symName)
		for _, windowHours := range []int{0, 1} {
			billSeqs := make([]string, len(themes))
			totalSeqs := make([]string, len(themes))
			for i, th := range themes {
				m := newDemoColorModel(t, th, sym, windowHours)
				b := tui.New(120, 36)
				renderFresh(m, b)
				billRect, totalRect := overviewGraphRects(t, m)
				billInner := tui.Rect{X: billRect.X + 1, Y: billRect.Y + 1, W: billRect.W - 2, H: billRect.H - 2}
				totalInner := tui.Rect{X: totalRect.X + 1, Y: totalRect.Y + 1, W: totalRect.W - 2, H: totalRect.H - 2}
				billSeqs[i] = extractANSISequences(renderBufferANSI(b.Sub(billInner)))
				totalSeqs[i] = extractANSISequences(renderBufferANSI(b.Sub(totalInner)))

				if th.Name == "mono" {
					if billSeqs[i] != "" || totalSeqs[i] != "" {
						t.Errorf("style=%s window=%dh mono emitted ANSI codes: bill=%q total=%q", symName, windowHours, billSeqs[i], totalSeqs[i])
					}
					continue
				}
				if billSeqs[i] == "" || totalSeqs[i] == "" {
					t.Errorf("style=%s window=%dh theme=%s emitted no ANSI codes in graph", symName, windowHours, th.Name)
				}
				if th.BillableGraph != th.TotalGraph && billSeqs[i] == totalSeqs[i] {
					t.Errorf("style=%s window=%dh theme=%s: billable and total rendered identical ANSI sequences", symName, windowHours, th.Name)
				}
			}

			for i := 0; i < len(themes); i++ {
				for j := i + 1; j < len(themes); j++ {
					a, b := themes[i], themes[j]
					if a.BillableGraph != b.BillableGraph && billSeqs[i] == billSeqs[j] {
						t.Errorf("style=%s window=%dh: themes %q and %q have different BillableGraph but rendered identical ANSI codes", symName, windowHours, a.Name, b.Name)
					}
					if a.TotalGraph != b.TotalGraph && totalSeqs[i] == totalSeqs[j] {
						t.Errorf("style=%s window=%dh: themes %q and %q have different TotalGraph but rendered identical ANSI codes", symName, windowHours, a.Name, b.Name)
					}
				}
			}
		}
	}
}
