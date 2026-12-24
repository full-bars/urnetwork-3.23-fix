package main

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

type usageHistoryFeedProxy struct {
	TotalRx    uint64 `json:"total_rx"`
	TotalTx    uint64 `json:"total_tx"`
	BillableRx uint64 `json:"billable_rx"`
	BillableTx uint64 `json:"billable_tx"`
	LastSeen   int64  `json:"last_seen_unix"`
}

// writeUsageHistoryFeedStore writes a counters store with the given per-identity
// totals, as a previous process would have flushed it.
func writeUsageHistoryFeedStore(t *testing.T, path string, proxies map[string]usageHistoryFeedProxy) {
	t.Helper()
	now := time.Now().Unix()
	for key, p := range proxies {
		p.LastSeen = now
		proxies[key] = p
	}
	file := struct {
		Version int                              `json:"version"`
		SavedAt time.Time                        `json:"saved_at"`
		Proxies map[string]usageHistoryFeedProxy `json:"proxies"`
	}{
		Version: 1,
		SavedAt: time.Now().UTC(),
		Proxies: proxies,
	}
	blob, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeUsageHistoryFeed takes one health heartbeat snapshot and writes its
// usage history row.
func writeUsageHistoryFeed(t *testing.T, dir string, at time.Time) {
	t.Helper()
	writeUsageHistory(dir, usageHistoryEntries(connect.ProxyUsageByKey()), at)
}

// A removed proxy that returns under a new display ID keeps its same identity.
// Its seeded total must not be added to history a second time.
func TestUsageHistoryReturningProxyUnderNewDisplayIDIsNotCountedAgain(t *testing.T) {
	dir, store := setupUsageHistoryRetentionTest(t)
	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	key := "10.9.9.9:1080"
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	connect.RegisterProxy(41, key, key)
	bw := connect.RegisterProxyBandwidth(41)
	bw.TotalRx.Add(1000)
	writeUsageHistoryFeed(t, dir, at)

	connect.UnregisterProxy(41)
	connect.RegisterProxy(42, key, key)
	bw2 := connect.RegisterProxyBandwidth(42)
	if got := bw2.TotalRx.Load(); got != 1000 {
		t.Fatalf("returning proxy was seeded with %d, want 1000", got)
	}
	bw2.TotalRx.Add(20)
	writeUsageHistoryFeed(t, dir, at.Add(time.Hour))

	rows := readUsageHistoryTestRows(t, dir)
	want := []uint64{1000, 1020}
	if len(rows) != len(want) {
		t.Fatalf("got %d rows, want %d", len(rows), len(want))
	}
	for i, row := range rows {
		if row.RX != want[i] {
			t.Fatalf("row %d rx = %d, want %d", i, row.RX, want[i])
		}
	}
}

// The first row after a restart carries the saved totals even before any proxy
// registers, so staggered registration never drops the cumulative rows.
func TestUsageHistoryRestartFirstRowCarriesSavedTotals(t *testing.T) {
	dir, store := setupUsageHistoryRetentionTest(t)
	writeUsageHistoryFeedStore(t, store, map[string]usageHistoryFeedProxy{
		"10.9.9.1:1080": {TotalRx: 1000, BillableRx: 800},
		"10.9.9.2:1080": {TotalRx: 2000, BillableRx: 1600},
		"direct":        {TotalRx: 500, BillableRx: 400},
	})
	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	// Heartbeat after restart before any proxy slot has registered.
	writeUsageHistoryFeed(t, dir, at)

	keyA := "10.9.9.1:1080"
	connect.RegisterProxy(1, keyA, keyA)
	bw := connect.RegisterProxyBandwidth(1)
	if got := bw.TotalRx.Load(); got != 1000 {
		t.Fatalf("restarted proxy was seeded with %d, want 1000", got)
	}
	bw.TotalRx.Add(100)
	writeUsageHistoryFeed(t, dir, at.Add(time.Hour))

	rows := readUsageHistoryTestRows(t, dir)
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	if rows[0].RX != 3500 || rows[0].BillableRX != 2800 || rows[0].DirectRX != 500 || rows[0].DirectBillableRX != 400 {
		t.Fatalf("first row = %+v, want rx 3500 billable 2800 direct 500/400", rows[0])
	}
	if rows[1].RX != 3600 || rows[1].DirectRX != 500 {
		t.Fatalf("second row = %+v, want rx 3600 direct 500", rows[1])
	}
}

// Bytes a proxy moved after the previous heartbeat stay in history when the
// proxy leaves before the next one.
func TestUsageHistoryKeepsBytesOfADepartedProxy(t *testing.T) {
	dir, store := setupUsageHistoryRetentionTest(t)
	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	key := "10.9.9.3:1080"
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	connect.RegisterProxy(7, key, key)
	bw := connect.RegisterProxyBandwidth(7)
	bw.TotalRx.Add(1000)
	writeUsageHistoryFeed(t, dir, at)

	bw.TotalRx.Add(200)
	connect.UnregisterProxy(7)
	writeUsageHistoryFeed(t, dir, at.Add(time.Hour))

	rows := readUsageHistoryTestRows(t, dir)
	if len(rows) != 2 || rows[0].RX != 1000 || rows[1].RX != 1200 {
		t.Fatalf("rows = %+v, want rx 1000 then 1200", rows)
	}
}

// No history row is written until the saved totals are known, and a HotSwap
// candidate writes none before it has restored.
func TestUsageHistoryWritesNoRowBeforeRestore(t *testing.T) {
	dir, store := setupUsageHistoryRetentionTest(t)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	writeUsageHistoryFeed(t, dir, at)
	if _, err := os.Stat(usageHistoryPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("usage history was written before restore: %v", err)
	}

	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	writeUsageHistoryFeed(t, dir, at.Add(time.Hour))
	if rows := readUsageHistoryTestRows(t, dir); len(rows) != 1 {
		t.Fatalf("got %d rows after restore, want 1", len(rows))
	}
}

// Rekeying a slot to a new identity must not credit the old identity's bytes
// to the new one.
func TestUsageHistoryRekeyDoesNotCountOldIdentityAgain(t *testing.T) {
	dir, store := setupUsageHistoryRetentionTest(t)
	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	keyA := "10.9.9.6:1080"
	keyB := "10.9.9.7:1080"
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	connect.RegisterProxy(1, keyA, keyA)
	bw := connect.RegisterProxyBandwidth(1)
	bw.TotalRx.Add(100)
	writeUsageHistoryFeed(t, dir, at)

	connect.RegisterProxy(1, keyB, keyB)
	bw.TotalRx.Add(50)
	writeUsageHistoryFeed(t, dir, at.Add(time.Hour))

	rows := readUsageHistoryTestRows(t, dir)
	if len(rows) != 2 || rows[0].RX != 100 || rows[1].RX != 150 {
		t.Fatalf("rows = %+v, want rx 100 then 150", rows)
	}
}

// Growth another writer stored between flushes is credited to the saved part
// once before this process adds its own bytes.
func TestUsageHistoryCreditsSavedGrowthOnFlush(t *testing.T) {
	dir, store := setupUsageHistoryRetentionTest(t)
	key := "10.9.9.8:1080"
	writeUsageHistoryFeedStore(t, store, map[string]usageHistoryFeedProxy{
		key: {TotalRx: 1000},
	})
	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	// Another process stored more bytes after this one restored.
	writeUsageHistoryFeedStore(t, store, map[string]usageHistoryFeedProxy{
		key: {TotalRx: 1200},
	})
	if err := connect.FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}

	connect.RegisterProxy(1, key, key)
	bw := connect.RegisterProxyBandwidth(1)
	if got := bw.TotalRx.Load(); got != 1200 {
		t.Fatalf("proxy was seeded with %d, want 1200", got)
	}
	bw.TotalRx.Add(100)
	writeUsageHistoryFeed(t, dir, at)

	rows := readUsageHistoryTestRows(t, dir)
	if len(rows) != 1 || rows[0].RX != 1300 {
		t.Fatalf("rows = %+v, want one row rx 1300", rows)
	}
}

