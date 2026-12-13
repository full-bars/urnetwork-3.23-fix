package urnettools

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

func u64ptr(v uint64) *uint64 { return &v }

func topFlowingWithFamily(t *testing.T) (*NodeSnapshot, *LiveTraffic) {
	t.Helper()
	snap := topFlowing(t)
	// Split billable (38.2 MiB/s) into 30.5 MiB/s IPv4 + 7.7 MiB/s IPv6, and
	// total (64.1 MiB/s) into 54.5 MiB/s IPv4 + 9.6 MiB/s IPv6.
	const mib = 1 << 20
	snap.Traffic.Directions = &SnapshotTrafficDirections{
		Families: &SnapshotTrafficFamilies{
			BillableRx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 20.5 * mib},
				V6: SnapshotTrafficDirection{NowBps: 5.2 * mib},
			},
			BillableTx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 10.0 * mib},
				V6: SnapshotTrafficDirection{NowBps: 2.5 * mib},
			},
			TotalRx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 36.5 * mib},
				V6: SnapshotTrafficDirection{NowBps: 6.4 * mib},
			},
			TotalTx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 18.0 * mib},
				V6: SnapshotTrafficDirection{NowBps: 3.2 * mib},
			},
		},
	}
	const gib = 1 << 30
	lt := &LiveTraffic{
		AtUnixNano:        topBase.UnixNano(),
		BillableBytes:     45 * gib,
		TotalBytes:        90 * gib,
		BillableRxBytes:   u64ptr(30 * gib),
		BillableTxBytes:   u64ptr(15 * gib),
		TotalRxBytes:      u64ptr(60 * gib),
		TotalTxBytes:      u64ptr(30 * gib),
		BillableRxBytesV6: u64ptr(6 * gib),
		BillableTxBytesV6: u64ptr(3 * gib),
		TotalRxBytesV6:    u64ptr(12 * gib),
		TotalTxBytesV6:    u64ptr(6 * gib),
	}
	return snap, lt
}

func TestFamilyBytesFromLiveMaths(t *testing.T) {
	t.Run("older provider nil fields", func(t *testing.T) {
		if got := familyBytesFromLive(nil); got.ok {
			t.Fatalf("nil LiveTraffic should not be ok, got %+v", got)
		}
		lt := &LiveTraffic{
			BillableBytes:   100,
			TotalBytes:      200,
			BillableRxBytes: u64ptr(60),
			BillableTxBytes: u64ptr(40),
			TotalRxBytes:    u64ptr(120),
			TotalTxBytes:    u64ptr(80),
		}
		if got := familyBytesFromLive(lt); got.ok {
			t.Fatalf("nil v6 fields should not be ok, got %+v", got)
		}
	})

	t.Run("zero traffic", func(t *testing.T) {
		lt := &LiveTraffic{
			BillableRxBytes:   u64ptr(0),
			BillableTxBytes:   u64ptr(0),
			TotalRxBytes:      u64ptr(0),
			TotalTxBytes:      u64ptr(0),
			BillableRxBytesV6: u64ptr(0),
			BillableTxBytesV6: u64ptr(0),
			TotalRxBytesV6:    u64ptr(0),
			TotalTxBytesV6:    u64ptr(0),
		}
		got := familyBytesFromLive(lt)
		if !got.ok || got.billableV4 != 0 || got.billableV6 != 0 || got.totalV4 != 0 || got.totalV6 != 0 {
			t.Fatalf("zero traffic: got %+v", got)
		}
	})

	t.Run("normal split", func(t *testing.T) {
		lt := &LiveTraffic{
			BillableRxBytes:   u64ptr(700),
			BillableTxBytes:   u64ptr(300),
			TotalRxBytes:      u64ptr(1400),
			TotalTxBytes:      u64ptr(600),
			BillableRxBytesV6: u64ptr(150),
			BillableTxBytesV6: u64ptr(50),
			TotalRxBytesV6:    u64ptr(300),
			TotalTxBytesV6:    u64ptr(100),
		}
		got := familyBytesFromLive(lt)
		if !got.ok || got.billableV4 != 800 || got.billableV6 != 200 || got.totalV4 != 1600 || got.totalV6 != 400 {
			t.Fatalf("normal split: got %+v", got)
		}
	})

	t.Run("clamp when v6 exceeds total", func(t *testing.T) {
		lt := &LiveTraffic{
			BillableRxBytes:   u64ptr(100),
			BillableTxBytes:   u64ptr(50),
			TotalRxBytes:      u64ptr(200),
			TotalTxBytes:      u64ptr(100),
			BillableRxBytesV6: u64ptr(120),
			BillableTxBytesV6: u64ptr(80),
			TotalRxBytesV6:    u64ptr(250),
			TotalTxBytesV6:    u64ptr(100),
		}
		got := familyBytesFromLive(lt)
		if !got.ok || got.billableV4 != 0 || got.billableV6 != 200 || got.totalV4 != 0 || got.totalV6 != 350 {
			t.Fatalf("clamp: got %+v", got)
		}
	})
}

