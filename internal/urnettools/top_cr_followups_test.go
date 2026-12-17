package urnettools

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// The period key keeps to the visible Bytes page. With help open it does nothing.
func TestTopBytesPeriodKeyIgnoredBehindHelp(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.apply(0, topFlowing(t), nil)
	pressRune(m, 'b')
	pressRune(m, '?')
	pressRune(m, 'e')
	if m.bytesSinceStart {
		t.Fatal("e changed the counting period behind the help overlay")
	}
	pressRune(m, '?')
	pressRune(m, 'e')
	if !m.bytesSinceStart {
		t.Fatal("e did not change the counting period on the visible Bytes page")
	}
}

// A snapshot with no sample count is dated from when it was accepted. The
// dating stays put between snapshots and the history ages when they stop.
func TestTopHistoryNewestUsesSnapshotTimeWithoutSampleCount(t *testing.T) {
	m, clock := liveModel(t, time.Second)
	clock.Advance(time.Second)
	s := topFlowing(t)
	s.Rate.HistorySeq = 0
	m.apply(m.gen, s, nil)
	want := m.snapAt.Truncate(time.Second)
	if got := m.historyNewest(time.Second); !got.Equal(want) {
		t.Fatalf("newest = %v, want the snapshot time %v", got, want)
	}
	clock.Advance(30 * time.Second)
	if got := m.historyNewest(time.Second); !got.Equal(want) {
		t.Fatalf("30 seconds later the newest moved to %v, want it to stay at %v", got, want)
	}
}

// Bytes with no known family get their own glyph, not an IPv4 colour.
func TestTopStackedBarShowsUnclassifiedBytes(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.theme.ASCII = true
	flow := carrierFlow{in: 100, in4: 20}
	v4, v6 := flow.parts()
	b := tui.New(10, 1)
	m.stackedBar(b, 0, 0, 10, 1, v4, v6)
	row := strings.TrimRight(strings.Split(b.String(), "\n")[0], " ")
	if row != "##::::::::" {
		t.Fatalf("bar = %q, want 2 IPv4 cells and 8 unclassified", row)
	}
	v4, v6 = carrierFlow{in: 100}.parts()
	b = tui.New(10, 1)
	m.stackedBar(b, 0, 0, 10, 1, v4, v6)
	if row := strings.TrimRight(strings.Split(b.String(), "\n")[0], " "); strings.ContainsAny(row, "#=") {
		t.Fatalf("a flow with no known family drew IPv4 or IPv6 cells: %q", row)
	}
}
