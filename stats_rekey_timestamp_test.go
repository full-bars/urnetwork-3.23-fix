package connect

import "testing"

func TestStatsFindingRekeyBeforeFirstFlush(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	a, b := "finding-a", "finding-b"
	registerTestProxyWithTraffic(t, 919001, a, 10, 0)
	RegisterProxy(919001, b, b)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Proxies[a].TotalRx; got != 10 {
		t.Fatalf("retired bytes = %d, want 10", got)
	}
}
