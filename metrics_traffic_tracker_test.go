package connect

import (
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestPrometheusTrafficSurvivesProxyRemoval(t *testing.T) {
	const index = 987654321
	bw := RegisterProxyBandwidth(index)
	t.Cleanup(func() { UnregisterProxy(index) })
	bw.BillableRx.Store(120)
	bw.TotalRx.Store(200)
	scrape := func(name string) uint64 {
		w := httptest.NewRecorder()
		PrometheusHandler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		prefix := name + `{direction="in"} `
		for _, line := range strings.Split(w.Body.String(), "\n") {
			if strings.HasPrefix(line, prefix) {
				v, err := strconv.ParseUint(strings.TrimPrefix(line, prefix), 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				return v
			}
		}
		t.Fatalf("missing %s", prefix)
		return 0
	}
	beforeBillable := scrape("urnet_billable_bytes_total")
	beforeBytes := scrape("urnet_bytes_total")
	UnregisterProxy(index)
	if got := scrape("urnet_billable_bytes_total"); got < beforeBillable {
		t.Fatalf("billable counter fell from %d to %d", beforeBillable, got)
	}
	if got := scrape("urnet_bytes_total"); got < beforeBytes {
		t.Fatalf("bytes counter fell from %d to %d", beforeBytes, got)
	}
}

func TestTrafficCounterTrackerChurnAndRestart(t *testing.T) {
	entry := func(bytes, packets uint64) *ProxyBandwidth {
		b := &ProxyBandwidth{}
		b.BillableRx.Store(bytes)
		b.TotalTx.Store(bytes * 2)
		b.BillableRxPackets.Store(packets)
		return b
	}
	var process trafficCounterTracker
	first := process.observe(map[string]*ProxyBandwidth{"a": entry(100, 10), "b": entry(50, 5)})
	second := process.observe(map[string]*ProxyBandwidth{"b": entry(70, 7)})
	if first[0] != 150 || second[0] != 170 || second[3] != 340 || second[4] != 17 {
		t.Fatalf("churn: first %v second %v", first, second)
	}
	third := process.observe(map[string]*ProxyBandwidth{"a": entry(10, 1), "b": entry(70, 7)})
	if third[0] != 180 || third[4] != 18 {
		t.Fatalf("recreated proxy: %v", third)
	}
	var restarted trafficCounterTracker
	afterRestart := restarted.observe(map[string]*ProxyBandwidth{"b": entry(3, 1)})
	if afterRestart[0] != 3 || afterRestart[4] != 1 || afterRestart[0] >= third[0] {
		t.Fatalf("restart should reset process totals: %v", afterRestart)
	}
}

func TestTrafficCounterTrackerExcludesPersistedBytes(t *testing.T) {
	b := &ProxyBandwidth{inheritedBillableRx: 100, inheritedMovedTx: 200}
	b.BillableRx.Store(115)
	b.TotalTx.Store(220)
	var process trafficCounterTracker
	got := process.observe(map[string]*ProxyBandwidth{"a": b})
	if got[0] != 15 || got[3] != 20 {
		t.Fatalf("process traffic includes persisted base: %v", got)
	}
}
