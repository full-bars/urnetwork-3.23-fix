package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

type usageHistoryTestRow struct {
	TS               time.Time `json:"ts"`
	RX               uint64    `json:"rx"`
	TX               uint64    `json:"tx"`
	BillableRX       uint64    `json:"billable_rx"`
	BillableTX       uint64    `json:"billable_tx"`
	DirectRX         uint64    `json:"direct_rx"`
	DirectTX         uint64    `json:"direct_tx"`
	DirectBillableRX uint64    `json:"direct_billable_rx"`
	DirectBillableTX uint64    `json:"direct_billable_tx"`
}

func setupUsageHistoryRetentionTest(t *testing.T) (dir, storePath string) {
	t.Helper()
	usageHistoryMu.Lock()
	savedHour, savedAccumulator := usageHistoryLastHour, usageHistoryAccumulator
	usageHistoryAccumulator = usageHistoryTracker{}
	usageHistoryLastHour = 0
	usageHistoryMu.Unlock()
	t.Cleanup(func() {
		usageHistoryMu.Lock()
		usageHistoryLastHour, usageHistoryAccumulator = savedHour, savedAccumulator
		usageHistoryMu.Unlock()
	})
	connect.ResetProxyHealthForTesting()
	connect.ResetMetricsPersistForTesting()
	t.Cleanup(func() {
		connect.ResetProxyHealthForTesting()
		connect.ResetMetricsPersistForTesting()
	})
	dir = t.TempDir()
	storePath = filepath.Join(dir, "metrics_counters.json")
	return dir, storePath
}

