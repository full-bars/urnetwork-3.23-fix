package main

import (
	"os"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

const usageHistoryOldFormRow = `{"ts":"2026-12-23T11:00:00Z","rx":1000,"tx":0,"billable_rx":900,"billable_tx":0,"direct_rx":0,"direct_tx":0,"direct_billable_rx":0,"direct_billable_tx":0}` + "\n"

// writeUsageHistoryUpgradeOldRow writes the row the previous build left behind
// before the upgrade, and the counter store with a live proxy and a proxy that
// was removed within the retention window.
func writeUsageHistoryUpgradeOldRow(t *testing.T, dir, store string) {
	t.Helper()
	if err := os.WriteFile(usageHistoryPath(dir), []byte(usageHistoryOldFormRow), 0o600); err != nil {
		t.Fatal(err)
	}
	writeUsageHistoryFeedStore(t, store, map[string]usageHistoryFeedProxy{
		"socks5://live:1": {TotalRx: 1000, BillableRx: 900},
		"socks5://gone:1": {TotalRx: 500000, BillableRx: 400000},
	})
	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	connect.RegisterProxy(1, "live:1", "socks5://live:1")
	connect.RegisterProxyBandwidth(1)
}

// The first row written after the upgrade is a new baseline. The stored bytes
// of a proxy removed before the upgrade are not traffic, so the row keeps the
// old row's totals when no byte moved.
func TestUsageHistoryUpgradeFirstRowCountsNoStoredGoneProxy(t *testing.T) {
	dir, store := setupUsageHistoryRetentionTest(t)
	writeUsageHistoryUpgradeOldRow(t, dir, store)
	writeUsageHistoryFeed(t, dir, time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))

	rows := readUsageHistoryTestRows(t, dir)
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	if rows[1].RX != 1000 || rows[1].TX != 0 || rows[1].BillableRX != 900 || rows[1].BillableTX != 0 {
		t.Fatalf("first row after upgrade = %+v, want rx 1000 billable_rx 900, no traffic", rows[1])
	}
}

// Traffic that happened before the first new row is kept: bytes the old
// process stored after its last row and bytes the new process moved.
func TestUsageHistoryUpgradeFirstRowKeepsTrafficThatHappened(t *testing.T) {
	dir, store := setupUsageHistoryRetentionTest(t)
	if err := os.WriteFile(usageHistoryPath(dir), []byte(usageHistoryOldFormRow), 0o600); err != nil {
		t.Fatal(err)
	}
	writeUsageHistoryFeedStore(t, store, map[string]usageHistoryFeedProxy{
		// The old process flushed 200/150 after its 11:00 row.
		"socks5://live:1": {TotalRx: 1200, BillableRx: 1050},
		"socks5://gone:1": {TotalRx: 500000, BillableRx: 400000},
	})
	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	connect.RegisterProxy(1, "live:1", "socks5://live:1")
	bw := connect.RegisterProxyBandwidth(1)
	// The new process moved 100/80 before the first row.
	bw.TotalRx.Add(100)
	bw.BillableRx.Add(80)
	writeUsageHistoryFeed(t, dir, time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))

	rows := readUsageHistoryTestRows(t, dir)
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	if rows[1].RX != 1300 || rows[1].BillableRX != 1130 {
		t.Fatalf("first row after upgrade = %+v, want rx 1300 billable_rx 1130 (1000/900 old row plus 200/150 stored plus 100/80 new)", rows[1])
	}
}

// Later rows count only new traffic from the baseline, across another restart,
// and never pick up the removed proxy's stored bytes again.
func TestUsageHistoryUpgradeLaterRowsAndRestartCountOnlyNewTraffic(t *testing.T) {
	dir, store := setupUsageHistoryRetentionTest(t)
	writeUsageHistoryUpgradeOldRow(t, dir, store)
	at := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	writeUsageHistoryFeed(t, dir, at)

	bw := connect.RegisterProxyBandwidth(1)
	bw.TotalRx.Add(10)
	bw.BillableRx.Add(5)
	writeUsageHistoryFeed(t, dir, at.Add(time.Hour))

	if err := connect.FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	usageHistoryMu.Lock()
	usageHistoryAccumulator = usageHistoryTracker{}
	usageHistoryLastHour = 0
	usageHistoryMu.Unlock()
	connect.ResetProxyHealthForTesting()
	connect.ResetMetricsPersistForTesting()
	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	connect.RegisterProxy(1, "live:1", "socks5://live:1")
	bw2 := connect.RegisterProxyBandwidth(1)
	if got := bw2.TotalRx.Load(); got != 1010 {
		t.Fatalf("restarted proxy seeded with %d, want 1010", got)
	}
	bw2.TotalRx.Add(20)
	bw2.BillableRx.Add(10)
	writeUsageHistoryFeed(t, dir, at.Add(2*time.Hour))

	rows := readUsageHistoryTestRows(t, dir)
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want 4", len(rows))
	}
	want := []uint64{1000, 1010, 1030}
	for i, rx := range want {
		if rows[i+1].RX != rx {
			t.Fatalf("row %d rx = %d, want %d", i+1, rows[i+1].RX, rx)
		}
	}
	if rows[3].BillableRX != 915 {
		t.Fatalf("last row billable_rx = %d, want 915", rows[3].BillableRX)
	}
}
