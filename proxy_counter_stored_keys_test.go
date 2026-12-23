package connect

import "testing"

func TestProxyCounterStoredKeysFollowsBaseAndPending(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	if keys := ProxyCounterStoredKeys(); len(keys) != 0 {
		t.Fatalf("fresh store has %d stored keys, want 0", len(keys))
	}

	metricsPersistMu.Lock()
	metricsProxyBase["base:1080"] = metricsProxyCounters{TotalRx: 1}
	metricsProxyPending["pending:1080"] = metricsProxyCounters{TotalRx: 2}
	metricsProxyPending["zero:1080"] = metricsProxyCounters{}
	metricsPersistMu.Unlock()

	keys := ProxyCounterStoredKeys()
	if _, ok := keys["base:1080"]; !ok {
		t.Error("base entry missing from stored keys")
	}
	if _, ok := keys["pending:1080"]; !ok {
		t.Error("pending entry missing from stored keys")
	}
	if _, ok := keys["zero:1080"]; ok {
		t.Error("zero pending entry reported as a stored total")
	}
}
