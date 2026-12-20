package tui

import (
	"strings"
	"testing"
)

func TestDrawOverlayGraphSharedLabelsAndStyles(t *testing.T) {
	th := DefaultTheme()
	total := make([]float64, 60)
	billable := make([]float64, 60)
	for i := range total {
		b := 2000.0 + float64((i%10)*500)
		if i == 20 {
			b = 20000
		}
		billable[i] = b
		total[i] = b * 3
	}
	total[20] = 26000
	billable[20] = 20000

	buf := New(70, 10)
	top := DrawOverlayGraph(buf, OverlayGraph{
		Total:          total,
		Billable:       billable,
		Binary:         false,
		Format:         func(v float64) string { return CompactRate(v, false) },
		AxisStyle:      th.Dim,
		TotalStyle:     th.Accent,
		BillableStyle:  th.Graph,
		TotalColors:    th.TotalGraph,
		BillableColors: th.BillableGraph,
		Symbols:        GraphBraille,
	}, false)
	if top <= 0 {
		t.Fatalf("expected positive axis top, got %v", top)
	}
	txt := buf.String()
	if !strings.Contains(txt, "T 26K") {
		t.Fatalf("expected Total peak label 'T 26K' in:\n%s", txt)
	}
	if !strings.Contains(txt, "B 20K") {
		t.Fatalf("expected Billable peak label 'B 20K' in:\n%s", txt)
	}
	if !strings.Contains(txt, "◇") || !strings.Contains(txt, "◆") {
		t.Fatalf("expected Total (◇) and Billable (◆) peak markers in:\n%s", txt)
	}

	// Verify Total uses AttrDim and Billable uses AttrBold / bright style on color themes.
	sawDimTotal := false
	sawBrightBill := false
	for y := 0; y < buf.Height(); y++ {
		for x := 13; x < buf.Width(); x++ {
			c := buf.Cell(x, y)
			if c.Rune < 0x2800 || c.Rune > 0x28ff {
				continue
			}
			if c.Style.Attrs&AttrDim != 0 {
				sawDimTotal = true
			}
			if c.Style.FG == th.BillableGraph.History.FG || c.Style.FG == th.BillableGraph.Live.FG {
				sawBrightBill = true
			}
		}
	}
	if !sawDimTotal {
		t.Fatalf("expected dim Total braille cells in:\n%s", txt)
	}
	if !sawBrightBill {
		t.Fatalf("expected bright Billable braille cells in:\n%s", txt)
	}
}

func TestDrawOverlayGraphMirroredSeparatesHalves(t *testing.T) {
	th := DefaultTheme()
	total := make([]float64, 40)
	billable := make([]float64, 40)
	for i := range total {
		billable[i] = 10000
		total[i] = 30000
	}
	total[15] = 60000
	billable[25] = 20000

	buf := New(64, 11)
	DrawOverlayGraph(buf, OverlayGraph{
		Total:          total,
		Billable:       billable,
		Binary:         false,
		Format:         func(v float64) string { return CompactRate(v, false) },
		AxisStyle:      th.Dim,
		TotalStyle:     th.Accent,
		BillableStyle:  th.Graph,
		TotalColors:    th.TotalGraph,
		BillableColors: th.BillableGraph,
		Symbols:        GraphBraille,
		Mirrored:       true,
	}, false)

	txt := buf.String()
	if !strings.Contains(txt, "T 60K") || !strings.Contains(txt, "B 20K") {
		t.Fatalf("expected T 60K and B 20K in mirrored overlay:\n%s", txt)
	}
	// Upper half (rows 0..4) should carry Total cells, lower half (rows 6..10) Billable cells.
	upperDots, lowerDots := 0, 0
	for x := 13; x < buf.Width(); x++ {
		for y := 0; y < 5; y++ {
			if r := buf.Cell(x, y).Rune; r >= 0x2800 && r <= 0x28ff {
				upperDots++
			}
		}
		for y := 6; y < 11; y++ {
			if r := buf.Cell(x, y).Rune; r >= 0x2800 && r <= 0x28ff {
				lowerDots++
			}
		}
	}
	if upperDots == 0 || lowerDots == 0 {
		t.Fatalf("expected dots in both halves (upper=%d lower=%d):\n%s", upperDots, lowerDots, txt)
	}
}

func TestDrawOverlayGraphMonoZeroStylesAndDistinctGlyphs(t *testing.T) {
	total := make([]float64, 30)
	billable := make([]float64, 30)
	for i := range total {
		billable[i] = 1000
		total[i] = 30000
	}
	total[10] = 60000
	billable[20] = 2000

	for _, mirrored := range []bool{false, true} {
		buf := New(60, 10)
		DrawOverlayGraph(buf, OverlayGraph{
			Total:    total,
			Billable: billable,
			Symbols:  GraphBraille,
			Mirrored: mirrored,
		}, true)
		txt := buf.String()
		if !strings.Contains(txt, "~") || !strings.Contains(txt, "*") {
			t.Fatalf("mirrored=%v: expected distinct ASCII glyphs (~ and *) in mono:\n%s", mirrored, txt)
		}
		for y := 0; y < buf.Height(); y++ {
			for x := 0; x < buf.Width(); x++ {
				if st := buf.Cell(x, y).Style; st != (Style{}) {
					t.Fatalf("mirrored=%v: mono cell (%d,%d) has non-zero style %+v", mirrored, x, y, st)
				}
			}
		}
	}
}

func TestDrawOverlayGraph30xRatioStaysVisible(t *testing.T) {
	th := DefaultTheme()
	total := make([]float64, 40)
	billable := make([]float64, 40)
	for i := range total {
		total[i] = 30000000   // 30M
		billable[i] = 1000000 // 1M (30x smaller)
	}
	buf := New(64, 10)
	DrawOverlayGraph(buf, OverlayGraph{
		Total:          total,
		Billable:       billable,
		AxisStyle:      th.Dim,
		TotalStyle:     th.Accent,
		BillableStyle:  th.Graph,
		TotalColors:    th.TotalGraph,
		BillableColors: th.BillableGraph,
		Symbols:        GraphBraille,
	}, false)

	// On a 10-row cube-root plot, 1/30 -> cbrt(1/30) ~ 0.322, so Billable should
	// sit well above the bottom row (row 9), around rows 6-7.
	billRow := -1
	for y := 0; y < buf.Height(); y++ {
		for x := 13; x < buf.Width()-8; x++ {
			c := buf.Cell(x, y)
			if c.Rune >= 0x2800 && c.Rune <= 0x28ff &&
				(c.Style.FG == th.BillableGraph.History.FG || c.Style.FG == th.BillableGraph.Live.FG) {
				billRow = y
				break
			}
		}
		if billRow >= 0 {
			break
		}
	}
	if billRow < 0 || billRow >= buf.Height()-1 {
		t.Fatalf("expected 30x-smaller Billable trace above bottom row, got row %d:\n%s", billRow, buf.String())
	}
}

func TestDrawOverlayGraphEmptyAndFlat(t *testing.T) {
	buf := New(50, 6)
	if top := DrawOverlayGraph(buf, OverlayGraph{}, false); top != 0 {
		t.Fatalf("empty overlay top = %v, want 0", top)
	}
	buf2 := New(50, 6)
	if top := DrawOverlayGraph(buf2, OverlayGraph{Total: []float64{0, 0, 0}, Billable: []float64{0, 0, 0}}, false); top != 0 {
		t.Fatalf("flat overlay top = %v, want 0", top)
	}
}
