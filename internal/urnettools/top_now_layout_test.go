package urnettools

import (
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

func TestNowLayoutWidths(t *testing.T) {
	for _, width := range []int{30, 36, 44, 60} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
			snap, _ := topFlowingWithFamily(t)
			snap.Traffic.LifetimeBillableBytes = u64ptr(10239 * (1 << 40) / 10)
			snap.Traffic.LifetimeTotalBytes = nil
			m.apply(0, snap, nil)
			m.showFamilyRates, m.showLifetimeTraffic = true, true
			b := tui.New(width, 30)
			m.drawNow(b)
			got := b.String()
			for _, want := range []string{"RATE", "billable", "family", "BYTES", "session", "lifetime", "1023.9T", "moved", "-", "clients", "sessions", "pressure"} {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q:\n%s", want, got)
				}
			}
			for _, line := range strings.Split(got, "\n") {
				if tui.StringWidth(line) > width {
					t.Errorf("line exceeds %d columns: %q", width, line)
				}
			}
			t.Logf("panel:\n%s", got)
		})
	}
}

func TestNowShortScreenKeepsClientsAndResources(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	snap := topFlowing(t)
	snap.Traffic.LifetimeBillableBytes = u64ptr(300 << 30)
	snap.UniqueClients = &SnapshotUniqueClients{Lifetime: 134, Hour: 7, Day: 22}
	m.apply(0, snap, nil)
	got, _ := showOnSim(t, m, 80, 24)
	for _, want := range []string{"clients", "uniq      134 (7/22)", "sessions", "pressure", "Resources", "heap", "fds", "rss"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
}
