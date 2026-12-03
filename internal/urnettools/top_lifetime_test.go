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
	snap.UniqueClients = &SnapshotUniqueClients{Lifetime: 134, Hour: 7, Day: 22}
	m.apply(0, snap, nil)
	got, _ := showOnSim(t, m, 80, 24)
	for _, want := range []string{" lifetime 300.0 GiB", " lifetime 500.0 GiB", "uniq      134 (7/22)", "Resources", "heap", "fds", "rss"} {
		if !strings.Contains(got, want) {
			t.Errorf("80x24 missing %q:\n%s", want, got)
		}
	}

	// With RestartPending active at 80x24, Resources must still stay unclipped.
	snap.RestartPending = true
	m.apply(0, snap, nil)
	got, _ = showOnSim(t, m, 80, 24)
	for _, want := range []string{"RESTART PENDING", "Resources", "heap", "fds", "rss"} {
		if !strings.Contains(got, want) {
			t.Errorf("80x24 restart-pending missing %q:\n%s", want, got)
		}
	}

	// At 100x30 both full unique client rows and all Resources rows fit.
	snap.RestartPending = false
	m.apply(0, snap, nil)
	got, _ = showOnSim(t, m, 100, 30)
	for _, want := range []string{"uniq all  134", "1h / 24h  7 / 22", "Resources", "heap", "fds", "rss"} {
		if !strings.Contains(got, want) {
			t.Errorf("100x30 missing %q:\n%s", want, got)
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

func TestTopNowStateReasonVisibleWithLifetimeAndUniqueClients(t *testing.T) {
	reason := "all proxies down"
	t.Run("short 80x24 with traffic lifetime and reason", func(t *testing.T) {
		m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
		snap := topFlowing(t)
		snap.State = "degraded"
		snap.StateReason = &reason
		snap.Traffic.LifetimeBillableBytes = u64ptr(300 << 30)
		snap.Traffic.LifetimeTotalBytes = u64ptr(500 << 30)
		m.apply(0, snap, nil)
		got, _ := showOnSim(t, m, 80, 24)
		for _, want := range []string{reason, "Resources", "heap", "fds", "rss"} {
			if !strings.Contains(got, want) {
				t.Errorf("80x24 missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("23-row side column with lifetime unique clients and reason", func(t *testing.T) {
		m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
		snap := topFlowing(t)
		snap.State = "degraded"
		snap.StateReason = &reason
		snap.Traffic.LifetimeBillableBytes = u64ptr(300 << 30)
		snap.Traffic.LifetimeTotalBytes = u64ptr(500 << 30)
		snap.UniqueClients = &SnapshotUniqueClients{Lifetime: 134, Hour: 7, Day: 22}
		m.apply(0, snap, nil)
		got, _ := showOnSim(t, m, 100, 26)
		for _, want := range []string{reason, "Resources", "heap", "fds", "rss"} {
			if !strings.Contains(got, want) {
				t.Errorf("100x26 missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("no traffic with unique clients and reason", func(t *testing.T) {
		m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
		snap := topFlowing(t)
		snap.Traffic = nil
		snap.State = "degraded"
		snap.StateReason = &reason
		snap.UniqueClients = &SnapshotUniqueClients{Lifetime: 134, Hour: 7, Day: 22}
		m.apply(0, snap, nil)
		got, _ := showOnSim(t, m, 80, 24)
		for _, want := range []string{"uniq all  134", "1h / 24h  7 / 22", reason, "Resources", "heap", "fds", "rss"} {
			if !strings.Contains(got, want) {
				t.Errorf("80x24 no-traffic missing %q:\n%s", want, got)
			}
		}
		gotShort, _ := showOnSim(t, m, 80, 20)
		if !strings.Contains(gotShort, reason) {
			t.Errorf("80x20 no-traffic missing %q:\n%s", reason, gotShort)
		}
	})

	t.Run("tall 100x30 fits lifetime unique clients and reason", func(t *testing.T) {
		m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
		snap := topFlowing(t)
		snap.State = "degraded"
		snap.StateReason = &reason
		snap.Traffic.LifetimeBillableBytes = u64ptr(300 << 30)
		snap.Traffic.LifetimeTotalBytes = u64ptr(500 << 30)
		snap.UniqueClients = &SnapshotUniqueClients{Lifetime: 134, Hour: 7, Day: 22}
		m.apply(0, snap, nil)
		got, _ := showOnSim(t, m, 100, 30)
		for _, want := range []string{" lifetime 300.0 GiB", " lifetime 500.0 GiB", "uniq all  134", "1h / 24h  7 / 22", reason, "Resources", "heap", "fds", "rss"} {
			if !strings.Contains(got, want) {
				t.Errorf("100x30 missing %q:\n%s", want, got)
			}
		}
	})
}
