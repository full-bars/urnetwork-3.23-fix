package urnettools

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

func TestTideFrames(t *testing.T) {
	cb, _ := tui.ThemeByName("colorblind")
	for _, th := range []tui.Theme{tui.DefaultTheme(), tui.MonoTheme(), cb} {
		for _, page := range []string{"overview", "remote", "billable", "total"} {
			for _, size := range [][2]int{{80, 24}, {200, 40}} {
				w, h := size[0], size[1]
				name := fmt.Sprintf("top_tide_%s_%s_%dx%d", page, th.Name, w, h)
				_, _, s := renderUnifiedPage(t, th, unifiedFixture(t, 3, true, false), topGraphModeTide, page, w, h)
				if !strings.Contains(s, " live ") || !strings.Contains(s, " peak ") {
					t.Errorf("%s lacks labels", name)
				}
				for _, line := range strings.Split(s, "\n") {
					if strings.Contains(line, " live ") && strings.Contains(line, " peak ") {
						t.Fatal(line)
					}
				}
				assertGolden(t, name, s)
			}
		}
	}
}

func TestTideMotion(t *testing.T) {
	for _, step := range []time.Duration{time.Second, 1250 * time.Millisecond, 5 * time.Second} {
		start := time.Unix(1000, 0)
		last := 39
		for i := 0; i < 200; i++ {
			cols, _ := tideBuckets([]float64{10}, start, start.Add(time.Duration(i)*100*time.Millisecond), time.Second, step, 40)
			for x, v := range cols {
				if v > 0 {
					if x > last || x < last-1 {
						t.Fatalf("%d to %d", last, x)
					}
					last = x
				}
			}
		}
		if last == 39 {
			t.Fatal("stationary mark")
		}
	}
}

func TestTideRenderedBurst(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.graphMode = topGraphModeTide
	m.page = pageByID("billable")
	last := -1
	for tick := 0; tick < 40; tick++ {
		clock.t = topBase.Add(time.Duration(tick) * 100 * time.Millisecond)
		if tick%10 == 0 {
			s := unifiedFixture(t, 30, false, false)
			s.Rate.HistorySeq += uint64(tick / 10)
			hist := s.Traffic.Directions.BillableTx.HistoryBps
			clear(hist)
			hist[40-tick/10] = 1e6
			m.apply(0, s, nil)
		}
		b := tui.New(80, 24)
		renderFresh(m, b)
		x := -1
		for i := 0; i < 80; i++ {
			if b.Cell(i, 3).Rune == '⣿' {
				x = i
				break
			}
		}
		if x < 0 || (last >= 0 && (x > last || x < last-1 || (tick%10 == 0 && x == last))) {
			t.Fatalf("frame %d burst %d -> %d", tick, last, x)
		}
		last = x
	}
}