// A draining HotSwap parent's bytes are credited after take-over so the child's
// first row includes them once, even for identities it has not registered yet.
func TestUsageHistoryCreditsDrainingParentBytes(t *testing.T) {
	dir, store := setupUsageHistoryRetentionTest(t)
	keyA := "10.9.9.4:1080"
	keyB := "10.9.9.5:1080"
	writeUsageHistoryFeedStore(t, store, map[string]usageHistoryFeedProxy{
		keyA: {TotalRx: 1000},
		keyB: {TotalRx: 500},
	})
	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	metricsHandoffPending.Store(true)
	t.Cleanup(func() { metricsHandoffPending.Store(false) })
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	connect.RegisterProxy(1, keyA, keyA)
	bw := connect.RegisterProxyBandwidth(1)
	bw.TotalRx.Add(100)
	writeUsageHistoryFeed(t, dir, at)
	if _, err := os.Stat(usageHistoryPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("HotSwap candidate wrote history before take-over: %v", err)
	}

	// The parent flushes its final bytes and yields.
	writeUsageHistoryFeedStore(t, store, map[string]usageHistoryFeedProxy{
		keyA: {TotalRx: 1200},
		keyB: {TotalRx: 600},
	})
	if err := connect.CatchUpMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	metricsHandoffPending.Store(false)
	writeUsageHistoryFeed(t, dir, at.Add(time.Hour))

	rows := readUsageHistoryTestRows(t, dir)
	if len(rows) != 1 || rows[0].RX != 1900 {
		t.Fatalf("rows = %+v, want one row rx 1900", rows)
	}
}
