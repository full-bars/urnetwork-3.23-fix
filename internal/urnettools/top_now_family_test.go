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

	got, _ := showOnSim(t, m, 120, 40)
	if !strings.Contains(got, "billed    100.0 GiB") {
		t.Fatalf("expected session billed total 100.0 GiB in output:\n%s", got)
	}
	if !strings.Contains(got, "  v4 / v6 2.0 GiB / 8.0 GiB") {
		t.Fatalf("expected live-baseline billable split 2.0 GiB / 8.0 GiB (not mixed 92.0 GiB):\n%s", got)
	}
	if !strings.Contains(got, "moved     200.0 GiB") {
		t.Fatalf("expected session moved total 200.0 GiB in output:\n%s", got)
	}
	if !strings.Contains(got, "  v4 / v6 5.0 GiB / 15.0 GiB") {
		t.Fatalf("expected live-baseline total split 5.0 GiB / 15.0 GiB (not mixed 185.0 GiB):\n%s", got)
	}
	if strings.Contains(got, "92.0 GiB") || strings.Contains(got, "185.0 GiB") {
		t.Fatalf("mixed-baseline IPv4 figure leaked into output:\n%s", got)
	}
}

func TestTopNowFamilyOlderProviderAndZeroTraffic(t *testing.T) {
	t.Run("older provider draws no v4 / v6 rows", func(t *testing.T) {
		clock := &fakeClock{t: topBase}
		m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
		m.apply(0, topFlowing(t), nil)
		got, _ := showOnSim(t, m, 120, 40)
		if strings.Contains(got, "v4 / v6") {
			t.Fatalf("older provider should not draw v4 / v6 rows:\n%s", got)
		}
	})

	t.Run("zero traffic draws zero v4 / v6 rows when provider supports them", func(t *testing.T) {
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
		if strings.Count(got, "  v4 / v6 0 B/s / 0 B/s") != 2 {
			t.Fatalf("expected two zero rate split rows:\n%s", got)
		}
		if strings.Count(got, "  v4 / v6 0 B / 0 B") != 2 {
			t.Fatalf("expected two zero byte split rows:\n%s", got)
		}
	})
}

func TestTopNowFamilyHeightBudgetPreservesResourcesAndExtender(t *testing.T) {
	clock := &fakeClock{t: topBase}
	snap, lt := topFlowingWithFamily(t)

	// At 80x24, v4 / v6 rows must drop first so Resources stays visible.
	m24 := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m24.apply(0, snap, nil)
	m24.applyTraffic(0, lt, nil)
	got24, _ := showOnSim(t, m24, 80, 24)
	if strings.Contains(got24, "v4 / v6") {
		t.Fatalf("80x24 should drop v4 / v6 rows:\n%s", got24)
	}
	if !strings.Contains(got24, "╭ Resources") {
		t.Fatalf("80x24 must keep Resources box:\n%s", got24)
	}

	// With an Extender box at a tight height where Now + Resources + Extender
	// just fit, v4 / v6 rows must not push Extender off screen.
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
	if mExt.showFamilyRates || mExt.showFamilyBytes {
		t.Fatalf("v4 / v6 rows should yield to extender when height is tight (rates=%v bytes=%v)", mExt.showFamilyRates, mExt.showFamilyBytes)
	}
	if !strings.Contains(gotExt, "╭ Extender") {
		t.Fatalf("expected Extender box in output:\n%s", gotExt)
	}

	// At 120x40, Now (with all 4 v4 / v6 rows), Resources and Extender all fit.
	got40, _ := showOnSim(t, mExt, 120, 40)
	if !mExt.showFamilyRates || !mExt.showFamilyBytes || !mExt.showExtender {
		t.Fatalf("expected all family rows and extender at 120x40 (rates=%v bytes=%v ext=%v)", mExt.showFamilyRates, mExt.showFamilyBytes, mExt.showExtender)
	}
	if strings.Count(got40, "  v4 / v6") != 4 {
		t.Fatalf("expected 4 v4 / v6 rows at 120x40:\n%s", got40)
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
