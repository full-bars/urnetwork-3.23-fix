package urnettools

import (
	"math"
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

func TestPanelMathAndDots(t *testing.T) {
	for _, tc := range []struct{ input, want float64 }{{0, 0}, {40, 1}, {80, 1}, {2.5, math.Pow(2.5/40, .4)}} {
		if got := panelLevel(tc.input); math.Abs(got-tc.want) > 1e-9 {
			t.Fatalf("level(%v) = %v", tc.input, got)
		}
	}
	if math.Abs(panelAngle(0)-3*math.Pi/4) > 1e-9 || math.Abs(panelAngle(1)-9*math.Pi/4) > 1e-9 {
		t.Fatal("dial angles")
	}
	for _, ascii := range []bool{false, true} {
		b := tui.New(3, 2)
		c := panelCanvas{b: b, dots: make(map[[2]int]panelDot)}
		c.dot(0, 0, tui.Style{})
		c.dot(0, 1, tui.Style{})
		c.dot(1, 0, tui.Style{})
		c.flush(ascii)
		want := '⠋'
		if ascii {
			want = '*'
		}
		if got := b.Cell(0, 0).Rune; got != want {
			t.Fatalf("ascii=%v got %q want %q", ascii, got, want)
		}
	}
}

func TestPanelPageAndLayout(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(2), clock)
	m.snap = &NodeSnapshot{}
	m.snapAt = topBase
	m.snap.Resources.Host = &SnapshotHostResources{}
	m.host.cpu = []float64{.5}
	m.snap.Traffic = &SnapshotTraffic{Directions: &SnapshotTrafficDirections{BillableTx: SnapshotTrafficDirection{NowBps: 1e6}, BillableRx: SnapshotTrafficDirection{NowBps: 2e6}}}
	pressRune(m, '0')
	if topPageLabel(8, topPages[8]) != "[0 Panel]" {
		t.Fatal("page 10 label does not match its shortcut")
	}
	if m.selectedPage().id != "panel" {
		t.Fatal("panel page is not in the strip")
	}
	for _, tc := range []struct {
		w, h  int
		ascii bool
	}{{120, 40, false}, {80, 24, false}, {80, 24, true}} {
		if tc.ascii {
			m.theme = tui.MonoTheme()
		}
		b := tui.New(tc.w, tc.h)
		renderFresh(m, b)
		frame := b.String()
		for _, label := range []string{"Panel", "CPU BUSY", "Extender IN", "Extender OUT", "Socket RX", "Coverage incomplete"} {
			if !strings.Contains(frame, label) {
				t.Fatalf("%dx%d missing %q\n%s", tc.w, tc.h, label, frame)
			}
		}
		if tc.ascii {
			for _, r := range frame {
				if r > 127 {
					t.Fatalf("non-ASCII %q", r)
				}
			}
		}
	}
	pressRune(m, 'f')
	if m.selectedPage().id != "panel" {
		t.Fatal("f must not leave the panel page")
	}
	m.selectPageID("system")
	sys := tui.New(120, 40)
	renderFresh(m, sys)
	if strings.Contains(sys.String(), "CPU BUSY") {
		t.Fatal("System page shows panel content")
	}
}
