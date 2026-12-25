package main

import (
	"os"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// The successor writes the rows from its takeover on. A row of the draining
// parent between them can be lower than the one before it, which the reader
// takes for a reset and counts the whole total again.
func TestDrainingProviderWritesNoUsageHistoryRow(t *testing.T) {
	dir, store := setupUsageHistoryRetentionTest(t)
	t.Cleanup(ResetHotSwapStateForTest)
	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	isHotSwapDraining.Store(true)
	writeUsageHistoryFeed(t, dir, at)
	if _, err := os.Stat(usageHistoryPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("history file error = %v, want no row while draining", err)
	}
	isHotSwapDraining.Store(false)
	writeUsageHistoryFeed(t, dir, at)
	if rows := readUsageHistoryTestRows(t, dir); len(rows) != 1 {
		t.Fatalf("got %d rows after the drain, want 1", len(rows))
	}
}
