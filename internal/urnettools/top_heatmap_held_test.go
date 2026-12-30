package urnettools

import (
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/tui"
)

// heatGridHeldModel draws a small pool with the snapshot's platform-held count.
func heatGridHeldModel(t *testing.T, held int) (*topModel, tui.Theme) {
	t.Helper()
	th := tui.DefaultTheme()
	clock := &fakeClock{t: topBase}
	m := newTestModel(th, topProviders(1), clock)
	s := topFlowing(t)
	s.Proxies = SnapshotProxies{Up: 4, Degraded: 1, Connecting: 1, Dead: 1, Held: held}
	m.apply(0, s, nil)
	m.proxyCells = makeProxyCells([]uint8{
		connect.ProxyCellUp,
		connect.ProxyCellUp, connect.ProxyCellUp, connect.ProxyCellUp,
		connect.ProxyCellDegraded,
		connect.ProxyCellConnecting,
		connect.ProxyCellDead,
	})
	return m, th
}

// The heatmap legend carries the platform-held count beside the state counts,
// only when the snapshot reports any, and in the dim style the compact line
// uses for it.
func TestDrawProxyGridShowsHeldCount(t *testing.T) {
	m, th := heatGridHeldModel(t, 9)
	b := tui.New(120, 10)
	m.drawProxyGrid(b)
	got := b.String()
	if !strings.Contains(got, "9 held by the platform") {
		t.Fatalf("legend is missing the held count:\n%s", got)
	}
	// The held figure is dim like the rest of the secondary text.
	row := strings.Split(got, "\n")[9]
	at := len([]rune(row[:strings.Index(row, "9 held by the platform")]))
	x := 0
	for _, r := range row {
		if x == at {
			break
		}
		x += tui.RuneWidth(r)
	}
	if c := b.Cell(x, 9); c.Style != th.Dim {
		t.Fatalf("held count style = %+v, want dim %+v", c.Style, th.Dim)
	}

	// Zero held hides the count: no zeroes shown as real.
	m, _ = heatGridHeldModel(t, 0)
	b = tui.New(120, 10)
	m.drawProxyGrid(b)
	if strings.Contains(b.String(), "held") {
		t.Fatalf("legend showed a held count at zero:\n%s", b.String())
	}
}

// A narrow panel keeps the state counts readable: the held phrase shortens,
// then drops, and the state labels tighten before any label is clipped. Every
// state count is asserted at every width so removing the counts below a narrow
// width fails this test.
func TestDrawProxyGridHeldCountNarrow(t *testing.T) {
	cases := []struct {
		w        int
		wantHeld string
		labels   []string
	}{
		{120, "9 held by the platform", []string{"3 up", "1 dropped", "1 connecting", "1 dead", "0 parked"}},
		{80, "9 held by the platform", []string{"3 up", "1 drop", "1 conn", "1 dead", "0 park"}},
		{60, "9 held", []string{"3 up", "1 drop", "1 conn", "1 dead", "0 park"}},
		{48, "9 held", []string{"3 up", "1 dr", "1 cn", "1 dd", "0 pk"}},
		{20, "", []string{"3up", "1dr", "1cn", "1dd", "0pk"}},
	}
	for _, c := range cases {
		m, _ := heatGridHeldModel(t, 9)
		b := tui.New(c.w, 10)
		m.drawProxyGrid(b)
		got := b.String()
		legend := strings.Split(got, "\n")[9]
		if c.wantHeld != "" && !strings.Contains(legend, c.wantHeld) {
			t.Fatalf("width %d: legend %q missing %q", c.w, legend, c.wantHeld)
		}
		if c.wantHeld == "" && strings.Contains(legend, "held") {
			t.Fatalf("width %d: legend %q kept the held count on a narrow row", c.w, legend)
		}
		for _, label := range c.labels {
			if !strings.Contains(legend, label) {
				t.Fatalf("width %d: legend %q missing state count %q", c.w, legend, label)
			}
		}
		for y, line := range strings.Split(got, "\n") {
			if tui.StringWidth(line) > c.w {
				t.Fatalf("width %d: row %d is %d cells wide: %q", c.w, y, tui.StringWidth(line), line)
			}
		}
	}
}

// The "direct" prefix takes room too: with nothing held, the labels shorten
// when the whole row would not fit, and every count stays on screen.
func TestDrawProxyGridLegendFitsWithDirectPrefix(t *testing.T) {
	for w, want := range map[int]string{50: "0 park", 80: "0 parked"} {
		m, _ := heatGridHeldModel(t, 0)
		b := tui.New(w, 10)
		m.drawProxyGrid(b)
		legend := strings.Split(b.String(), "\n")[9]
		if !strings.Contains(legend, "direct ") || !strings.Contains(legend, want) {
			t.Fatalf("width %d: legend %q missing %q", w, legend, want)
		}
	}
	// A connecting direct prefix adds the most cells; the compact labels still
	// keep every state count on the row, parked included.
	for _, w := range []int{48, 50} {
		m, _ := heatGridHeldModel(t, 0)
		m.proxyCells[0].state = connect.ProxyCellConnecting
		b := tui.New(w, 10)
		m.drawProxyGrid(b)
		got := b.String()
		legend := strings.Split(got, "\n")[9]
		if !strings.Contains(legend, "direct connecting") {
			t.Fatalf("width %d: legend %q lost the direct prefix", w, legend)
		}
		for _, label := range []string{"3 up", "1 dr", "1 cn", "1 dd", "0 pk"} {
			if !strings.Contains(legend, label) {
				t.Fatalf("width %d: legend %q missing state count %q", w, legend, label)
			}
		}
		for y, line := range strings.Split(got, "\n") {
			if tui.StringWidth(line) > w {
				t.Fatalf("width %d: row %d is %d cells wide: %q", w, y, tui.StringWidth(line), line)
			}
		}
	}
}

func TestHeldCellHasItsOwnStateAndCountsOnce(t *testing.T) {
	if proxyCellStateName(connect.ProxyCellHeld) != "held" {
		t.Fatalf("held state name = %q", proxyCellStateName(connect.ProxyCellHeld))
	}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.snap = &NodeSnapshot{Proxies: SnapshotProxies{Up: 1, Held: 1, DirectState: "none"}}
	m.proxyCells = []proxyCell{
		{index: 0, state: connect.ProxyCellUp},
		{index: 1, state: connect.ProxyCellUp},
		{index: 2, state: connect.ProxyCellHeld},
	}
	got := m.probeCoverageTotals()
	if got.parked != 0 || got.held != 1 || got.total != 2 || got.up != 1 {
		t.Fatalf("coverage totals = %+v, want held once and parked zero", got)
	}
}
