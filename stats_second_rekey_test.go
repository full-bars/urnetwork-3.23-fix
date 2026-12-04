package connect

import "testing"

func TestStatsFindingSecondRekey(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	a, b, c := "finding-a", "finding-b", "finding-c"
	bw := registerTestProxyWithTraffic(t, 919003, a, 10, 0)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	RegisterProxy(919003, b, b)
	bw.TotalRx.Add(5)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	RegisterProxy(919003, c, c)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Proxies[b].TotalRx; got != 5 {
		t.Fatalf("second identity bytes = %d, want 5", got)
	}
}
