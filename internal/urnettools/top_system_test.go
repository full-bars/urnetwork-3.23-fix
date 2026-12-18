package urnettools

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

func TestTopHostHistory(t *testing.T) {
	var h topHostHistory
	sample := func(busy, total uint64, at string) {
		h.observe(&SnapshotHostResources{
			CPUBusyJiffies: &busy, CPUTotalJiffies: &total,
			MemTotalBytes: new(uint64(64)), MemAvailableBytes: new(uint64(40)),
		}, at, topBase)
	}
	sample(20, 100, "a")
	if len(h.cpu) != 0 || len(h.used) != 1 || h.used[0] != 24 {
		t.Fatalf("initial sample: %+v", h)
	}
	sample(20, 100, "a")
	if len(h.cpu) != 0 || len(h.used) != 1 {
		t.Fatalf("cached sample: %+v", h)
	}
	sample(50, 140, "b")
	sample(50, 180, "c")
	if len(h.cpu) != 2 || h.cpu[0] != .75 || h.cpu[1] != 0 || len(h.used) != 3 {
		t.Fatalf("CPU deltas: %+v", h)
	}
	sample(10, 200, "d") // Busy regressed while total advanced.
	if len(h.cpu) != 0 || len(h.used) != 1 {
		t.Fatalf("busy counter reset: %+v", h)
	}
	sample(12, 20, "e") // Total regressed while busy advanced.
	sample(17, 30, "f")
	if len(h.cpu) != 1 || h.cpu[0] != .5 {
		t.Fatalf("total counter reset: %+v", h)
	}
	sample(30, 35, "g") // Busy advanced farther than total.
	if len(h.cpu) != 0 {
		t.Fatalf("invalid CPU delta: %+v", h)
	}
	h.observe(nil, "", topBase)
	if len(h.cpu) != 0 || len(h.used) != 0 || h.total != 0 {
		t.Fatalf("missing block: %+v", h)
	}
}

func TestTopSystemPage(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.NeonTheme(), topProviders(2), clock)
	pressRune(m, '8')
	if m.pageIndex() != 0 {
		t.Fatal("Host available without readings")
	}
	src := newDemoTopSource(func() time.Time { return clock.t })
	for range 65 {
		clock.t = clock.t.Add(time.Second)
		s, err := src.Fetch(m.providers[0])
		if err != nil {
			t.Fatal(err)
		}
		m.apply(0, s, nil)
	}
	strip, _ := m.pageStrip(m.pageArea())
	pos := slices.Index(strip, pageByID("system"))
	if pos < 0 {
		t.Fatal("Host is not offered")
	}
	pressRune(m, topPageKey(pos))
	if m.pageIndex() != pageByID("system") {
		t.Fatalf("%c did not select Host", topPageKey(pos))
	}
	for _, c := range []struct {
		name  string
		w, h  int
		ascii bool
	}{
		{"wide", 120, 40, false},
		{"short", 80, 20, false},
		{"ascii", 80, 24, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.ascii {
				m.theme = tui.MonoTheme()
			}
			b := tui.New(c.w, c.h)
			renderFresh(m, b)
			frame := b.String()
			requireSystemText(t, frame, hostTab(m), "Host CPU", "Host memory", "Total", "Used", "Available",
				"Cached", "Free", "Buffers", "Swap", "Provider CPU", "Provider RSS", "100%", "peak")
			var braille bool
			for y := m.contentRect.Y; y < m.contentRect.Y+m.contentRect.H; y++ {
				for x := range c.w {
					cell := b.Cell(x, y)
					braille = braille || cell.Rune >= 0x2800 && cell.Rune <= 0x28ff
					if c.ascii && (cell.Rune > 127 || cell.Style != (tui.Style{})) {
						t.Fatalf("monochrome page has non-ASCII or styled cell at %d,%d: %+v", x, y, cell)
					}
				}
			}
			if braille == c.ascii {
				t.Fatalf("braille present = %t, ASCII = %t", braille, c.ascii)
			}
		})
	}

	narrow := tui.New(28, 13)
	narrow.Fill(narrow.Rect(), ' ', tui.Style{})
	m.drawSystemPage(narrow, tui.Rect{X: 1, Y: 1, W: 26, H: 10})
	requireSystemText(t, narrow.String(), "Host CPU", "Provider CPU", "Provider RSS", "Host memory")
	m.drawSystemPage(narrow, tui.Rect{X: 1, Y: 1, W: 18, H: 2})
	if narrow.Cell(0, 1).Rune != ' ' || narrow.Cell(27, 1).Rune != ' ' || narrow.Cell(1, 0).Rune != ' ' {
		t.Fatal("Host drew outside its rectangle")
	}

	s := *m.snap
	s.Resources.Host = nil
	m.apply(0, &s, nil)
	b := tui.New(120, 40)
	renderFresh(m, b)
	requireSystemText(t, b.String(), hostTab(m), "Host readings unavailable", "Provider CPU", "Provider RSS", "peak")
	if strings.Contains(b.String(), "Host CPU") || strings.Contains(b.String(), "Host memory") {
		t.Fatal("Host drew host readings without a host block")
	}

	next, err := src.Fetch(m.providers[0])
	if err != nil {
		t.Fatal(err)
	}
	m.apply(0, next, nil)
	restarted := *next
	restarted.StartedAt = "restart"
	m.apply(0, &restarted, nil)
	if len(m.host.cpu) != 0 || len(m.host.used) != 1 {
		t.Fatalf("restart kept host history: %+v", m.host)
	}
	m.selectProviderIndex(1)
	if m.host.total != 0 || len(m.host.used) != 0 {
		t.Fatalf("provider switch kept host history: %+v", m.host)
	}
}

