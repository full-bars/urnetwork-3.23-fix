package main

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestWriteUsageHistoryDirect(t *testing.T) {
	// writeUsageHistory writes one row per hour and remembers the hour in a
	// package variable. Clear it so a repeated or shuffled run still writes.
	usageHistoryMu.Lock()
	saved := usageHistoryLastHour
	usageHistoryLastHour = 0
	usageHistoryMu.Unlock()
	t.Cleanup(func() {
		usageHistoryMu.Lock()
		usageHistoryLastHour = saved
		usageHistoryMu.Unlock()
	})
	dir := t.TempDir()
	a, b, proxy := &connect.ProxyBandwidth{}, &connect.ProxyBandwidth{}, &connect.ProxyBandwidth{}
	a.TotalRx.Store(10)
	b.TotalRx.Store(20)
	proxy.TotalRx.Store(100)
	a.BillableTx.Store(4)
	b.BillableTx.Store(5)
	writeUsageHistory(dir, connect.ProxyHealthReport{Bandwidth: map[string]*connect.ProxyBandwidth{
		"direct": a, "proxy[0] (direct)": b, "proxy[1] (proxy)": proxy,
	}}, time.Unix(1700000000, 0))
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
