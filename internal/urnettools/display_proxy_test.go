package urnettools

import (
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

func TestDisplayDoesNotAddSavedOrDroppedToLive(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.snap = &NodeSnapshot{Proxies: SnapshotProxies{Up: 2, Degraded: 3, Connecting: 4, SavedUnreached: 4}}
	b := tui.New(160, 6)
	m.drawBlendSummaryStrip(b)
	if !strings.Contains(b.String(), "2 / 9") {
		t.Fatal(b.String())
	}
	out := renderLiveBlock(m.snap, liveOpts{Width: 120}, "")
	if !strings.Contains(out, "2 up") || !strings.Contains(out, "4 at startup still unreached") {
		t.Fatal(out)
	}
}

func TestStatusSummarySeparatesSavedGrades(t *testing.T) {
	rows := makeStatusRows(Provider{Running: true}, &NodeSnapshot{Proxies: SnapshotProxies{Up: 1, SavedUnreached: 5}}, ExtenderReading{}, nil)
	if got := rows[2].Text; !strings.Contains(got, "1 up,") || !strings.Contains(got, "5 saved up at startup still unreached") {
		t.Fatal(got)
	}
}
