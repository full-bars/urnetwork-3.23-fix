package connect

import (
	"encoding/json"
	"os"
	"testing"
)

func TestStatsFindingCatchUpAfterRekeyImportsForeignBytes(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	bw := registerTestProxyWithTraffic(t, 919010, "finding-a", 10, 0)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	RegisterProxy(919010, "finding-b", "finding-b")
	bw.TotalRx.Add(5)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	value := file.Proxies["finding-b"]
	value.TotalRx = 8
	file.Proxies["finding-b"] = value
	blob, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0600); err != nil {
		t.Fatal(err)
	}
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	if got := bw.TotalRx.Load(); got != 18 {
		t.Fatalf("slot total=%d, want 18", got)
	}
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	if got := bw.TotalRx.Load(); got != 18 {
		t.Fatalf("repeated catch-up=%d, want 18", got)
	}
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err = readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Proxies["finding-b"].TotalRx; got != 8 {
		t.Fatalf("persisted total=%d, want 8", got)
	}

}