func TestFamilyRatesFromSnapshotMaths(t *testing.T) {
	if _, _, _, _, ok := familyRatesFromSnapshot(nil); ok {
		t.Fatal("nil snapshot should not be ok")
	}
	s := topFlowing(t)
	if _, _, _, _, ok := familyRatesFromSnapshot(s); ok {
		t.Fatal("snapshot without Families should not be ok")
	}
	s.Traffic.Directions = &SnapshotTrafficDirections{
		Families: &SnapshotTrafficFamilies{
			BillableRx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: -5},
				V6: SnapshotTrafficDirection{NowBps: math.NaN()},
			},
			BillableTx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 0},
				V6: SnapshotTrafficDirection{NowBps: 0},
			},
			TotalRx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 1024},
				V6: SnapshotTrafficDirection{NowBps: 512},
			},
			TotalTx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 2048},
				V6: SnapshotTrafficDirection{NowBps: 256},
			},
		},
	}
	b4, b6, t4, t6, ok := familyRatesFromSnapshot(s)
	if !ok {
		t.Fatal("expected ok=true")
	}
	if b4 != 0 || b6 != 0 || t4 != 3072 || t6 != 768 {
		t.Fatalf("got b4=%v b6=%v t4=%v t6=%v", b4, b6, t4, t6)
	}
}

// A proxy respawn drops the LiveTraffic sums while the snapshot's monotonic
// session totals (tr.BillableBytes, tr.TotalBytes) keep growing. The v4 / v6
// byte rows must derive both IPv4 and IPv6 from the same LiveTraffic sums and
// never subtract live IPv6 from the snapshot session total.
func TestTopNowFamilyBytesRespawnUsesSingleBaseline(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)

	const gib = 1 << 30
	snap := topFlowing(t)
	// Session totals kept growing across an earlier proxy respawn.
	snap.Traffic.BillableBytes = 100 * gib
	snap.Traffic.TotalBytes = 200 * gib
	m.apply(0, snap, nil)

	// After respawn, live proxy sums dropped to 10 GiB billable (2 GiB v4, 8 GiB v6)
	// and 20 GiB total (5 GiB v4, 15 GiB v6). Mixing baselines would have shown
	// 92.0 GiB for billable IPv4 and 185.0 GiB for total IPv4.
	lt := &LiveTraffic{
		AtUnixNano:        topBase.Add(time.Second).UnixNano(),
		BillableBytes:     10 * gib,
		TotalBytes:        20 * gib,
		BillableRxBytes:   u64ptr(6 * gib),
		BillableTxBytes:   u64ptr(4 * gib),
		TotalRxBytes:      u64ptr(12 * gib),
		TotalTxBytes:      u64ptr(8 * gib),
		BillableRxBytesV6: u64ptr(5 * gib),
		BillableTxBytesV6: u64ptr(3 * gib),
		TotalRxBytesV6:    u64ptr(9 * gib),
		TotalTxBytesV6:    u64ptr(6 * gib),
	}
	m.applyTraffic(0, lt, nil)

	m.selectPageID("bytes")
	got, _ := showOnSim(t, m, 120, 40)
	for _, want := range []string{"session billable    100.0 GiB", "session moved       200.0 GiB", "billable v4         2.0 GiB (20%)", "billable v6         8.0 GiB (80%)", "moved v4            5.0 GiB (25%)", "moved v6            15.0 GiB (75%)"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "92.0 GiB") || strings.Contains(got, "185.0 GiB") {
		t.Fatalf("mixed baselines:\n%s", got)
	}

}

