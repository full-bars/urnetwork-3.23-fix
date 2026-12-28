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
// then drops, rather than pushing the counts off the row or overflowing it.
func TestDrawProxyGridHeldCountNarrow(t *testing.T) {
	cases := []struct {
		w    int
		want string
	}{
		{120, "9 held by the platform"},
		{80, "9 held by the platform"},
		{60, "9 held"},
		{48, ""},
		{20, ""},
	}
	for _, c := range cases {
		m, _ := heatGridHeldModel(t, 9)
		b := tui.New(c.w, 10)
		m.drawProxyGrid(b)
		got := b.String()
		legend := strings.Split(got, "\n")[9]
		if c.want != "" && !strings.Contains(legend, c.want) {
			t.Fatalf("width %d: legend %q missing %q", c.w, legend, c.want)
		}
		if c.want == "" && strings.Contains(legend, "held") {
			t.Fatalf("width %d: legend %q kept the held count on a narrow row", c.w, legend)
		}
		if !strings.Contains(legend, "up") {
			t.Fatalf("width %d: legend %q lost the state counts", c.w, legend)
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
}
