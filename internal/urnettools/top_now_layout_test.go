package urnettools

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
	"github.com/urnetwork/connect/internal/tui/tcellui"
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
		"billable", "ipv4 80%  ipv6 20%",
		"moved", "90.0 GiB  ipv4 80%",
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

func bytesPageModelWithExtender(t *testing.T, r ExtenderReading) *topModel {
	t.Helper()
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	snap, lt := topFlowingWithFamily(t)
	m.apply(0, snap, nil)
	m.applyTraffic(0, lt, nil)
	m.extender = r
	return m
}

// The bytes page lists every extender carrier, including the ones that have
// moved nothing yet, so the per-port breakdown is there before traffic arrives.
// A provider that sends no lifetime totals is counted since it started.
func TestBytesPageExtenderCarriers(t *testing.T) {
	r := ExtenderReading{
		Source: SourceControlSocket, Known: true, Running: true,
		CarrierBytes: []ExtenderCarrierBytes{
			{Carrier: "tcp-443", IngressBytes: 3 << 20, EgressBytes: 5 << 20, LiveConns: 2, RateInBps: 1 << 20,
				IngressBytesV4: 2 << 20, EgressBytesV4: 4 << 20, IngressBytesV6: 1 << 20, EgressBytesV6: 1 << 20},
			{Carrier: "udp-443"}, {Carrier: "udp-4053"}, {Carrier: "udp-53"},
		},
	}
	m := bytesPageModelWithExtender(t, r)
	b := tui.New(100, 30)
	m.drawBytesPage(b, b.Rect())
	got := b.String()
	for _, want := range []string{
		"Extender since start", "8.0 MiB relayed",
		"tcp-443", "2 live", "all ports", "ipv4 75%  ipv6 25%",
		"udp-443", "udp-4053", "udp-53", "0 B", "idle",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
}

// With saved lifetime totals the page counts over the lifetime, says when the
// count began, and the e key switches it to the count since the provider started.
func TestBytesPageExtenderLifetimeAndToggle(t *testing.T) {
	r := ExtenderReading{
		Source: SourceControlSocket, Known: true, Running: true, CarrierBytesSinceUnixMs: 1_790_000_000_000,
		CarrierBytes: []ExtenderCarrierBytes{{
			Carrier: "tcp-443", IngressBytes: 1 << 20, EgressBytes: 1 << 20,
			LifetimeIngressBytes: 6 << 30, LifetimeEgressBytes: 2 << 30,
			LifetimeIngressBytesV4: 6 << 30, LifetimeEgressBytesV4: 2 << 30,
		}},
	}
	m := bytesPageModelWithExtender(t, r)
	for i, p := range topPages {
		if p.id == "bytes" {
			m.page = i
		}
	}
	draw := func() string {
		b := tui.New(100, 30)
		m.drawBytesPage(b, b.Rect())
		return b.String()
	}
	got := draw()
	for _, want := range []string{"Extender lifetime", "8.0 GiB relayed", "counting since 2026-09-21", "e: since start"} {
		if !strings.Contains(got, want) {
			t.Errorf("lifetime view is missing %q:\n%s", want, got)
		}
	}
	m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: 'e'})
	got = draw()
	for _, want := range []string{"Extender since start", "2.0 MiB relayed", "e: lifetime"} {
		if !strings.Contains(got, want) {
			t.Errorf("since-start view is missing %q:\n%s", want, got)
		}
	}
}

// The stacked bars say which glyph is IPv4 and which is IPv6 when the terminal
// cannot draw the blocks or colors.
func TestBytesPageExtenderASCIIBars(t *testing.T) {
	r := ExtenderReading{
		Source: SourceControlSocket, Known: true, Running: true,
		CarrierBytes: []ExtenderCarrierBytes{{Carrier: "tcp-443", IngressBytes: 4 << 20,
			IngressBytesV4: 3 << 20, IngressBytesV6: 1 << 20}},
	}
	m := bytesPageModelWithExtender(t, r)
	m.theme.ASCII = true
	b := tui.New(100, 30)
	m.drawBytesPage(b, b.Rect())
	got := b.String()
	if !strings.Contains(got, "# ipv4 75%  = ipv6 25%") || !strings.Contains(got, "#") || !strings.Contains(got, "=") {
		t.Errorf("the ASCII bar does not name its glyphs:\n%s", got)
	}
	for _, r := range got {
		if r > 0x7e && r != '\n' && r != '╭' && r != '╮' && r != '╰' && r != '╯' && r != '│' && r != '─' && r != '↓' && r != '↑' {
			t.Errorf("a non-ASCII glyph %q drew in ASCII mode:\n%s", r, got)
			break
		}
	}
}

// With the extender off, or with no reading, the page is as it was.
func TestBytesPageExtenderHiddenWhenOff(t *testing.T) {
	for name, r := range map[string]ExtenderReading{
		"off":        {Source: SourceControlSocket, Known: true, Running: false, CarrierBytes: []ExtenderCarrierBytes{{Carrier: "tcp-443"}}},
		"no reading": {},
	} {
		t.Run(name, func(t *testing.T) {
			m := bytesPageModelWithExtender(t, r)
			b := tui.New(60, 24)
			m.drawBytesPage(b, b.Rect())
			if got := b.String(); strings.Contains(got, "extender relayed") || strings.Contains(got, "tcp-443") {
				t.Fatalf("extender block drew:\n%s", got)
			}
		})
	}
}

// A short box keeps one row per carrier before it draws the notes or the bar of
// all ports, and never draws past the box.
func TestBytesPageExtenderShortBox(t *testing.T) {
	carrier := func(name string) ExtenderCarrierBytes {
		return ExtenderCarrierBytes{Carrier: name, IngressBytes: 1 << 20, IngressBytesV4: 1 << 20, LiveConnsV4: 1}
	}
	r := ExtenderReading{
		Source: SourceControlSocket, Known: true, Running: true,
		CarrierBytes: []ExtenderCarrierBytes{carrier("tcp-443"), carrier("udp-443"), carrier("udp-4053"), carrier("udp-53")},
	}
	m := bytesPageModelWithExtender(t, r)
	// The box has 2 frame rows. The totals take rows 0 to 8 and the headline row
	// 10, so a height of 17 leaves rows 11 to 16 for 4 carriers and one note.
	b := tui.New(60, 19)
	m.drawBytesPage(b, b.Rect())
	got := b.String()
	for _, want := range []string{"tcp-443", "udp-443", "udp-4053", "udp-53"} {
		if !strings.Contains(got, want) {
			t.Errorf("carrier %q was dropped:\n%s", want, got)
		}
	}
	if strings.Contains(got, "all ports") {
		t.Errorf("the all-ports bar drew while a carrier row would not fit:\n%s", got)
	}
	// One row fewer and the note goes before any carrier does.
	b = tui.New(60, 18)
	m.drawBytesPage(b, b.Rect())
	got = b.String()
	for _, want := range []string{"tcp-443", "udp-443", "udp-4053", "udp-53"} {
		if !strings.Contains(got, want) {
			t.Errorf("carrier %q was dropped for a note in a box of height 16:\n%s", want, got)
		}
	}
}