// hostTab is the strip label the Host page carries at its position among the
// pages on offer.
func hostTab(m *topModel) string {
	strip, _ := m.pageStrip(m.pageArea())
	return "[" + string(topPageKey(slices.Index(strip, pageByID("system")))) + " Host]"
}

func requireSystemText(t *testing.T, frame string, labels ...string) {
	t.Helper()
	for _, label := range labels {
		if !strings.Contains(frame, label) {
			t.Errorf("missing %q in:\n%s", label, frame)
		}
	}
}

func TestSystemTrendSampleTimes(t *testing.T) {
	values := make([]float64, 12)
	one := make([]time.Time, len(values))
	five := make([]time.Time, len(values))
	for i := range values {
		values[i] = float64(i+1) / 12
		one[i] = topBase.Add(-time.Duration(len(values)-1-i) * time.Second)
		five[i] = topBase.Add(-time.Duration(len(values)-1-i) * 5 * time.Second)
	}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.snapAt = topBase
	render := func(times []time.Time) string {
		b := tui.New(80, 8)
		m.drawSystemTrend(b, "CPU", values, times, 1, systemPercent, m.theme.OK)
		return b.String()
	}
	if got, old := render(one), render(nil); got != old {
		t.Fatalf("one-second chart changed:\n%s\nold:\n%s", got, old)
	}
	if render(five) == render(one) {
		t.Fatal("five-second cadence rendered like one-second cadence")
	}
	chart := remoteChart{Now: topBase, Newest: topBase, Interval: time.Second, Window: time.Minute, Times: five, noEase: true}
	points := remotePointsOf(chart, values, 120)
	for _, point := range points {
		if point.v == values[0] {
			if point.x > 11 {
				t.Fatalf("five-second samples start too far right: %v", point.x)
			}
			return
		}
	}
	t.Fatal("first five-second sample missing from chart")
}

func TestTopHostHistorySampleTimes(t *testing.T) {
	var h topHostHistory
	for i := range 3 {
		busy, total := uint64(10+i*5), uint64(100+i*10)
		at := topBase.Add(time.Duration(i) * 5 * time.Second)
		h.observe(&SnapshotHostResources{CPUBusyJiffies: &busy, CPUTotalJiffies: &total, MemTotalBytes: new(uint64(64)), MemAvailableBytes: new(uint64(40))}, at.Format(time.RFC3339Nano), at)
	}
	if len(h.cpuAt) != 2 || len(h.usedAt) != 3 || h.cpuAt[0] != topBase.Add(5*time.Second) || h.usedAt[2] != topBase.Add(10*time.Second) {
		t.Fatalf("sample times: %+v", h)
	}
}

// The resident memory history keeps the arrival time of each reading, trimmed
// together with the values, so a ten second refresh is not drawn one second apart.
func TestTopRSSHistoryKeepsArrivalTimes(t *testing.T) {
	m, clock := liveModel(t, 10*time.Second)
	for i := 0; i < topRSSHistory+5; i++ {
		clock.Advance(10 * time.Second)
		s := topFlowing(t)
		rss := uint64(2<<30) + uint64(i)*(1<<20)
		s.Resources.RSSBytes = &rss
		m.apply(m.gen, s, nil)
	}
	if len(m.rssAt) != len(m.rssHist) || len(m.rssHist) != topRSSHistory {
		t.Fatalf("rss values %d, times %d, want %d each", len(m.rssHist), len(m.rssAt), topRSSHistory)
	}
	for i := 1; i < len(m.rssAt); i++ {
		if got := m.rssAt[i].Sub(m.rssAt[i-1]); got != 10*time.Second {
			t.Fatalf("reading %d is %s after the one before, want 10s", i, got)
		}
	}
	m.rssHist, m.rssAt = nil, nil
	if len(m.rssAt) != 0 {
		t.Fatal("times were not cleared with the values")
	}
}

func TestTopCPUHistoryKeepsSampleTimes(t *testing.T) {
	var c topCPU
	start := time.Unix(1000, 0)
	c.observe(0, start, true)
	for i := 1; i <= topCPUHistory+5; i++ {
		c.observe(float64(i), start.Add(time.Duration(i)*10*time.Second), true)
	}
	if len(c.hist) != topCPUHistory || len(c.histAt) != len(c.hist) {
		t.Fatalf("values %d times %d", len(c.hist), len(c.histAt))
	}
	for i := range c.histAt {
		want := start.Add(time.Duration(i+6) * 10 * time.Second)
		if !c.histAt[i].Equal(want) || c.hist[i] != 0.1 {
			t.Fatalf("sample %d: %v %v", i, c.histAt[i], c.hist[i])
		}
	}
	c.observe(0, start.Add(time.Duration(topCPUHistory+6)*10*time.Second), true)
	if len(c.hist) != 0 || len(c.histAt) != 0 {
		t.Fatal("restart did not clear history")
	}
	c.observe(1, start.Add(time.Duration(topCPUHistory+7)*10*time.Second), true)
	c.reset()
	if len(c.hist) != 0 || len(c.histAt) != 0 {
		t.Fatal("reset did not clear history")
	}
}

func TestTopCPUHistoryPlotsOnTheClientClock(t *testing.T) {
	var c topCPU
	provider := time.Unix(1000, 0)
	client := provider.Add(10 * time.Minute)
	c.seen = client
	c.observe(0, provider, true)
	c.seen = client.Add(10 * time.Second)
	c.observe(5, provider.Add(10*time.Second), true)
	if len(c.histAt) != 1 || !c.histAt[0].Equal(client.Add(10*time.Second)) {
		t.Fatalf("history times %v", c.histAt)
	}
	if c.load != 0.5 {
		t.Fatalf("load %v, want 0.5 from the provider times", c.load)
	}
}
