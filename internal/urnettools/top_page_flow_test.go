package urnettools

import (
	"math"
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

func TestFlowMathAndDots(t *testing.T) {
	for _, tc := range []struct{ input, want float64 }{{0, 0}, {40, 1}, {80, 1}, {2.5, math.Pow(2.5/40, .4)}} {
		if got := flowLevel(tc.input); math.Abs(got-tc.want) > 1e-9 {
			t.Fatalf("level(%v) = %v", tc.input, got)
		}
	}
	if math.Abs(flowAngle(0)-3*math.Pi/4) > 1e-9 || math.Abs(flowAngle(1)-9*math.Pi/4) > 1e-9 {
		t.Fatal("dial angles")
	}
	for _, ascii := range []bool{false, true} {
		b := tui.New(3, 2)
		c := flowCanvas{b: b, dots: make(map[[2]int]flowDot)}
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

func TestFlowToggleAndLayout(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(2), clock)
	m.snap = &NodeSnapshot{}
	m.snap.Resources.Host = &SnapshotHostResources{}
	m.host.cpu = []float64{.5}
	m.snap.Traffic = &SnapshotTraffic{Directions: &SnapshotTrafficDirections{BillableTx: SnapshotTrafficDirection{NowBps: 1e6}, BillableRx: SnapshotTrafficDirection{NowBps: 2e6}}}
	pressRune(m, '8')
	pressRune(m, 'f')
	if !m.flow {
		t.Fatal("f did not select Flow")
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
		for _, label := range []string{"Flow", "CPU BUSY", "CPU split by subsystem: not available yet", "Extender IN", "Extender OUT", "Socket RX", "Coverage incomplete"} {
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
	if m.flow {
		t.Fatal("f did not restore charts")
	}
}
