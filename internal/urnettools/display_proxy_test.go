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
	for _, want := range []string{
		"2 connected",
		"7 not connected: 4 connecting, 3 dropped",
		"Of the proxies that worked before the restart, 4 are not back yet",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("live block missing %q:\n%s", want, out)
		}
	}
}

func TestStatusSummarySeparatesSavedGrades(t *testing.T) {
	rows := makeStatusRows(Provider{Running: true}, &NodeSnapshot{Proxies: SnapshotProxies{Up: 1, SavedUnreached: 5}}, ExtenderReading{}, nil)
	if got := rows[2].Text; !strings.Contains(got, "1 connected") || !strings.Contains(got, "5 not back yet") {
		t.Fatal(got)
	}
	if strings.Contains(rows[2].Text, "saved up") {
		t.Fatal(rows[2].Text)
	}
}