func TestTopNowFamilyOlderProviderAndZeroTraffic(t *testing.T) {
	t.Run("older provider draws no ipv4 or ipv6 rows", func(t *testing.T) {
		clock := &fakeClock{t: topBase}
		m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
		m.apply(0, topFlowing(t), nil)
		got, _ := showOnSim(t, m, 120, 40)
		if strings.Contains(got, "  ipv4") || strings.Contains(got, "  ipv6") ||
			strings.Contains(got, "  live v4") || strings.Contains(got, "  live v6") {
			t.Fatalf("older provider should not draw ipv4/ipv6 rows:\n%s", got)
		}
	})

	t.Run("zero traffic draws zero ipv4 and ipv6 rows with no percent", func(t *testing.T) {
		clock := &fakeClock{t: topBase}
		m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
		snap := topFlowing(t)
		snap.Traffic.Directions = &SnapshotTrafficDirections{
			Families: &SnapshotTrafficFamilies{},
		}
		m.apply(0, snap, nil)
		m.applyTraffic(0, &LiveTraffic{
			AtUnixNano:        topBase.UnixNano(),
			BillableRxBytes:   u64ptr(0),
			BillableTxBytes:   u64ptr(0),
			TotalRxBytes:      u64ptr(0),
			TotalTxBytes:      u64ptr(0),
			BillableRxBytesV6: u64ptr(0),
			BillableTxBytesV6: u64ptr(0),
			TotalRxBytesV6:    u64ptr(0),
			TotalTxBytesV6:    u64ptr(0),
		}, nil)
		got, _ := showOnSim(t, m, 120, 40)
		if !strings.Contains(got, "family   v4 0% v6 0%") {
			t.Fatalf("missing zero family share:\n%s", got)
		}
		m.selectPageID("bytes")
		got, _ = showOnSim(t, m, 120, 40)
		for _, want := range []string{"billable v4", "billable v6", "moved v4", "moved v6"} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q:\n%s", want, got)
			}
		}

	})
}

