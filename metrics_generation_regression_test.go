package connect

import (
	"strconv"
	"testing"
)

func TestMetricsCountersGenerationDoesNotRetainIdleIdentities(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	bw := &ProxyBandwidth{}
	for i := 0; i < 100; i++ {
		rekeyProxyBandwidthLocked(strconv.Itoa(i), strconv.Itoa(i+1), bw)
	}
	if got := len(metricsProxyGeneration); got != 0 {
		t.Fatalf("idle generation entries = %d, want 0", got)
	}
}
