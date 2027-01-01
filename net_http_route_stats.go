package connect

// Counts of the api requests each route carried. A route is a kind of client
// dialer: the plain TLS dial, the resilient variants, the alt routes,
// extenders and so on. The label set is fixed, so no host, address or token
// can become a series. Recording is a few atomic adds and never blocks a
// request.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"
)

var apiRouteNames = [...]string{
	"normal",
	"fragment",
	"reorder",
	"fragment_reorder",
	"fragment_segment",
	"alt_h3",
	"alt_whodis",
	"extender",
	"vless",
	"dns",
	"dnspump",
	"other",
}

var apiRouteEgressNames = [...]string{"direct", "proxy"}

// upper bounds of the latency buckets; a slower answer only counts in +Inf
var apiRouteLatencyBuckets = [...]time.Duration{
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
	time.Second,
	2500 * time.Millisecond,
	5 * time.Second,
	10 * time.Second,
}

func apiRouteOf(dialer *clientDialer) int {
	name := "other"
	switch {
	case dialer.extenderConfig != nil:
		name = "extender"
	case dialer.vlessConfig != nil:
		name = "vless"
	default:
		name = strings.NewReplacer(" ", "_", "+", "_").Replace(dialer.description)
	}
	for i, route := range apiRouteNames {
		if route == name {
			return i
		}
	}
	return len(apiRouteNames) - 1
}

type apiRouteCounters struct {
	ok       atomic.Uint64
	errors   atomic.Uint64
	canceled atomic.Uint64
	txBytes  atomic.Uint64
	rxBytes  atomic.Uint64

	latencyNanos atomic.Uint64
	buckets      [len(apiRouteLatencyBuckets) + 1]atomic.Uint64
}

type apiRouteStats struct {
	routes [len(apiRouteNames)][len(apiRouteEgressNames)]apiRouteCounters
}

var globalApiRouteStats apiRouteStats

// record counts one attempt of one request on a dialer. An answer of any
// status is the route working. An attempt this side cancelled, such as the
// loser of a race, is neither a success nor a failure.
func (self *apiRouteStats) record(
	ctx context.Context,
	dialer *clientDialer,
	proxied bool,
	err error,
	duration time.Duration,
	txByteCount int64,
	rxByteCount int,
) {
	if dialer.refusedUnchecked(err) {
		return
	}
	egress := 0
	if proxied {
		egress = 1
	}
	counters := &self.routes[apiRouteOf(dialer)][egress]
	switch {
	case err == nil:
		counters.ok.Add(1)
		counters.txBytes.Add(uint64(max(0, txByteCount)))
		counters.rxBytes.Add(uint64(max(0, rxByteCount)))
		counters.latencyNanos.Add(uint64(max(0, duration)))
		// the last bucket takes what is over every bound
		bucket := len(apiRouteLatencyBuckets)
		for i, bound := range apiRouteLatencyBuckets {
			if duration <= bound {
				bucket = i
				break
			}
		}
		counters.buckets[bucket].Add(1)
	case errors.Is(ctx.Err(), context.Canceled):
		counters.canceled.Add(1)
	default:
		counters.errors.Add(1)
	}
}

// ApiRouteSnapshot is what one route carried since the process started. Bytes
// are of answered requests, not wire bytes: TxBytes is the declared request
// body length, which counts nothing for an unknown length and all of it for a
// body the server stopped early, and RxBytes the response body read.
// Latency is from the start of an attempt to the end of its answer.
type ApiRouteSnapshot struct {
	Route      string        `json:"route"`
	Egress     string        `json:"egress"`
	Ok         uint64        `json:"ok"`
	Errors     uint64        `json:"errors"`
	Canceled   uint64        `json:"canceled"`
	TxBytes    uint64        `json:"tx_bytes"`
	RxBytes    uint64        `json:"rx_bytes"`
	LatencySum time.Duration `json:"latency_sum_nanos"`
	// the answers in the latency buckets, which is Ok outside a scrape that
	// fell inside a record
	LatencyCount uint64 `json:"-"`
	// answers at or under each bound of apiRouteLatencyBuckets, cumulative
	buckets [len(apiRouteLatencyBuckets)]uint64
}

// AverageLatency is the mean over answered requests, or 0 with none.
func (self ApiRouteSnapshot) AverageLatency() time.Duration {
	if self.Ok == 0 {
		return 0
	}
	return self.LatencySum / time.Duration(self.Ok)
}

