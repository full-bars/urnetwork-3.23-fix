package main

import (
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestMetricsProxySeriesLimitSetting(t *testing.T) {
	t.Cleanup(func() { _ = globalControlState.clear("metrics_proxy_series") })
	_ = globalControlState.clear("metrics_proxy_series")
	if got := metricsProxySeriesLimit(); got != connect.DefaultProxySeriesLimit {
		t.Fatalf("unset limit = %d, want the default %d", got, connect.DefaultProxySeriesLimit)
	}
	for value, want := range map[string]int{"all": -1, "0": 0, "50": 50, "1000": 1000} {
		if err := globalControlState.set("metrics_proxy_series", value); err != nil {
			t.Fatalf("set %q: %v", value, err)
		}
		if got := metricsProxySeriesLimit(); got != want {
			t.Errorf("limit for %q = %d, want %d", value, got, want)
		}
	}
	for _, bad := range []string{"-3", "many", "1.5"} {
		if err := validateControlValue("metrics_proxy_series", bad); err == nil {
			t.Errorf("value %q was accepted, want an error", bad)
		}
	}
	for _, good := range []string{"all", "0", "200"} {
		if err := validateControlValue("metrics_proxy_series", good); err != nil {
			t.Errorf("value %q was refused: %v", good, err)
		}
	}
}

// The package tests scrape twice and expect fresh numbers, so they start with the
// cache off. TestMetricsCacheTTLSetting restores the production default.
func init() { metricsCacheDefaultSeconds = 0 }

func TestMetricsCacheTTLSetting(t *testing.T) {
	t.Cleanup(func() { _ = globalControlState.clear("metrics_cache_seconds") })
	_ = globalControlState.clear("metrics_cache_seconds")
	saved := metricsCacheDefaultSeconds
	metricsCacheDefaultSeconds = connect.DefaultMetricsCacheSeconds
	t.Cleanup(func() { metricsCacheDefaultSeconds = saved })
	if got := metricsCacheTTL(); got != connect.DefaultMetricsCacheSeconds*time.Second {
		t.Fatalf("unset TTL = %v", got)
	}
	for value, want := range map[string]time.Duration{"0": 0, "30": 30 * time.Second} {
		if err := globalControlState.set("metrics_cache_seconds", value); err != nil {
			t.Fatal(err)
		}
		if got := metricsCacheTTL(); got != want {
			t.Errorf("TTL for %q = %v, want %v", value, got, want)
		}
	}
	for _, bad := range []string{"-1", "9999", "soon"} {
		if err := validateControlValue("metrics_cache_seconds", bad); err == nil {
			t.Errorf("value %q was accepted", bad)
		}
	}
}