func TestTopNowFamilyShareAndNarrowBox(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	v4Style, v6Style := familyPalette(m.theme)

	t.Run("80/20 rounding agrees with familyShare and styles value and percent", func(t *testing.T) {
		const mib = 1 << 20
		v4, v6 := 30.5*mib, 7.7*mib
		p4, p6, idle := familyShare(v4, v6)
		if idle || p4 != 80 || p6 != 20 {
			t.Fatalf("familyShare(30.5, 7.7) = (%d, %d, %v), want (80, 20, false)", p4, p6, idle)
		}
		b := tui.New(28, 2)
		m.kvFamilySplit(b, 0, "38.2 MiB/s", v4, v6, familyRateRowKeys, tui.Rate, v4Style, v6Style)
		lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 lines, got %d: %q", len(lines), lines)
		}
		if want := "  ipv4    30.5 MiB/s     80%"; lines[0] != want {
			t.Fatalf("row 0 = %q, want %q", lines[0], want)
		}
		if want := "  ipv6     7.7 MiB/s     20%"; lines[1] != want {
			t.Fatalf("row 1 = %q, want %q", lines[1], want)
		}
		if got := b.Cell(10, 0).Style; got != v4Style {
			t.Fatalf("v4 value style = %+v, want %+v", got, v4Style)
		}
		if got := b.Cell(25, 0).Style; got != v4Style {
			t.Fatalf("v4 percent style = %+v, want %+v", got, v4Style)
		}
		if got := b.Cell(11, 1).Style; got != v6Style {
			t.Fatalf("v6 value style = %+v, want %+v", got, v6Style)
		}
		if got := b.Cell(25, 1).Style; got != v6Style {
			t.Fatalf("v6 percent style = %+v, want %+v", got, v6Style)
		}
	})

	t.Run("both zero shows no percent", func(t *testing.T) {
		b := tui.New(28, 2)
		m.kvFamilySplit(b, 0, "0 B/s", 0, 0, familyRateRowKeys, tui.Rate, m.theme.Dim, m.theme.Dim)
		plain := b.String()
		if strings.Contains(plain, "%") {
			t.Fatalf("both zero should show no percent:\n%s", plain)
		}
		if !strings.Contains(plain, "  ipv4    0 B/s") || !strings.Contains(plain, "  ipv6    0 B/s") {
			t.Fatalf("expected zero rows:\n%s", plain)
		}
	})

	t.Run("narrow box drops percent without cutting the number", func(t *testing.T) {
		const mib = 1 << 20
		// 10 (key col) + 10 ("30.5 MiB/s") + 1 (gap) + 3 ("80%") = 24.
		// At width 23 the percent does not fit with a space gap and must drop,
		// leaving both full numbers intact.
		b23 := tui.New(23, 2)
		m.kvFamilySplit(b23, 0, "38.2 MiB/s", 30.5*mib, 7.7*mib, familyRateRowKeys, tui.Rate, v4Style, v6Style)
		plain23 := b23.String()
		if strings.Contains(plain23, "%") {
			t.Fatalf("width 23 should drop percent:\n%s", plain23)
		}
		if !strings.Contains(plain23, "  ipv4    30.5 MiB/s") || !strings.Contains(plain23, "  ipv6     7.7 MiB/s") {
			t.Fatalf("width 23 must keep full numbers intact:\n%s", plain23)
		}

		// At width 24 there is exactly one space of gap, so the percent fits.
		b24 := tui.New(24, 2)
		m.kvFamilySplit(b24, 0, "38.2 MiB/s", 30.5*mib, 7.7*mib, familyRateRowKeys, tui.Rate, v4Style, v6Style)
		lines24 := strings.Split(strings.TrimRight(b24.String(), "\n"), "\n")
		if want := "  ipv4    30.5 MiB/s 80%"; lines24[0] != want {
			t.Fatalf("width 24 row 0 = %q, want %q", lines24[0], want)
		}
		if want := "  ipv6     7.7 MiB/s 20%"; lines24[1] != want {
			t.Fatalf("width 24 row 1 = %q, want %q", lines24[1], want)
		}
	})

	t.Run("mono theme stays plain", func(t *testing.T) {
		mono := newTestModel(tui.MonoTheme(), topProviders(1), clock)
		mv4, mv6 := familyPalette(mono.theme)
		b := tui.New(28, 2)
		mono.kvFamilySplit(b, 0, "38.2 MiB/s", 30.5*(1<<20), 7.7*(1<<20), familyRateRowKeys, tui.Rate, mv4, mv6)
		if got := b.Cell(10, 0).Style; got != (tui.Style{}) {
			t.Fatalf("mono v4 style = %+v, want plain", got)
		}
		if got := b.Cell(25, 1).Style; got != (tui.Style{}) {
			t.Fatalf("mono v6 percent style = %+v, want plain", got)
		}
	})
}

