package main

import (
	"strconv"
	"time"

	"github.com/urnetwork/connect"
)

// metricsProxySeriesLimit is the number of proxies that get their own per-proxy
// series in /metrics. It reads the control setting at every scrape, so
// `urnet-tools set metrics-proxy-series <n|all>` applies at the next scrape. An
// unset or invalid value gives the default. A negative result means every proxy.
func metricsProxySeriesLimit() int {
	v, ok := globalControlState.get("metrics_proxy_series")
	if !ok || v == "" {
		return connect.DefaultProxySeriesLimit
	}
	if v == "all" {
		return -1
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return connect.DefaultProxySeriesLimit
	}
	return n
}

// metricsCacheDefaultSeconds is the TTL when the operator has not set one. A
// variable so the package tests, which scrape twice and expect fresh numbers,
// can start with the cache off.
var metricsCacheDefaultSeconds = connect.DefaultMetricsCacheSeconds

// metricsCacheTTL is how long a rendered scrape is reused. It reads the control
// setting at every scrape, so `urnet-tools set metrics-cache-seconds <n>` applies
// at the next one. Zero turns the cache off. An unset or invalid value gives the
// default.
func metricsCacheTTL() time.Duration {
	v, ok := globalControlState.get("metrics_cache_seconds")
	if !ok || v == "" {
		return time.Duration(metricsCacheDefaultSeconds) * time.Second
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > 3600 {
		return time.Duration(metricsCacheDefaultSeconds) * time.Second
	}
	return time.Duration(n) * time.Second
}
