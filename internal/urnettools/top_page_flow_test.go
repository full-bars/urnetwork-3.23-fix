package urnettools

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

func TestFlowPage(t *testing.T) {
	m, b, _ := pageModel(t, 120, 40)
	if i := pageByID("flow"); i != 1 || topPages[i].title != "Lanes" {
		t.Fatalf("Lanes page index = %d", i)
	}
	m.selectPageID("flow")
	renderFresh(m, b)
	text := b.String()
	for _, want := range []string{"[2 Lanes]", "Reading guide:", "URNETWORK", "THIS HOST", "THE INTERNET", "OUT ", "BACK ", "paid", "to websites", "from websites", "relayed by extender, bytes only"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q:\n%s", want, text)
		}
	}
	for _, old := range []string{"RELAY CORE", "earns a hop share", "payout"} {
		if strings.Contains(text, old) {
			t.Errorf("unexpected %q", old)
		}
	}
}

func flowUpperModel(t *testing.T, ascii bool, out, back float64) (*topModel, *tui.Buffer, *time.Time) {
	t.Helper()
	m, b, _ := pageModel(t, 120, 40)
	if ascii {
		m.theme = tui.MonoTheme()
	}
	flowSetRates(m, out, back)
	now := m.snapAt
	m.now = func() time.Time { return now }
	m.selectPageID("flow")
	return m, b, &now
}

func TestFlowUpperLayout(t *testing.T) {
	for _, ascii := range []bool{false, true} {
		for _, tc := range []struct {
			name      string
			out, back float64
			verdict   string
		}{{"balanced", 3 << 20, 3 << 20, "balanced"}, {"out", 6 << 20, 1 << 20, "mostly OUT to the internet"}, {"back", 1 << 20, 6 << 20, "mostly BACK to users"}} {
			t.Run(fmt.Sprintf("%s_ascii%v", tc.name, ascii), func(t *testing.T) {
				m, b, _ := flowUpperModel(t, ascii, tc.out, tc.back)
				renderFresh(m, b)
				text := b.String()
				for _, want := range []string{"OUT 3", "BACK ", "URNETWORK", "THIS HOST", "THE INTERNET", tc.verdict, "paid"} {
					if want == "OUT 3" {
						want = "OUT "
					}
					if !strings.Contains(text, want) {
						t.Errorf("missing %q:\n%s", want, text)
					}
				}
				if ascii {
					for _, r := range text {
						if r > 127 {
							t.Fatalf("non ASCII %q in an ASCII frame:\n%s", r, text)
						}
					}
					if !strings.Contains(text, "*") || !strings.Contains(text, ">") || !strings.Contains(text, "<") {
						t.Errorf("ASCII lanes need dots and arrowheads:\n%s", text)
					}
				}
			})
		}
	}
}

func TestFlowLanesMoveWithTheClock(t *testing.T) {
	m, b, now := flowUpperModel(t, false, 4<<20, 4<<20)
	renderFresh(m, b)
	first := b.String()
	*now = now.Add(200 * time.Millisecond)
	renderFresh(m, b)
	if second := b.String(); second == first {
		t.Errorf("dots did not move:\n%s", first)
	}
	renderFresh(m, b)
	if again := b.String(); again == first {
		t.Errorf("clock moved but frame is unchanged")
	}
}

func TestFlowStaleLanesAreStill(t *testing.T) {
	for _, ascii := range []bool{false, true} {
		m, b, now := flowUpperModel(t, ascii, 4<<20, 4<<20)
		*now = now.Add(time.Hour)
		renderFresh(m, b)
		first := b.String()
		*now = now.Add(300 * time.Millisecond)
		renderFresh(m, b)
		if b.String() != first {
			t.Errorf("stale dots moved with the clock (ascii=%v)", ascii)
		}
		if strings.Contains(first, "MiB/s paid") {
			t.Errorf("stale frame still claims paid traffic:\n%s", first)
		}
		if !strings.Contains(first, "no data") {
			t.Errorf("stale frame has no data text:\n%s", first)
		}
	}
}

func TestFlowZeroRateKeepsOneArrowhead(t *testing.T) {
	m, b, _ := flowUpperModel(t, false, 0, 0)
	renderFresh(m, b)
	text := b.String()
	if !strings.Contains(text, "balanced") || !strings.Contains(text, "▶") || !strings.Contains(text, "◀") {
		t.Errorf("zero rate lanes need both arrowheads and a balanced verdict:\n%s", text)
	}
	rows := strings.Split(text, "\n")
	for _, i := range []int{7, 9} {
		if i < len(rows) && strings.Contains(rows[i], "●") {
			t.Errorf("a zero rate lane must have no dots, row %d: %q", i, rows[i])
		}
	}
}

