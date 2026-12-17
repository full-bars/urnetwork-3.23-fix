package urnettools

import (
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
		}, at)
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
	h.observe(nil, "")
	if len(h.cpu) != 0 || len(h.used) != 0 || h.total != 0 {
		t.Fatalf("missing block: %+v", h)
	}
}

func TestTopSystemPage(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.NeonTheme(), topProviders(2), clock)
	pressRune(m, '8')
	if m.pageIndex() != 0 {
		t.Fatal("System available without readings")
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
	pressRune(m, '8')
	if m.pageIndex() != 7 {
		t.Fatal("8 did not select System")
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
			requireSystemText(t, frame, "[8 System]", "Host CPU", "Host memory", "Total", "Used", "Available",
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
		t.Fatal("System drew outside its rectangle")
	}

	s := *m.snap
	s.Resources.Host = nil
	m.apply(0, &s, nil)
	b := tui.New(120, 40)
	renderFresh(m, b)
	requireSystemText(t, b.String(), "[8 System]", "Host readings unavailable", "Provider CPU", "Provider RSS", "peak")
	if strings.Contains(b.String(), "Host CPU") || strings.Contains(b.String(), "Host memory") {
		t.Fatal("System drew host readings without a host block")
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

func requireSystemText(t *testing.T, frame string, labels ...string) {
	t.Helper()
	for _, label := range labels {
		if !strings.Contains(frame, label) {
			t.Errorf("missing %q in:\n%s", label, frame)
		}
	}
}