func TestTopNowFamilyHeightBudgetPreservesResourcesAndExtender(t *testing.T) {
	clock := &fakeClock{t: topBase}
	snap, lt := topFlowingWithFamily(t)

	// At 80x24, ipv4/ipv6 rows must drop first so Resources stays visible.
	m24 := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m24.apply(0, snap, nil)
	m24.applyTraffic(0, lt, nil)
	got24, _ := showOnSim(t, m24, 80, 24)
	if strings.Contains(got24, "  ipv4") || strings.Contains(got24, "  ipv6") ||
		strings.Contains(got24, "  live v4") || strings.Contains(got24, "  live v6") {
		t.Fatalf("80x24 should drop ipv4/ipv6 rows:\n%s", got24)
	}
	if !strings.Contains(got24, "╭ Resources") {
		t.Fatalf("80x24 must keep Resources box:\n%s", got24)
	}

	for _, h := range []int{28, 29, 32, 33} {
		m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
		m.apply(0, snap, nil)
		m.applyTraffic(0, lt, nil)
		got, _ := showOnSim(t, m, 120, h)
		if !strings.Contains(got, "╭ Resources") {
			t.Fatalf("height %d lost resources:\n%s", h, got)
		}
	}

	// With an Extender box at a tight height where Now + Resources + Extender
	// just fit, ipv4/ipv6 rows must not push Extender off screen.
	mExt := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	mExt.apply(0, snap, nil)
	mExt.applyTraffic(0, lt, nil)
	mExt.extender = ExtenderReading{
		Source: SourceControlSocket, Known: true, Setting: "on", Running: true, RoleState: "serving",
		LiveClients: 2,
		Served:      ExtenderServed{Last24h: 10, Last7d: 50, Lifetime: 200},
	}
	// Terminal height 31 -> cols[1].H = 28 = nowRows(16) + resRows(6) + extRows(6).
	gotExt, _ := showOnSim(t, mExt, 120, 31)
	if !mExt.showExtender {
		t.Fatalf("extender should stay visible at 120x31:\n%s", gotExt)
	}
	if mExt.showFamilyBytes {
		t.Fatalf("ipv4/ipv6 rows should yield to extender when height is tight (rates=%v bytes=%v)", mExt.showFamilyRates, mExt.showFamilyBytes)
	}
	if !strings.Contains(gotExt, "╭ Extender") {
		t.Fatalf("expected Extender box in output:\n%s", gotExt)
	}

	// At 120x40, Now (with all 4 ipv4/ipv6 pairs), Resources and Extender all fit.
	got40, _ := showOnSim(t, mExt, 120, 40)
	if !mExt.showFamilyRates || !mExt.showExtender {
		t.Fatalf("expected all family rows and extender at 120x40 (rates=%v bytes=%v ext=%v)", mExt.showFamilyRates, mExt.showFamilyBytes, mExt.showExtender)
	}
	if !strings.Contains(got40, "family   v4") {
		t.Fatalf("missing family share:\n%s", got40)
	}

}

func TestTopNowFamilyGoldens(t *testing.T) {
	cases := []struct {
		name string
		w, h int
	}{
		{"top_now_family_120x40", 120, 40},
		{"top_now_family_80x24", 80, 24},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clock := &fakeClock{t: topBase}
			m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
			snap, lt := topFlowingWithFamily(t)
			m.apply(0, snap, nil)
			m.applyTraffic(0, lt, nil)
			got, _ := showOnSim(t, m, c.w, c.h)
			assertGolden(t, c.name, got)
			for i, line := range strings.Split(strings.TrimRight(got, "\n"), "\n") {
				if w := tui.StringWidth(line); w > c.w {
					t.Fatalf("row %d is %d cells in a %d wide screen", i, w, c.w)
				}
			}
		})
	}
}

// Losing the provider forgets the family byte totals, like the live rate window,
// so a split from before the outage never reads as current after a reconnect.
func TestTopNowFamilyBytesClearedWhenProviderLost(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	snap, lt := topFlowingWithFamily(t)
	m.apply(0, snap, nil)
	m.applyTraffic(0, lt, nil)
	if !m.liveFamilyBytes.ok {
		t.Fatal("fixture gave no family byte totals")
	}
	m.lost(clock.t, errSnapshotUnavailable)
	if m.liveFamilyBytes.ok {
		t.Fatalf("family byte totals survived the lost provider: %+v", m.liveFamilyBytes)
	}
}

// The peaks block never takes rows the Extender box needs, the same reservation
// the IPv4 / IPv6 rows keep: an Extender box that fits without peaks stays whole.
func TestTopNowPeaksKeepExtenderReservation(t *testing.T) {
	clock := &fakeClock{t: topBase}
	snap, lt := topFlowingWithFamily(t)
	model := func() *topModel {
		m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
		m.apply(0, snap, nil)
		m.applyTraffic(0, lt, nil)
		m.extender = ExtenderReading{
			Source: SourceControlSocket, Known: true, Setting: "on", Running: true, RoleState: "serving",
			LiveClients: 2,
			Served:      ExtenderServed{Last24h: 10, Last7d: 50, Lifetime: 200},
		}
		m.peaks.billable.live = 1 << 20 // peaks are being watched
		return m
	}
	// Find the shortest screen that shows all family rows and the whole
	// Extender box with no peaks, then check the peaks did not cut into it.
	for h := 30; h <= 50; h++ {
		m := model()
		got, _ := showOnSim(t, m, 120, h)
		if !m.showFamilyRates || !m.showFamilyBytes || !m.showExtender {
			continue
		}
		if !strings.Contains(got, "served") {
			t.Fatalf("height %d: peaks=%v cut the Extender box (no served row):\n%s", h, m.showPeaks, got)
		}
		if h == 50 && !m.showPeaks {
			t.Fatalf("height %d: peaks should fit with room to spare", h)
		}
	}
}

