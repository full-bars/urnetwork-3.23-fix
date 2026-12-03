package urnettools

import (
	"strings"
	"testing"

	"github.com/urnetwork/connect/internal/tui"
)

func TestTopNowLifetimeTotals(t *testing.T) {
	const gib = 1 << 30
	for _, tc := range []struct {
		name          string
		billed, moved *uint64
		want          []string
		absent        []string
	}{
		{"both", u64ptr(300 * gib), u64ptr(500 * gib), []string{"billed    45.0 GiB", " lifetime 300.0 GiB", "moved     90.0 GiB", " lifetime 500.0 GiB"}, nil},
		{"older provider", nil, nil, []string{"billed    45.0 GiB", "moved     90.0 GiB"}, []string{"lifetime"}},
		{"zero billed only", u64ptr(0), nil, []string{" lifetime 0 B"}, []string{"500.0 GiB"}},
		{"moved only", nil, u64ptr(500 * gib), []string{" lifetime 500.0 GiB"}, []string{"300.0 GiB"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
			snap := topFlowing(t)
			snap.Traffic.LifetimeBillableBytes = tc.billed
			snap.Traffic.LifetimeTotalBytes = tc.moved
			m.apply(0, snap, nil)
			got, _ := showOnSim(t, m, 100, 30)
			for _, s := range tc.want {
				if !strings.Contains(got, s) {
					t.Errorf("missing %q:\n%s", s, got)
				}
			}
			for _, s := range tc.absent {
				if strings.Contains(got, s) {
					t.Errorf("unexpected %q:\n%s", s, got)
				}
			}
		})
	}
}

func TestTopLifetimeTotalsKeepResourcesOnShortScreen(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	snap := topFlowing(t)
	snap.Traffic.LifetimeBillableBytes = u64ptr(300 << 30)
	snap.Traffic.LifetimeTotalBytes = u64ptr(500 << 30)
	m.apply(0, snap, nil)
	got, _ := showOnSim(t, m, 80, 24)
	for _, want := range []string{" lifetime 300.0 GiB", " lifetime 500.0 GiB", "Resources"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
}

func TestTopUniqueClients(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	snap := topFlowing(t)
	snap.UniqueClients = &SnapshotUniqueClients{Lifetime: 134, Hour: 7, Day: 22}
	m.apply(0, snap, nil)
	got, _ := showOnSim(t, m, 120, 40)
	for _, want := range []string{"uniq all  134", "1h / 24h  7 / 22"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
}
