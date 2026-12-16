package urnettools

import (
	"fmt"
	"strings"
	"testing"
	"time"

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

// The billable rate and the family shares are dim when there is nothing
// moving, or when the connection is stale, and carry their colors when the
// provider is live.
func TestNowLayoutRateStyles(t *testing.T) {
	th := tui.DefaultTheme()
	for _, tc := range []struct {
		name  string
		idle  bool
		stale bool
		dim   bool
	}{
		{"flowing", false, false, false},
		{"idle", true, false, true},
		{"stale", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestModel(th, topProviders(1), &fakeClock{t: topBase})
			snap, _ := topFlowingWithFamily(t)
			if tc.idle {
				snap.Rate.NowBps = 0
				snap.Traffic.TotalNowBps = 0
				f := snap.Traffic.Directions.Families
				for _, split := range []*SnapshotFamilySplit{&f.BillableRx, &f.BillableTx, &f.TotalRx, &f.TotalTx} {
					split.V4.NowBps, split.V6.NowBps = 0, 0
				}
			}
			m.apply(0, snap, nil)
			if tc.stale {
				m.conn = topDisconnected
			}
			m.showFamilyRates = true
			b := tui.New(36, 30)
			m.drawNow(b)
			// The billable value starts at column 10 (key column plus "billable").
			billable := b.Cell(10, 1).Style
			family := b.Cell(10, 3).Style
			if tc.dim {
				if billable != th.Dim || family != th.Dim {
					t.Fatalf("idle/stale rows are not dim: billable=%+v family=%+v want %+v", billable, family, th.Dim)
				}
				return
			}
			if billable != th.OK {
				t.Fatalf("flowing billable style %+v, want %+v", billable, th.OK)
			}
			if family == th.Dim {
				t.Fatalf("flowing family share is dim:\n%s", b.String())
			}
		})
	}
}

// A provider that sends no traffic block keeps the plain rate fallback.
func TestNowLayoutWithoutTraffic(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	snap := topFlowing(t)
	snap.Traffic = nil
	m.apply(0, snap, nil)
	b := tui.New(36, 30)
	m.drawNow(b)
	got := b.String()
	for _, want := range []string{"current", "1m avg", "5m avg", "clients", "sessions", "pressure"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
	for _, absent := range []string{"RATE", "BYTES"} {
		if strings.Contains(got, absent) {
			t.Errorf("unexpected %q without a traffic block:\n%s", absent, got)
		}
	}
}

// The lifetime column and the family line are optional: hiding either one
// leaves no heading or value behind.
func TestNowLayoutOptionalColumns(t *testing.T) {
	t.Run("lifetime off", func(t *testing.T) {
		m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
		snap, _ := topFlowingWithFamily(t)
		snap.Traffic.LifetimeBillableBytes = u64ptr(300 << 30)
		m.apply(0, snap, nil)
		m.showLifetimeTraffic = false
		m.showFamilyRates = true
		b := tui.New(36, 30)
		m.drawNow(b)
		got := b.String()
		if strings.Contains(got, "lifetime") || strings.Contains(got, "300G") {
			t.Errorf("lifetime column drew while off:\n%s", got)
		}
		if !strings.Contains(got, "session") {
			t.Errorf("session column is missing:\n%s", got)
		}
	})

	t.Run("family off", func(t *testing.T) {
		m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
		snap, _ := topFlowingWithFamily(t)
		m.apply(0, snap, nil)
		m.showLifetimeTraffic = true
		m.showFamilyRates = false
		b := tui.New(36, 30)
		m.drawNow(b)
		got := b.String()
		if strings.Contains(got, "family") || strings.Contains(got, "v4 ") {
			t.Errorf("family line drew while off:\n%s", got)
		}
	})
}

// The bytes page lists the session and lifetime totals in full units and the
// live proxy sums under their own caption.
func TestBytesPageRows(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	snap, lt := topFlowingWithFamily(t)
	snap.Traffic.LifetimeBillableBytes = u64ptr(300 << 30)
	snap.Traffic.LifetimeTotalBytes = nil
	m.apply(0, snap, nil)
	m.applyTraffic(0, lt, nil)
	if !m.hasTraffic() {
		t.Fatal("the fixture has no traffic block")
	}
	b := tui.New(60, 16)
	m.drawBytesPage(b, b.Rect())
	got := b.String()
	for _, want := range []string{
		"Bytes",
		"session billable", "45.0 GiB",
		"session moved", "90.0 GiB",
		"lifetime billable", "300.0 GiB",
		"lifetime moved", "-",
		"proxy counter sums, restored history included",
		"moved counts every socket byte, so it exceeds billable",
		"billable v4", "80%",
		"billable v6", "20%",
		"moved v4", "72.0 GiB",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
}

// The lifetime start line appears only when the provider reports it. A
// provider that omits the field renders as before.
func TestBytesPageLifetimeSince(t *testing.T) {
	utc := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	lateZone := time.Date(2026, 12, 10, 20, 0, 0, 0, time.FixedZone("behind", -8*3600))
	cases := []struct {
		name  string
		since *time.Time
		want  string
	}{
		{name: "reported", since: &utc, want: "lifetime moved since " + utc.Local().Format("Jan 2") + ""},
		{name: "reported in another zone", since: &lateZone, want: "lifetime moved since " + lateZone.Local().Format("Jan 2") + ""},
		{name: "absent"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
			snap, lt := topFlowingWithFamily(t)
			snap.Traffic.LifetimeMovedSince = c.since
			m.apply(0, snap, nil)
			m.applyTraffic(0, lt, nil)
			b := tui.New(60, 16)
			m.drawBytesPage(b, b.Rect())
			got := b.String()
			if c.want == "" {
				if strings.Contains(got, "lifetime moved since") {
					t.Fatalf("a provider without the field drew a start line:\n%s", got)
				}
				return
			}
			if !strings.Contains(got, c.want) {
				t.Fatalf("missing %q:\n%s", c.want, got)
			}
		})
	}
}

// The b key opens the bytes page from the dashboard.
func TestBytesPageKey(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	m.apply(0, topFlowing(t), nil)
	pressRune(m, 'b')
	if want := pageByID("bytes"); m.page != want {
		t.Fatalf("b went to page %d, want the bytes page %d", m.page, want)
	}
}