func TestTopNowFamilyRatesFollowLiveWindow(t *testing.T) {
	const kib = 1 << 10
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)

	snap := topFlowing(t)
	snap.Rate.NowBps = 1 * kib
	snap.Traffic.TotalNowBps = 1 * kib
	snap.Traffic.Directions = &SnapshotTrafficDirections{
		Families: &SnapshotTrafficFamilies{
			BillableRx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 1 * kib},
				V6: SnapshotTrafficDirection{NowBps: 0},
			},
			TotalRx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 1 * kib},
				V6: SnapshotTrafficDirection{NowBps: 0},
			},
		},
	}
	m.apply(0, snap, nil)

	// Two live replies 1s apart show an IPv6 burst:
	// billable +5 KiB/s (1 KiB/s IPv4, 4 KiB/s IPv6 -> 20% / 80%),
	// total +10 KiB/s (2 KiB/s IPv4, 8 KiB/s IPv6 -> 20% / 80%).
	m.applyTraffic(0, &LiveTraffic{
		AtUnixNano:        topBase.UnixNano(),
		BillableBytes:     100 * kib,
		TotalBytes:        200 * kib,
		BillableRxBytes:   u64ptr(100 * kib),
		BillableTxBytes:   u64ptr(0),
		TotalRxBytes:      u64ptr(200 * kib),
		TotalTxBytes:      u64ptr(0),
		BillableRxBytesV6: u64ptr(10 * kib),
		BillableTxBytesV6: u64ptr(0),
		TotalRxBytesV6:    u64ptr(20 * kib),
		TotalTxBytesV6:    u64ptr(0),
	}, nil)
	clock.t = topBase.Add(time.Second)
	m.applyTraffic(0, &LiveTraffic{
		AtUnixNano:        clock.t.UnixNano(),
		BillableBytes:     105 * kib,
		TotalBytes:        210 * kib,
		BillableRxBytes:   u64ptr(105 * kib),
		BillableTxBytes:   u64ptr(0),
		TotalRxBytes:      u64ptr(210 * kib),
		TotalTxBytes:      u64ptr(0),
		BillableRxBytesV6: u64ptr(12 * kib),
		BillableTxBytesV6: u64ptr(2 * kib),
		TotalRxBytesV6:    u64ptr(25 * kib),
		TotalTxBytesV6:    u64ptr(3 * kib),
	}, nil)

	got, _ := showOnSim(t, m, 120, 40)
	if !strings.Contains(got, "billable  5.0 KiB/s") {
		t.Fatalf("expected live billable rate 5.0 KiB/s:\n%s", got)
	}
	if !strings.Contains(got, "family   v4 20% v6 80%") {
		t.Fatalf("expected live billable family split 1.0 KiB/s (20%%) / 4.0 KiB/s (80%%):\n%s", got)
	}
	if !strings.Contains(got, "total    10.0 KiB/s") {
		t.Fatalf("expected live total rate 10.0 KiB/s:\n%s", got)
	}
	if !familyRatesEqual(m, 1*kib, 4*kib, 2*kib, 8*kib) {
		t.Fatalf("expected live total family split 2.0 KiB/s (20%%) / 8.0 KiB/s (80%%):\n%s", got)
	}

	// Losing the provider resets the live window including v6 tracking, so the
	// screen falls back to the snapshot rather than keeping pre-outage live rates.
	m.lost(clock.t, errSnapshotUnavailable)
	gotLost, _ := showOnSim(t, m, 120, 40)
	if strings.Contains(gotLost, "4.0 KiB/s") || strings.Contains(gotLost, "8.0 KiB/s") {
		t.Fatalf("live family rates survived lost():\n%s", gotLost)
	}
}