func TestFlowVerdict(t *testing.T) {
	for _, tc := range []struct {
		out, back float64
		stale     bool
		want      string
	}{
		{0, 0, false, "balanced"}, {1e6, 1e6, false, "balanced"}, {1e6, 1.2e6, false, "balanced"}, {1e6, 2e6, false, "mostly BACK to users"},
		{2e6, 1e6, false, "mostly OUT to the internet"}, {5e6, 0, false, "mostly OUT to the internet"}, {0, 5e6, false, "mostly BACK to users"}, {9e6, 1e6, true, "no data"},
	} {
		if got := flowVerdict(tc.out, tc.back, tc.stale); got != tc.want {
			t.Errorf("flowVerdict(%v, %v, %v) = %q, want %q", tc.out, tc.back, tc.stale, got, tc.want)
		}
	}
}

// A provider that keeps answering with a history that stopped advancing is
// shown as no data once the newest sample is older than the graph window.
func TestFlowReadingStaleWhenHistoryStopsAdvancing(t *testing.T) {
	m, _, now := flowUpperModel(t, false, 4<<20, 4<<20)
	if r := m.flowReading(); !r.known || r.stale {
		t.Fatalf("fresh history is not known: %+v", r)
	}
	*now = now.Add(m.remoteWindow() + time.Second)
	// every poll is accepted, so the snapshot itself is fresh
	m.snapAt = *now
	r := m.flowReading()
	if r.connStale {
		t.Fatalf("the snapshot should be fresh: %+v", r)
	}
	if r.known || !r.stale {
		t.Fatalf("history older than the window is shown as current: %+v", r)
	}
}

// The gold endpoint labels keep their own cells at every compact width. The
// long form stays from width 29, where the two labels no longer meet.
func TestFlowGoldCompactLabelsDoNotOverlap(t *testing.T) {
	for w := 20; w <= 60; w++ {
		m, _, _ := flowUpperModel(t, false, 4<<20, 4<<20)
		b := tui.New(w, 6)
		m.drawFlowGoldCompact(b, 0, m.flowReading())
		row := strings.Split(b.String(), "\n")[0]
		if !strings.Contains(row, "URNETWORK") {
			t.Errorf("width %d: URNETWORK is overwritten: %q", w, row)
		}
		want := "CLIENTS"
		if w >= 29 {
			want = "CLIENTS (filtered)"
		}
		if !strings.Contains(row, want) {
			t.Errorf("width %d: %q is overwritten: %q", w, want, row)
		}
		if w < 29 && strings.Contains(row, "(filtered") {
			t.Errorf("width %d: the long heading is still drawn: %q", w, row)
		}
	}
}

// In the compact layout each label keeps its own cells. A note that does not
// fit beside the rate moves to a free row, and no heading is overwritten.
func TestFlowCompactLabelsDoNotOverlap(t *testing.T) {
	for w := 20; w <= 60; w++ {
		m, _, _ := flowUpperModel(t, false, 4<<20, 4<<20)
		b := tui.New(w, 20)
		m.drawFlowCompact(b, m.flowReading())
		rows := strings.Split(b.String(), "\n")
		out, back := flowPaid("OUT", 4<<20, false), flowPaid("BACK", 4<<20, false)
		if !strings.Contains(rows[1], out) {
			t.Errorf("width %d: the OUT rate is overwritten: %q", w, rows[1])
		}
		if !strings.Contains(rows[5], back) {
			t.Errorf("width %d: the BACK rate is overwritten: %q", w, rows[5])
		}
		if !strings.Contains(rows[0], "URNETWORK") {
			t.Errorf("width %d: URNETWORK is overwritten: %q", w, rows[0])
		}
		text := strings.Join(rows, "\n")
		if !strings.Contains(text, "THE INTERNET") {
			t.Errorf("width %d: THE INTERNET is missing:\n%s", w, text)
		}
		if w >= flowCompactHostHeadingWidth && !strings.Contains(rows[0], "THIS HOST") {
			t.Errorf("width %d: THIS HOST is missing: %q", w, rows[0])
		}
		if w >= 24 {
			for _, note := range []string{"requests to websites", "replies from websites"} {
				if !strings.Contains(text, note[:min(len(note), w-2)]) {
					t.Errorf("width %d: %q is missing:\n%s", w, note, text)
				}
			}
		}
	}
}
