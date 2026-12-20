package tui

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestGraphAxisEaseBoundedStepsAndConvergence(t *testing.T) {
	var e GraphAxisEase
	t0 := time.Unix(1_700_000_000, 0)
	hold := 10 * time.Second

	// First non-zero peak initializes directly without ramping from zero.
	got := e.Step(100, t0, false, hold)
	wantInit := NiceCeil(100*graphAxisHeadroom, false)
	if got != wantInit {
		t.Fatalf("initial step = %v, want %v", got, wantInit)
	}

	// Upward jump: each frame must move at most riseAlpha of the remaining gap
	// and converge within a bounded number of frames.
	wantHigh := NiceCeil(1000*graphAxisHeadroom, false)
	prev := got
	converged := false
	for i := 1; i <= 40; i++ {
		now := t0.Add(time.Duration(i) * 100 * time.Millisecond)
		next := e.Step(1000, now, false, hold)
		gap := wantHigh - prev
		delta := next - prev
		if delta < 0 {
			t.Fatalf("frame %d moved backwards while rising: %v -> %v", i, prev, next)
		}
		if gap > wantHigh*graphAxisSnapEps && delta > gap*graphAxisRiseAlpha*(1+1e-9) {
			t.Fatalf("frame %d jumped %v, exceeds max rise step %v", i, delta, gap*graphAxisRiseAlpha)
		}
		prev = next
		if next == wantHigh {
			converged = true
			break
		}
	}
	if !converged {
		t.Fatalf("axis did not converge upward to %v, stuck at %v", wantHigh, prev)
	}

	// Downward drop: stays held during hold duration, then eases slowly with
	// bounded per-frame steps and converges to the lower target.
	tLowStart := t0.Add(5 * time.Second)
	if v := e.Step(50, tLowStart, false, hold); v != wantHigh {
		t.Fatalf("axis dropped immediately at start of hold: %v, want %v", v, wantHigh)
	}
	if v := e.Step(50, tLowStart.Add(hold-time.Second), false, hold); v != wantHigh {
		t.Fatalf("axis dropped before hold elapsed: %v, want %v", v, wantHigh)
	}

	wantLow := NiceCeil(50*graphAxisHeadroom, false)
	prev = wantHigh
	converged = false
	for i := 0; i < 120; i++ {
		now := tLowStart.Add(hold + time.Duration(i)*100*time.Millisecond)
		next := e.Step(50, now, false, hold)
		gap := prev - wantLow
		delta := prev - next
		if delta < 0 {
			t.Fatalf("frame %d rose while falling: %v -> %v", i, prev, next)
		}
		if gap > wantLow*graphAxisSnapEps && delta > gap*graphAxisFallAlpha*(1+1e-9) {
			t.Fatalf("frame %d dropped %v, exceeds max fall step %v", i, delta, gap*graphAxisFallAlpha)
		}
		prev = next
		if next == wantLow {
			converged = true
			break
		}
	}
	if !converged {
		t.Fatalf("axis did not converge downward to %v, stuck at %v", wantLow, prev)
	}

	// Reset clears state.
	e.Reset()
	if e.Current != 0 || e.Target != 0 || !e.LowSince.IsZero() {
		t.Fatalf("Reset left state: %+v", e)
	}
}

func TestSmoothTraceValuesPreservesPeaksAndGaps(t *testing.T) {
	in := []float64{10, 10, 100, 10, math.NaN(), 10, 0, 10}
	got := SmoothTraceValues(in)
	if got[2] != 100 {
		t.Fatalf("spike at index 2 shrank to %v, want 100", got[2])
	}
	if !math.IsNaN(got[4]) {
		t.Fatalf("NaN gap at index 4 was bridged: %v", got[4])
	}
	if got[3] != 10 || got[5] != 10 {
		t.Fatalf("columns adjacent to NaN changed: %v, %v", got[3], got[5])
	}
	if got[6] != 0 {
		t.Fatalf("exact zero at index 6 changed to %v", got[6])
	}
	// Interior non-peak step (index 1 between 10 and 100) is smoothed upward.
	if got[1] <= 10 || got[1] >= 100 {
		t.Fatalf("interior step at index 1 = %v, want smoothly between 10 and 100", got[1])
	}
}