func TestTopNowFamilyRatesRespawnKeepsSameWindow(t *testing.T) {
	const kib = 1 << 10
	mkSnap := func() *NodeSnapshot {
		snap := topFlowing(t)
		snap.Rate.NowBps = 1 * kib
		snap.Traffic.TotalNowBps = 1 * kib
		snap.Traffic.Directions = &SnapshotTrafficDirections{
			Families: &SnapshotTrafficFamilies{
				BillableRx: SnapshotFamilySplit{
					V4: SnapshotTrafficDirection{NowBps: 1 * kib},
					V6: SnapshotTrafficDirection{NowBps: 0},
				},
				TotalRx: SnapshotFamilySplit{
					V4: SnapshotTrafficDirection{NowBps: 1 * kib},
					V6: SnapshotTrafficDirection{NowBps: 0},
				},
			},
		}
		return snap
	}
	mkLT := func(at time.Time, b, tot, b6, t6 uint64) *LiveTraffic {
		return &LiveTraffic{
			AtUnixNano:        at.UnixNano(),
			BillableBytes:     b,
			TotalBytes:        tot,
			BillableRxBytes:   u64ptr(b),
			BillableTxBytes:   u64ptr(0),
			TotalRxBytes:      u64ptr(tot),
			TotalTxBytes:      u64ptr(0),
			BillableRxBytesV6: u64ptr(b6),
			BillableTxBytesV6: u64ptr(0),
			TotalRxBytesV6:    u64ptr(t6),
			TotalTxBytesV6:    u64ptr(0),
		}
	}

	t.Run("parent and v6 drop together", func(t *testing.T) {
		clock := &fakeClock{t: topBase}
		m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
		m.apply(0, mkSnap(), nil)

		m.applyTraffic(0, mkLT(clock.t, 100*kib, 200*kib, 40*kib, 80*kib), nil)
		clock.t = clock.t.Add(time.Second)
		m.applyTraffic(0, mkLT(clock.t, 110*kib, 220*kib, 46*kib, 92*kib), nil)

		// Respawn drops both parent and v6 sums: window restarts, so both parent
		// and family rows fall back to the snapshot until a second post-drop reply.
		clock.t = clock.t.Add(time.Second)
		m.applyTraffic(0, mkLT(clock.t, 10*kib, 20*kib, 2*kib, 4*kib), nil)
		if _, _, ok := m.live.rates(); ok {
			t.Fatal("expected no live parent rate immediately after respawn drop")
		}
		gotDrop, _ := showOnSim(t, m, 120, 40)
		if !strings.Contains(gotDrop, "billable 1.0 KiB/s") || !strings.Contains(gotDrop, "family   v4 100% v6 0%") {
			t.Fatalf("expected snapshot fallback right after respawn:\n%s", gotDrop)
		}

		// Next reply establishes a fresh post-respawn window:
		// billable +8 KiB/s (2 KiB/s v4, 6 KiB/s v6 -> 25% / 75%),
		// total +16 KiB/s (4 KiB/s v4, 12 KiB/s v6 -> 25% / 75%).
		clock.t = clock.t.Add(time.Second)
		m.applyTraffic(0, mkLT(clock.t, 18*kib, 36*kib, 8*kib, 16*kib), nil)
		gotAfter, _ := showOnSim(t, m, 120, 40)
		if !strings.Contains(gotAfter, "billable  8.0 KiB/s") {
			t.Fatalf("expected post-respawn live billable rate 8.0 KiB/s:\n%s", gotAfter)
		}
		if !strings.Contains(gotAfter, "family   v4 25% v6 75%") {
			t.Fatalf("expected post-respawn billable family split 2.0 KiB/s (25%%) / 6.0 KiB/s (75%%):\n%s", gotAfter)
		}
		if !strings.Contains(gotAfter, "total    16.0 KiB/s") {
			t.Fatalf("expected post-respawn live total rate 16.0 KiB/s:\n%s", gotAfter)
		}
		if !familyRatesEqual(m, 2*kib, 6*kib, 4*kib, 12*kib) {
			t.Fatalf("expected post-respawn total family split 4.0 KiB/s (25%%) / 12.0 KiB/s (75%%):\n%s", gotAfter)
		}
	})

	t.Run("v6-only drop resets the shared window", func(t *testing.T) {
		clock := &fakeClock{t: topBase}
		m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
		m.apply(0, mkSnap(), nil)

		m.applyTraffic(0, mkLT(clock.t, 100*kib, 200*kib, 40*kib, 80*kib), nil)
		clock.t = clock.t.Add(time.Second)
		m.applyTraffic(0, mkLT(clock.t, 110*kib, 220*kib, 46*kib, 92*kib), nil)

		// An IPv6-carrying proxy respawns while IPv4 traffic grows enough that
		// parent totals still rise, but the v6 sums drop. Both parent and v6 must
		// restart the window together so they never come from different spans.
		clock.t = clock.t.Add(time.Second)
		m.applyTraffic(0, mkLT(clock.t, 115*kib, 230*kib, 10*kib, 20*kib), nil)
		if _, _, ok := m.live.rates(); ok {
			t.Fatal("parent live rate must reset together with a v6 counter drop")
		}

		clock.t = clock.t.Add(time.Second)
		m.applyTraffic(0, mkLT(clock.t, 123*kib, 246*kib, 16*kib, 32*kib), nil)
		gotAfter, _ := showOnSim(t, m, 120, 40)
		if !strings.Contains(gotAfter, "billable  8.0 KiB/s") {
			t.Fatalf("expected post-drop live billable rate 8.0 KiB/s:\n%s", gotAfter)
		}
		if !strings.Contains(gotAfter, "family   v4 25% v6 75%") {
			t.Fatalf("expected post-drop billable family split 2.0 KiB/s (25%%) / 6.0 KiB/s (75%%):\n%s", gotAfter)
		}
	})
}

