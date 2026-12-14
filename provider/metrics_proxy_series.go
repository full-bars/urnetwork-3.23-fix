package main

import (
	"strconv"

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