// the routes that have seen an attempt, in a fixed order
func (self *apiRouteStats) snapshot() []ApiRouteSnapshot {
	rows := []ApiRouteSnapshot{}
	for route := range self.routes {
		for egress := range self.routes[route] {
			counters := &self.routes[route][egress]
			row := ApiRouteSnapshot{
				Route:      apiRouteNames[route],
				Egress:     apiRouteEgressNames[egress],
				Ok:         counters.ok.Load(),
				Errors:     counters.errors.Load(),
				Canceled:   counters.canceled.Load(),
				TxBytes:    counters.txBytes.Load(),
				RxBytes:    counters.rxBytes.Load(),
				LatencySum: time.Duration(counters.latencyNanos.Load()),
			}
			if row.Ok == 0 && row.Errors == 0 && row.Canceled == 0 {
				continue
			}
			total := uint64(0)
			// the count comes from the same loads as the buckets, so a
			// record between them cannot put a bucket over it
			for i := range counters.buckets {
				total += counters.buckets[i].Load()
				if i < len(row.buckets) {
					row.buckets[i] = total
				}
			}
			row.LatencyCount = total
			rows = append(rows, row)
		}
	}
	return rows
}

// ApiRouteStats is the process's api requests by route and egress.
func ApiRouteStats() []ApiRouteSnapshot {
	return globalApiRouteStats.snapshot()
}

// ApiRouteHealthLine is the health heartbeat's line about the api routes, or ""
// before the first attempt. Totals are since the process started.
func ApiRouteHealthLine() string {
	return apiRouteHealthLine(ApiRouteStats())
}

func apiRouteHealthLine(rows []ApiRouteSnapshot) string {
	if len(rows) == 0 {
		return ""
	}
	parts := make([]string, 0, len(rows))
	for _, row := range rows {
		parts = append(parts, fmt.Sprintf("%s %s: ok=%d err=%d avg=%dms rx=%d tx=%d",
			row.Route, row.Egress, row.Ok, row.Errors, row.AverageLatency().Milliseconds(), row.RxBytes, row.TxBytes))
	}
	return "[health][api] " + strings.Join(parts, " | ")
}

// Each family is one block with its header written out literally, for the
// dashboard lint that scans the source for "# TYPE urnet_..." lines.
func writeApiRouteMetrics(w io.Writer, rows []ApiRouteSnapshot) {
	io.WriteString(w, "# HELP urnet_api_route_requests_total Platform API attempts by route, egress and outcome.\n"+
		"# TYPE urnet_api_route_requests_total counter\n")
	for _, row := range rows {
		for _, outcome := range []struct {
			name  string
			value uint64
		}{{"ok", row.Ok}, {"error", row.Errors}, {"canceled", row.Canceled}} {
			fmt.Fprintf(w, "urnet_api_route_requests_total{route=\"%s\",egress=\"%s\",outcome=\"%s\"} %d\n",
				row.Route, row.Egress, outcome.name, outcome.value)
		}
	}
	io.WriteString(w, "# HELP urnet_api_route_payload_bytes_total Bytes of answered platform API requests: tx is the declared request body length, rx the response body read.\n"+
		"# TYPE urnet_api_route_payload_bytes_total counter\n")
	for _, row := range rows {
		fmt.Fprintf(w, "urnet_api_route_payload_bytes_total{route=\"%s\",egress=\"%s\",dir=\"tx\"} %d\n", row.Route, row.Egress, row.TxBytes)
		fmt.Fprintf(w, "urnet_api_route_payload_bytes_total{route=\"%s\",egress=\"%s\",dir=\"rx\"} %d\n", row.Route, row.Egress, row.RxBytes)
	}
	io.WriteString(w, "# HELP urnet_api_route_latency_seconds Time to the full answer of answered platform API requests.\n"+
		"# TYPE urnet_api_route_latency_seconds histogram\n")
	for _, row := range rows {
		labels := fmt.Sprintf("route=\"%s\",egress=\"%s\"", row.Route, row.Egress)
		for i, bound := range apiRouteLatencyBuckets {
			fmt.Fprintf(w, "urnet_api_route_latency_seconds_bucket{%s,le=\"%g\"} %d\n", labels, bound.Seconds(), row.buckets[i])
		}
		fmt.Fprintf(w, "urnet_api_route_latency_seconds_bucket{%s,le=\"+Inf\"} %d\n", labels, row.LatencyCount)
		fmt.Fprintf(w, "urnet_api_route_latency_seconds_sum{%s} %g\n", labels, row.LatencySum.Seconds())
		fmt.Fprintf(w, "urnet_api_route_latency_seconds_count{%s} %d\n", labels, row.LatencyCount)
	}
}