func TestTopNowFamilyRatesOlderProviderFallback(t *testing.T) {
	const kib = 1 << 10
	clock := &fakeClock{t: topBase}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)

	snap := topFlowing(t)
	snap.Rate.NowBps = 4 * kib
	snap.Traffic.TotalNowBps = 8 * kib
	snap.Traffic.Directions = &SnapshotTrafficDirections{
		Families: &SnapshotTrafficFamilies{
			BillableRx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 3 * kib},
				V6: SnapshotTrafficDirection{NowBps: 1 * kib},
			},
			TotalRx: SnapshotFamilySplit{
				V4: SnapshotTrafficDirection{NowBps: 6 * kib},
				V6: SnapshotTrafficDirection{NowBps: 2 * kib},
			},
		},
	}
	m.apply(0, snap, nil)

	// Live replies carry no v6 fields (nil pointers), so the family rows must
	// fall back to the snapshot's Families NowBps.
	m.applyTraffic(0, &LiveTraffic{
		AtUnixNano:    topBase.UnixNano(),
		BillableBytes: 100 * kib,
		TotalBytes:    200 * kib,
	}, nil)
	clock.t = topBase.Add(time.Second)
	m.applyTraffic(0, &LiveTraffic{
		AtUnixNano:    clock.t.UnixNano(),
		BillableBytes: 104 * kib,
		TotalBytes:    208 * kib,
	}, nil)

	got, _ := showOnSim(t, m, 120, 40)
	if !strings.Contains(got, "family   v4 75% v6 25%") {
		t.Fatalf("expected snapshot fallback for billable family split 3.0 KiB/s (75%%) / 1.0 KiB/s (25%%):\n%s", got)
	}
	if !familyRatesEqual(m, 3*kib, 1*kib, 6*kib, 2*kib) {
		t.Fatalf("expected snapshot fallback for total family split 6.0 KiB/s (75%%) / 2.0 KiB/s (25%%):\n%s", got)
	}
}

func familyRatesEqual(m *topModel, b4, b6, t4, t6 float64) bool {
	a, b, c, d, ok := m.familyRates()
	return ok && a == b4 && b == b6 && c == t4 && d == t6
}
