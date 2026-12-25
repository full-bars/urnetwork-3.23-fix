package main

import (
	"os"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// A damaged counter store is replaced by the next flush, so its totals are gone
// and the series starts over. History must go on from there, not stop until the
// next restart.
func TestUsageHistoryGoesOnAfterADamagedCounterStore(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name    string
		store   string
		written bool
	}{
		{"cut off", `{"version":1,"prox`, true},
		{"no version", `{}`, true},
		// a flush leaves this store alone, so its totals can still come back
		{"newer version", `{"version":999}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir, store := setupUsageHistoryRetentionTest(t)
			if err := os.WriteFile(store, []byte(test.store), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := connect.RestoreMetricsCounters(store); err != nil {
				t.Fatal(err)
			}
			key := "10.9.9.9:1080"
			connect.RegisterProxy(41, key, key)
			connect.RegisterProxyBandwidth(41).TotalRx.Add(1000)
			writeUsageHistoryFeed(t, dir, at)

			_, err := os.Stat(usageHistoryPath(dir))
			if written := err == nil; written != test.written {
				t.Fatalf("history row written = %t, want %t", written, test.written)
			}
			if !test.written {
				return
			}
			if rows := readUsageHistoryTestRows(t, dir); len(rows) != 1 || rows[0].RX != 1000 {
				t.Fatalf("rows = %+v, want one row with rx 1000", rows)
			}
		})
	}
}
