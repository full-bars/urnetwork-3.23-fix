package urnettools

import (
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

func TestTopBlendFooterHintsFit80Columns(t *testing.T) {
	m, _ := newBlendTestModel(t, true)
	b := tui.New(80, 24)
	m.render(b)
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	footer := lines[len(lines)-1]
	for _, want := range []string{"[/] page", "m menu", "q quit"} {
		if !strings.Contains(footer, want) {
			t.Fatalf("80-col blend footer missing %q: %q", want, footer)
		}
	}
	for _, name := range []string{"footer:pages", "footer:menu", "footer:quit"} {
		r := regionByName(m.regions, name)
		if r == nil {
			t.Fatalf("80-col blend footer recorded no %s hit region", name)
		}
		if got := hitRegion(m.regions, r.Rect.X, r.Rect.Y); got != name {
			t.Fatalf("hit region at %s = %q", name, got)
		}
	}
}

// On a page outside the blend scope the marker trim must leave the split-style
// footer placement unchanged.
func TestTopBlendFooterKeepsSplitHintsOnNonBlendPage(t *testing.T) {
	clock := &fakeClock{t: topBase}
	models := func(style topStyleID) *topModel {
		m := newTestModel(tui.DefaultTheme(), topProviders(2), clock)
		m.mouse = true
		m.viewStyle = style
		m.apply(0, blendTestSnapshot(true), nil)
		m.page = pageByID("flow")
		return m
	}
	split := models(topStyleSplit)
	blend := models(topStyleBlend)
	bSplit := tui.New(80, 24)
	split.render(bSplit)
	bBlend := tui.New(80, 24)
	blend.render(bBlend)
	splitLines := strings.Split(strings.TrimRight(bSplit.String(), "\n"), "\n")
	blendLines := strings.Split(strings.TrimRight(bBlend.String(), "\n"), "\n")
	splitFooter := splitLines[len(splitLines)-1]
	blendFooter := blendLines[len(blendLines)-1]
	if splitFooter != blendFooter {
		t.Fatalf("blend changed the flow footer:\nsplit: %q\nblend: %q", splitFooter, blendFooter)
	}
	if !strings.Contains(blendFooter, topModeHintMouse) {
		t.Fatalf("flow footer lost the clickable mode hint: %q", blendFooter)
	}
}

// Across the tier boundary, a selected blend footer always keeps q quit drawn
// and clickable; the marker must never force a selected hint off the row.
func TestTopBlendFooterWidthsKeepQuitDrawnAndClickable(t *testing.T) {
	clock := &fakeClock{t: topBase}
	for _, w := range []int{80, 100, 108, 109, 110, 111, 112, 120} {
		m := newTestModel(tui.DefaultTheme(), topProviders(2), clock)
		m.mouse = true
		m.viewStyle = topStyleBlend
		m.apply(0, blendTestSnapshot(true), nil)
		b := tui.New(w, 24)
		m.render(b)
		lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
		footer := lines[len(lines)-1]
		if !strings.Contains(footer, "q quit") {
			t.Errorf("%d cols: blend footer lost q quit: %q", w, footer)
		}
		r := regionByName(m.regions, "footer:quit")
		if r == nil {
			t.Errorf("%d cols: blend footer recorded no quit region: %q", w, footer)
			continue
		}
		if got := hitRegion(m.regions, r.Rect.X, r.Rect.Y); got != "footer:quit" {
			t.Errorf("%d cols: quit region hit = %q", w, got)
		}
	}
}
