package connect

import "testing"

func TestStatsFindingRekeyEmptyFlush(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	a, b := "finding-a", "finding-b"
	bw := registerTestProxyWithTraffic(t, 919002, a, 10, 0)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	RegisterProxy(919002, b, b)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	bw.TotalRx.Add(5)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Proxies[b].TotalRx; got != 5 {
		t.Fatalf("new identity bytes = %d, want 5", got)
	}
}