func TestGraphPeakLabelsPlacementAndEdgeFlipping(t *testing.T) {
	const mib = 1 << 20

	t.Run("multiple peaks spaced and labeled", func(t *testing.T) {
		b := New(70, 10)
		g := Graph{
			MirroredTrace: true,
			Binary:        true,
			Format:        RateShort,
			Symbols:       GraphBraille,
			Max:           100 * mib,
			TraceColors:   DefaultTheme().BillableGraph,
		}
		n := g.TraceColumns(b.Width(), false)
		samples := make([]float64, n)
		for i := range samples {
			samples[i] = 5 * mib
		}
		// Three well-spaced distinct peaks plus a distinct live-edge value.
		samples[15] = 80 * mib
		samples[n/2] = 50 * mib
		samples[n-20] = 35 * mib
		samples[n-1] = 12 * mib
		g.Samples = samples
		DrawGraph(b, g, false)

		rendered := b.String()
		for _, want := range []string{"80M", "50M", "35M", "12M"} {
			if !strings.Contains(rendered, want) {
				t.Fatalf("missing label %q in rendered trace:\n%s", want, rendered)
			}
		}
		// Axis gutter (columns 0..12) must not contain peak markers or labels.
		for y := 0; y < b.Height(); y++ {
			if b.Cell(12, y).Rune != '│' && b.Cell(12, y).Rune != '┤' {
				t.Fatalf("axis tick overwritten at row %d: %q\n%s", y, b.Cell(12, y).Rune, rendered)
			}
		}
	})

	t.Run("right-edge peak flips label left without overflowing", func(t *testing.T) {
		b := New(50, 8)
		g := Graph{
			MirroredTrace: true,
			Binary:        true,
			Format:        RateShort,
			Symbols:       GraphBraille,
			Max:           100 * mib,
		}
		n := g.TraceColumns(b.Width(), false)
		samples := make([]float64, n)
		for i := range samples {
			samples[i] = 2 * mib
		}
		// Peak right at the rightmost column forces label placement to flip left.
		samples[n-1] = 95 * mib
		g.Samples = samples
		DrawGraph(b, g, false)

		rendered := b.String()
		if !strings.Contains(rendered, "95M") {
			t.Fatalf("right-edge peak label 95M missing:\n%s", rendered)
		}
		for _, line := range strings.Split(rendered, "\n") {
			if StringWidth(line) > b.Width() {
				t.Fatalf("line exceeds buffer width %d: %q", b.Width(), line)
			}
		}
	})

	t.Run("left-edge peak never overwrites axis", func(t *testing.T) {
		b := New(50, 8)
		g := Graph{
			MirroredTrace: true,
			Binary:        true,
			Format:        RateShort,
			Symbols:       GraphBraille,
			Max:           100 * mib,
		}
		n := g.TraceColumns(b.Width(), false)
		samples := make([]float64, n)
		for i := range samples {
			samples[i] = 2 * mib
		}
		samples[0] = 75 * mib
		g.Samples = samples
		DrawGraph(b, g, false)

		rendered := b.String()
		if !strings.Contains(rendered, "75M") {
			t.Fatalf("left-edge peak label 75M missing:\n%s", rendered)
		}
		for y := 0; y < b.Height(); y++ {
			if b.Cell(12, y).Rune != '│' && b.Cell(12, y).Rune != '┤' {
				t.Fatalf("axis tick overwritten at row %d: %q\n%s", y, b.Cell(12, y).Rune, rendered)
			}
		}
	})
}

func TestThemeGraphSeriesColorsAllThemes(t *testing.T) {
	for _, name := range ThemeNames() {
		th, ok := ThemeByName(name)
		if !ok {
			t.Fatalf("ThemeByName(%q) failed", name)
		}
		if name == "mono" {
			if th.BillableGraph != (GraphSeriesColors{}) || th.TotalGraph != (GraphSeriesColors{}) {
				t.Fatalf("mono theme must keep zero graph styles: bill=%+v total=%+v", th.BillableGraph, th.TotalGraph)
			}
			continue
		}
		for label, pal := range map[string]GraphSeriesColors{
			"billable": th.BillableGraph,
			"total":    th.TotalGraph,
		} {
			if pal.HistoryDim == (Style{}) || pal.HistoryMid == (Style{}) || pal.History == (Style{}) ||
				pal.Live == (Style{}) || pal.Peak == (Style{}) || pal.Zero == (Style{}) {
				t.Errorf("%s %s graph palette has unset role: %+v", name, label, pal)
			}
			if pal.HistoryDim == pal.Live {
				t.Errorf("%s %s history dim and live tail must differ", name, label)
			}
			if pal.Peak == pal.History {
				t.Errorf("%s %s peak accent and history must differ", name, label)
			}
		}
		if th.BillableGraph.History == th.TotalGraph.History {
			t.Errorf("%s billable and total graph hues must differ", name)
		}
	}
}
