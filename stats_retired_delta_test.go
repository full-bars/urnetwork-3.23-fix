package connect

import (
	"encoding/json"
	"errors"
	"os"
	"testing"
)

func TestStatsFindingRetiredDeltaAfterForeignWriteAndFailure(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	a, b := "finding-a", "finding-b"
	put := func(n uint64) {
		t.Helper()
		file := metricsCountersFile{Version: metricsCountersVersion, Proxies: map[string]metricsProxyCounters{a: {TotalRx: n, LastSeen: 1 << 62}}}
		blob, err := json.Marshal(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, blob, 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(100)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	bw := registerTestProxyWithTraffic(t, 919004, a, 5, 0)
	_ = bw
	RegisterProxy(919004, b, b)
	put(110)
	write := metricsPersistWrite
	failure := errors.New("injected")
	metricsPersistWrite = func(string, []byte, os.FileMode) error { return failure }
	t.Cleanup(func() { metricsPersistWrite = write })
	if err := FlushMetricsCounters(); !errors.Is(err, failure) {
		t.Fatalf("failed flush: %v", err)
	}
	metricsPersistWrite = write
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Proxies[a].TotalRx; got != 115 {
		t.Fatalf("retired total = %d, want 115", got)
	}
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err = readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Proxies[a].TotalRx; got != 115 {
		t.Fatalf("retry double counted = %d, want 115", got)
	}
}

func TestStatsFindingFoldDeltaAfterForeignWrite(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	key := "finding-fold"
	put := func(n uint64) {
		t.Helper()
		file := metricsCountersFile{Version: metricsCountersVersion, Proxies: map[string]metricsProxyCounters{key: {TotalRx: n, LastSeen: 1 << 62}}}
		blob, err := json.Marshal(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, blob, 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(100)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	registerTestProxyWithTraffic(t, 919006, key, 5, 0)
	UnregisterProxy(919006)
	put(110)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Proxies[key].TotalRx; got != 115 {
		t.Fatalf("fold total = %d, want 115", got)
	}
}

func TestStatsFindingReturnBeforeFlushCountsPendingOnce(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	key := "finding-return"
	registerTestProxyWithTraffic(t, 919015, key, 10, 0)
	UnregisterProxy(919015)
	bw := registerTestProxyWithTraffic(t, 919015, key, 5, 0)
	if got := bw.TotalRx.Load(); got != 15 {
		t.Fatalf("returned live total = %d, want 15", got)
	}
	for i := 0; i < 2; i++ {
		if err := FlushMetricsCounters(); err != nil {
			t.Fatal(err)
		}
		file, err := readMetricsCountersFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := file.Proxies[key].TotalRx; got != 15 {
			t.Fatalf("flush %d = %d, want 15", i, got)
		}
	}
}

func TestStatsFindingReturnPendingCatchUpForeignBytes(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	key := "finding-return-foreign"
	put := func(n uint64) {
		t.Helper()
		file := metricsCountersFile{Version: metricsCountersVersion, Proxies: map[string]metricsProxyCounters{key: {TotalRx: n, LastSeen: 1 << 62}}}
		blob, err := json.Marshal(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, blob, 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(100)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	registerTestProxyWithTraffic(t, 919016, key, 5, 0)
	UnregisterProxy(919016)
	bw := registerTestProxyWithTraffic(t, 919016, key, 0, 0)
	put(103)
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	if got := bw.TotalRx.Load(); got != 108 {
		t.Fatalf("catch-up = %d, want 108", got)
	}
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Proxies[key].TotalRx; got != 108 {
		t.Fatalf("saved = %d, want 108", got)
	}
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	if got := bw.TotalRx.Load(); got != 108 {
		t.Fatalf("repeated catch-up = %d, want 108", got)
	}
}
