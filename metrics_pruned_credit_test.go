package connect

import (
	"encoding/json"
	"os"
	"testing"
)

func TestMetricsCountersPrunedIdentityCatchUp(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	a, b := "203.0.113.101:1080", "203.0.113.102:1080"
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	bw := registerTestProxyWithTraffic(t, 910997, a, 100, 0)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	RegisterProxy(910997, b, b)
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old := file.Proxies[a]
	old.LastSeen = 1
	file.Proxies[a] = old
	blob, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	metricsPersistMu.Lock()
	old = metricsProxyBase[a]
	old.LastSeen = 1
	metricsProxyBase[a] = old
	metricsPersistMu.Unlock()
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err = readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := file.Proxies[a]; ok {
		t.Fatal("old identity was not pruned")
	}
	RegisterProxy(910997, a, a)
	bw.TotalRx.Add(5)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err = readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	entry := file.Proxies[a]
	entry.TotalRx += 7
	file.Proxies[a] = entry
	blob, err = json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	if got := bw.TotalRx.Load(); got != 112 {
		t.Fatalf("rx = %d, want 112", got)
	}
}
