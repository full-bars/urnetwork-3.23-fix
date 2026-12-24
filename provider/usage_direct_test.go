package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestWriteUsageHistoryDirect(t *testing.T) {
	// writeUsageHistory writes one row per hour and remembers the hour in a
	// package variable. Clear it so a repeated or shuffled run still writes.
	usageHistoryMu.Lock()
	saved := usageHistoryLastHour
	savedAccumulator := usageHistoryAccumulator
	usageHistoryAccumulator = usageHistoryTracker{}
	usageHistoryLastHour = 0
	usageHistoryMu.Unlock()
	t.Cleanup(func() {
		usageHistoryMu.Lock()
		usageHistoryLastHour = saved
		usageHistoryAccumulator = savedAccumulator
		usageHistoryMu.Unlock()
	})
	connect.ResetMetricsPersistForTesting()
	t.Cleanup(connect.ResetMetricsPersistForTesting)
	dir := t.TempDir()
	if err := connect.RestoreMetricsCounters(filepath.Join(dir, "metrics_counters.json")); err != nil {
		t.Fatal(err)
	}
	writeUsageHistory(dir, map[string]usageHistoryCounters{
		"direct":            {10, 0, 0, 4},
		"proxy[0] (direct)": {20, 0, 0, 5},
		"proxy[1] (proxy)":  {100, 0, 0, 0},
	}, time.Unix(1700000000, 0))
	data, err := os.ReadFile(usageHistoryPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	if err := json.Unmarshal(data, &row); err != nil {
		t.Fatal(err)
	}
	if row["direct_rx"] != float64(30) || row["direct_billable_tx"] != float64(9) || row["direct_tx"] != float64(0) || row["rx"] != float64(130) {
		t.Fatalf("unexpected row: %s", data)
	}
}

func TestWriteUsageHistorySamplesBeforeHourBoundary(t *testing.T) {
	usageHistoryMu.Lock()
	oldHour, oldTracker := usageHistoryLastHour, usageHistoryAccumulator
	usageHistoryLastHour, usageHistoryAccumulator = 0, usageHistoryTracker{}
	usageHistoryMu.Unlock()
	t.Cleanup(func() {
		usageHistoryMu.Lock()
		usageHistoryLastHour, usageHistoryAccumulator = oldHour, oldTracker
		usageHistoryMu.Unlock()
	})
	dir := t.TempDir()
	connect.ResetMetricsPersistForTesting()
	t.Cleanup(connect.ResetMetricsPersistForTesting)
	if err := connect.RestoreMetricsCounters(filepath.Join(dir, "metrics_counters.json")); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1700000400, 0)
	writeUsageHistory(dir, map[string]usageHistoryCounters{"proxy": {100, 0, 0, 0}, "direct": {10, 0, 0, 0}}, at)
	writeUsageHistory(dir, map[string]usageHistoryCounters{"proxy": {150, 0, 0, 0}, "direct": {20, 0, 0, 0}}, at.Add(time.Minute))
	writeUsageHistory(dir, map[string]usageHistoryCounters{"direct": {30, 0, 0, 0}}, at.Add(time.Hour))
	data, err := os.ReadFile(usageHistoryPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("got %d rows", len(lines))
	}
	var row struct {
		RX       uint64 `json:"rx"`
		DirectRX uint64 `json:"direct_rx"`
	}
	if err := json.Unmarshal(lines[1], &row); err != nil {
		t.Fatal(err)
	}
	if row.RX != 180 || row.DirectRX != 30 {
		t.Fatalf("row: %+v", row)
	}
}
