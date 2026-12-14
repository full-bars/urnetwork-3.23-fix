package tui

import (
	"math"
	"testing"
)

func TestGraphTraceKeepsSmallRatesAndMissingColumnsDistinct(t *testing.T) {
	for _, tc := range []struct {
		name    string
		symbols GraphSymbols
		ascii   bool
	}{
		{"braille", GraphBraille, false},
		{"block", GraphBlock, false},
		{"tty", GraphTTY, false},
		{"ascii", GraphBraille, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := New(5, 9)
			g := Graph{MirroredTrace: true, Symbols: tc.symbols, Max: 100}
			n := g.TraceColumns(b.Width(), tc.ascii)
			for _, v := range []float64{0, 1, math.NaN(), 100, 0} {
				for range n / b.Width() {
					g.Samples = append(g.Samples, v)
				}
			}
			DrawGraph(b, g, tc.ascii)
			for y := 0; y < b.Height(); y++ {
				if b.Cell(2, y).Rune != ' ' {
					t.Fatalf("trace crosses the missing column at row %d:\n%s", y, b.String())
				}
			}
			if b.Cell(0, 4).Rune == ' ' || b.Cell(1, 5).Rune == ' ' {
				t.Fatalf("idle and a 1%% rate should both be visible and distinct:\n%s", b.String())
			}
			marker := b.Cell(3, 0).Rune
			if marker != '◆' && marker != '^' {
				t.Fatalf("peak marker = %q:\n%s", marker, b.String())
			}
		})
	}
}

func TestGraphTraceLiveTailDoesNotChangeHistory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		symbols GraphSymbols
		ascii   bool
	}{
		{"braille", GraphBraille, false},
		{"block", GraphBlock, false},
		{"tty", GraphTTY, false},
		{"ascii", GraphBraille, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			draw := func(tail float64) *Buffer {
				b := New(5, 9)
				g := Graph{MirroredTrace: true, Symbols: tc.symbols, Max: 100, HasTail: true, Tail: tail}
				n := g.TraceColumns(b.Width(), tc.ascii)
				for range 4 * (n / b.Width()) {
					g.Samples = append(g.Samples, 0)
				}
				DrawGraph(b, g, tc.ascii)
				return b
			}
			idle, busy := draw(0), draw(100)
			// The last cell column holds the tail. Every cell column before
			// it is history and must not depend on the tail value.
			for x := 0; x < idle.Width()-1; x++ {
				for y := 0; y < idle.Height(); y++ {
					if idle.Cell(x, y).Rune != busy.Cell(x, y).Rune {
						t.Fatalf("history cell (%d,%d) changed with the tail: %q to %q\nidle:\n%s\nbusy:\n%s",
							x, y, idle.Cell(x, y).Rune, busy.Cell(x, y).Rune, idle.String(), busy.String())
					}
				}
			}
		})
	}
}
