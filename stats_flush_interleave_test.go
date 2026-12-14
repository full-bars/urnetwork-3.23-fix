package connect

import (
	"encoding/json"
	"os"
	"testing"
)

func TestStatsFindingRekeyDuringFlush(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	a, b := "finding-a", "finding-b"
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	bw := registerTestProxyWithTraffic(t, 919005, a, 10, 0)
	write := metricsPersistWrite
	metricsPersistWrite = func(path string, data []byte, mode os.FileMode) error {
		bw.TotalRx.Add(5)
		RegisterProxy(919005, b, b)
		metricsPersistWrite = write
		return write(path, data, mode)
	}
	t.Cleanup(func() { metricsPersistWrite = write })
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if x, y := file.Proxies[a].TotalRx, file.Proxies[b].TotalRx; x != 15 || y != 0 {
		t.Fatalf("totals A=%d B=%d, want 15 and 0", x, y)
	}
}

func TestStatsFindingFoldDuringFlush(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	bw := registerTestProxyWithTraffic(t, 919007, "finding-fold", 10, 0)
	write := metricsPersistWrite
	metricsPersistWrite = func(path string, data []byte, mode os.FileMode) error {
		bw.TotalRx.Add(5)
		UnregisterProxy(919007)
		metricsPersistWrite = write
		return write(path, data, mode)
	}
	t.Cleanup(func() { metricsPersistWrite = write })
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Proxies["finding-fold"].TotalRx; got != 15 {
		t.Fatalf("fold total = %d, want 15", got)
	}
}

func TestStatsFindingSeedDuringFlush(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	key := "finding-seed"
	seed := metricsCountersFile{Version: metricsCountersVersion, Proxies: map[string]metricsProxyCounters{key: {TotalRx: 100, LastSeen: 1 << 62}}}
	blob, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0600); err != nil {
		t.Fatal(err)
	}
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	registerTestProxyWithTraffic(t, 919008, "finding-other", 5, 0)
	write := metricsPersistWrite
	metricsPersistWrite = func(path string, data []byte, mode os.FileMode) error {
		registerTestProxyWithTraffic(t, 919009, key, 5, 0)
		metricsPersistWrite = write
		return write(path, data, mode)
	}
	t.Cleanup(func() { metricsPersistWrite = write })
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Proxies[key].TotalRx; got != 105 {
		t.Fatalf("seed total = %d, want 105", got)
	}
}
