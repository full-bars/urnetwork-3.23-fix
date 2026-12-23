package urnettools

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// The moved start arrives the same way the traffic start does: absent from
// an older provider, present as the instant it names, with its approx flag.
func TestLifetimeMovedSinceCompatibility(t *testing.T) {
	var old SnapshotTraffic
	if err := json.Unmarshal([]byte(`{"billable_bytes":1,"total_bytes":2,"lifetime_total_bytes":3}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.LifetimeMovedSince != nil || old.LifetimeMovedSinceApprox {
		t.Fatalf("old provider produced a moved start: %v approx=%v", old.LifetimeMovedSince, old.LifetimeMovedSinceApprox)
	}

	var got SnapshotTraffic
	body := `{"lifetime_total_bytes":3,"lifetime_moved_since":"2026-12-12T08:00:00Z","lifetime_moved_since_approx":true}`
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	if got.LifetimeMovedSince == nil || !got.LifetimeMovedSince.Equal(want) {
		t.Fatalf("moved start = %v, want %v", got.LifetimeMovedSince, want)
	}
	if !got.LifetimeMovedSinceApprox {
		t.Fatal("moved start lost its approximate flag")
	}
}

// The label is short enough for the narrow Now column: "since Dec 12", or
// "since before Dec 12" when the totals include history from before the
// start was recorded. It is the local date.
func TestLifetimeMovedSinceLabel(t *testing.T) {
	exact := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	if got := lifetimeMovedSinceLabel(&exact, false); got != "since "+exact.Local().Format("Jan 2") {
		t.Fatalf("exact label = %q", got)
	}
	if got := lifetimeMovedSinceLabel(&exact, true); got != "since before "+exact.Local().Format("Jan 2") {
		t.Fatalf("approx label = %q", got)
	}
	if got := lifetimeMovedSinceLabel(nil, false); got != "" {
		t.Fatalf("absent label = %q, want empty", got)
	}
	zero := time.Time{}
	if got := lifetimeMovedSinceLabel(&zero, false); got != "" {
		t.Fatalf("zero label = %q, want empty", got)
	}
}

func movedSinceSnap(t *testing.T, since *time.Time, approx bool) (*topModel, *tui.Buffer) {
	t.Helper()
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	snap, lt := topFlowingWithFamily(t)
	snap.Traffic.LifetimeBillableBytes = u64ptr(300 << 30)
	snap.Traffic.LifetimeTotalBytes = u64ptr(90 << 30)
	snap.Traffic.LifetimeMovedSince = since
	snap.Traffic.LifetimeMovedSinceApprox = approx
	m.apply(0, snap, nil)
	m.applyTraffic(0, lt, nil)
	return m, tui.New(60, 16)
}

// The Bytes page dates the lifetime moved total with its own start, exact
// or "since before", and stays silent when the provider reports none. The
// traffic start beside it must not stand in for the moved one.
func TestBytesPageMovedSince(t *testing.T) {
	exact := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	traffic := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		since  *time.Time
		approx bool
		want   string
	}{
		{name: "exact", since: &exact, want: "lifetime moved since " + exact.Local().Format("Jan 2")},
		{name: "approximate", since: &exact, approx: true, want: "lifetime moved since before " + exact.Local().Format("Jan 2")},
		{name: "absent"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, b := movedSinceSnap(t, c.since, c.approx)
			m.snap.Traffic.LifetimeTrafficSince = &traffic
			m.drawBytesPage(b, b.Rect())
			got := b.String()
			if c.want == "" {
				if strings.Contains(got, "lifetime moved since") || strings.Contains(got, "since before") {
					t.Fatalf("a provider without a moved start drew one:\n%s", got)
				}
				return
			}
			if !strings.Contains(got, c.want) {
				t.Fatalf("missing %q:\n%s", c.want, got)
			}
			if strings.Contains(got, traffic.Local().Format("Jan 2")) {
				t.Fatalf("the traffic start stood in for the moved start:\n%s", got)
			}
		})
	}
}

// The Now panel carries the moved date under the moved row without widening
// the lifetime column, at the narrowest width the layout test uses.
func TestNowPanelMovedSince(t *testing.T) {
	exact := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		since  *time.Time
		approx bool
		want   string
	}{
		{name: "exact", since: &exact, want: "moved since " + exact.Local().Format("Jan 2")},
		{name: "approximate", since: &exact, approx: true, want: "moved since before " + exact.Local().Format("Jan 2")},
		{name: "absent"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, width := range []int{30, 36} {
				m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
				snap, _ := topFlowingWithFamily(t)
				snap.Traffic.LifetimeBillableBytes = u64ptr(10239 * (1 << 40) / 10)
				snap.Traffic.LifetimeTotalBytes = u64ptr(90 << 30)
				snap.Traffic.LifetimeMovedSince = c.since
				snap.Traffic.LifetimeMovedSinceApprox = c.approx
				m.apply(0, snap, nil)
				m.showLifetimeTraffic = true
				b := tui.New(width, 30)
				m.drawNow(b)
				got := b.String()
				for _, line := range strings.Split(got, "\n") {
					if tui.StringWidth(line) > width {
						t.Fatalf("width %d: line exceeds it: %q\n%s", width, line, got)
					}
				}
				if c.want == "" {
					if strings.Contains(got, "since before") || strings.Contains(got, "moved since") {
						t.Fatalf("width %d: absent moved start drew a label:\n%s", width, got)
					}
					continue
				}
				if !strings.Contains(got, c.want) {
					t.Fatalf("width %d: missing %q:\n%s", width, c.want, got)
				}
			}
		})
	}
}

// Status dates the lifetime moved segment the same way, wraps inside the
// terminal width, and renders exactly as before without the fields.
func TestStatusMovedSince(t *testing.T) {
	exact := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		since  *time.Time
		approx bool
		want   string
	}{
		{name: "exact", since: &exact, want: "total lifetime, since " + exact.Local().Format("Jan 2")},
		{name: "approximate", since: &exact, approx: true, want: "total lifetime, since before " + exact.Local().Format("Jan 2")},
		{name: "absent", want: "total lifetime"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := loadSnapshotFixture(t, "node_snapshot_v1.json")
			total := uint64(90 << 30)
			s.Traffic.LifetimeTotalBytes = &total
			s.Traffic.LifetimeMovedSince = c.since
			s.Traffic.LifetimeMovedSinceApprox = c.approx
			out := renderLiveBlock(s, liveOpts{Width: 200}, "")
			if !strings.Contains(out, c.want) {
				t.Fatalf("missing %q:\n%s", c.want, out)
			}
			if c.since != nil && c.want == "total lifetime" {
				t.Fatal("unreachable")
			}
			narrow := renderLiveBlock(s, liveOpts{Width: 80}, "")
			for _, ln := range strings.Split(strings.TrimRight(narrow, "\n"), "\n") {
				if n := len([]rune(ln)); n > 80 {
					t.Fatalf("narrow line is %d columns: %q", n, ln)
				}
			}
		})
	}
	t.Run("absent provider renders as before", func(t *testing.T) {
		s := loadSnapshotFixture(t, "node_snapshot_v1.json")
		out := renderLiveBlock(s, liveOpts{Width: 200}, "")
		if strings.Contains(out, "since ") {
			t.Fatalf("provider without a moved start drew one:\n%s", out)
		}
	})
}