func writeUsageHistoryTestStore(t *testing.T, path, key string, rx, billableRx uint64, lastSeen time.Time) {
	t.Helper()
	blob := fmt.Sprintf(`{"version":1,"saved_at":%q,"proxies":{%q:{"total_rx":%d,"total_tx":0,"billable_rx":%d,"billable_tx":0,"last_seen_unix":%d}}}`,
		time.Now().UTC().Format(time.RFC3339), key, rx, billableRx, lastSeen.Unix())
	if err := os.WriteFile(path, []byte(blob), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readUsageHistoryTestRows(t *testing.T, dir string) []usageHistoryTestRow {
	t.Helper()
	f, err := os.Open(usageHistoryPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var rows []usageHistoryTestRow
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var row usageHistoryTestRow
		if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestUsageHistoryRetainsBaselineWhileStoredTotalExists(t *testing.T) {
	dir, store := setupUsageHistoryRetentionTest(t)
	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	key := "10.9.9.9:1080"
	connect.RegisterProxy(41, key, key)
	bw := connect.RegisterProxyBandwidth(41)
	bw.TotalRx.Add(1000)
	bw.BillableRx.Add(800)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	writeUsageHistory(dir, connect.ProxyHealthHeartbeat(false), at)

	bw.TotalRx.Add(50)
	writeUsageHistory(dir, connect.ProxyHealthHeartbeat(false), at.Add(time.Hour))

	connect.UnregisterProxy(41)
	writeUsageHistory(dir, connect.ProxyHealthHeartbeat(false), at.Add(2*time.Hour))

	connect.RegisterProxy(41, key, key)
	bw2 := connect.RegisterProxyBandwidth(41)
	if bw2.TotalRx.Load() != 1050 {
		t.Fatalf("returning proxy was seeded with %d, want 1050", bw2.TotalRx.Load())
	}
	bw2.TotalRx.Add(20)
	writeUsageHistory(dir, connect.ProxyHealthHeartbeat(false), at.Add(3*time.Hour))
	connect.UnregisterProxy(41)

	rows := readUsageHistoryTestRows(t, dir)
	want := []uint64{1000, 1050, 1050, 1070}
	if len(rows) != len(want) {
		t.Fatalf("got %d rows, want %d", len(rows), len(want))
	}
	for i, row := range rows {
		if row.RX != want[i] {
			t.Fatalf("row %d rx = %d, want %d", i, row.RX, want[i])
		}
	}
}

func TestUsageHistoryReturnAfterStoredTotalExpires(t *testing.T) {
	dir, store := setupUsageHistoryRetentionTest(t)
	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	key := "10.9.9.9:1080"
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	connect.RegisterProxy(41, key, key)
	bw := connect.RegisterProxyBandwidth(41)
	bw.TotalRx.Add(1000)
	bw.BillableRx.Add(800)
	writeUsageHistory(dir, connect.ProxyHealthHeartbeat(false), at)

	connect.UnregisterProxy(41)
	writeUsageHistory(dir, connect.ProxyHealthHeartbeat(false), at.Add(time.Hour))

	// Age the stored total past its retention and let the store prune it while
	// the proxy is absent, as a month-long absence would.
	writeUsageHistoryTestStore(t, store, key, 1000, 800, time.Now().Add(-31*24*time.Hour))
	connect.ResetMetricsPersistForTesting()
	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	if err := connect.FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	if _, ok := connect.ProxyCounterStoredKeys()[key]; ok {
		t.Fatal("stored total was not pruned after the retention window")
	}

	connect.RegisterProxy(41, key, key)
	bw2 := connect.RegisterProxyBandwidth(41)
	if bw2.TotalRx.Load() != 0 {
		t.Fatalf("expired stored total was seeded: rx = %d", bw2.TotalRx.Load())
	}
	bw2.TotalRx.Add(1500)
	bw2.BillableRx.Add(1200)
	writeUsageHistory(dir, connect.ProxyHealthHeartbeat(false), at.Add(2*time.Hour))
	connect.UnregisterProxy(41)

	rows := readUsageHistoryTestRows(t, dir)
	if len(rows) != 3 || rows[0].RX != 1000 || rows[1].RX != 1000 || rows[2].RX != 2500 {
		t.Fatalf("rows after expiry: %+v, want rx 1000, 1000, 2500", rows)
	}
	if rows[2].BillableRX != 2000 {
		t.Fatalf("row billable rx = %d, want 2000", rows[2].BillableRX)
	}
}

func TestUsageHistoryRestartKeepsStoredTotalContinuity(t *testing.T) {
	dir, store := setupUsageHistoryRetentionTest(t)
	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	key := "10.9.9.9:1080"
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	connect.RegisterProxy(51, key, key)
	bw := connect.RegisterProxyBandwidth(51)
	bw.TotalRx.Add(1000)
	bw.BillableRx.Add(800)
	writeUsageHistory(dir, connect.ProxyHealthHeartbeat(false), at)
	if err := connect.FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}

	// Simulate a process restart: tracker and hour state reset, the stored
	// total survives on disk and seeds the returning proxy in the new process.
	usageHistoryMu.Lock()
	usageHistoryAccumulator = usageHistoryTracker{}
	usageHistoryLastHour = 0
	usageHistoryMu.Unlock()
	connect.ResetProxyHealthForTesting()
	connect.ResetMetricsPersistForTesting()
	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	connect.RegisterProxy(51, key, key)
	bw2 := connect.RegisterProxyBandwidth(51)
	if bw2.TotalRx.Load() != 1000 {
		t.Fatalf("restarted proxy was seeded with %d, want 1000", bw2.TotalRx.Load())
	}
	bw2.TotalRx.Add(100)
	writeUsageHistory(dir, connect.ProxyHealthHeartbeat(false), at.Add(time.Hour))
	connect.UnregisterProxy(51)

	rows := readUsageHistoryTestRows(t, dir)
	want := []uint64{1000, 1100}
	if len(rows) != len(want) {
		t.Fatalf("got %d rows, want %d", len(rows), len(want))
	}
	for i, row := range rows {
		if row.RX != want[i] {
			t.Fatalf("row %d rx = %d, want %d", i, row.RX, want[i])
		}
	}
}
