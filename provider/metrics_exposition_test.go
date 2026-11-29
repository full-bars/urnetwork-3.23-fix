package main

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/promtext"
)

// TestProviderMetricsExpositionLints scrapes the handler exactly as a
// provider serves it (connect's families plus providerExtraMetrics) and runs
// the result through the text-format linter. An "info" type, a split family,
// a gauge named _total or a Go-only escape anywhere fails the whole scrape
// in Prometheus, so it fails here.
func TestProviderMetricsExpositionLints(t *testing.T) {
	withTempHome(t)
	connect.SetExtraMetricsProvider(providerExtraMetrics)
	t.Cleanup(func() { connect.SetExtraMetricsProvider(nil) })

	req := httptest.NewRequest("GET", "/metrics", nil)
	w := httptest.NewRecorder()
	connect.PrometheusHandler().ServeHTTP(w, req)
	body := w.Body.String()

	if !strings.Contains(body, "# TYPE urnet_info gauge") {
		t.Fatalf("provider families missing from the scrape")
	}
	for _, err := range promtext.Lint(body) {
		t.Error(err)
	}
}

func TestV6TrafficCounterDoesNotRewindWhenProxyLeaves(t *testing.T) {
	withTempHome(t)
	connect.SetExtraMetricsProvider(providerExtraMetrics)
	t.Cleanup(func() { connect.SetExtraMetricsProvider(nil) })

	// Return the counter's numeric value, so a line that names the family but
	// carries another cell's value cannot pass.
	sample := func() uint64 {
		t.Helper()
		const prefix = `urnet_traffic_v6_bytes_total{kind="total",dir="rx"} `
		req := httptest.NewRequest("GET", "/metrics", nil)
		w := httptest.NewRecorder()
		connect.PrometheusHandler().ServeHTTP(w, req)
		for _, line := range strings.Split(w.Body.String(), "\n") {
			if strings.HasPrefix(line, prefix) {
				value, err := strconv.ParseUint(strings.TrimPrefix(line, prefix), 10, 64)
				if err != nil {
					t.Fatalf("the IPv6 traffic counter is not a number: %q", line)
				}
				return value
			}
		}
		t.Fatal("the IPv6 traffic counter is missing from the scrape")
		return 0
	}

	before := sample()
	const index = 900011
	bw := connect.RegisterProxyBandwidth(index)
	// Clear the fixture even when an assertion exits the test before the
	// explicit unregister below; a second unregister is a no-op.
	t.Cleanup(func() { connect.UnregisterProxy(index) })
	bw.TotalRxV6.Store(777)

	during := sample()
	connect.UnregisterProxy(index)
	after := sample()
	if during != before+777 {
		t.Fatalf("the scrape after the credit reads %d, want %d: the fixture's 777 IPv6 bytes are missing", during, before+777)
	}
	if after != during {
		t.Fatalf("counter rewound on unregister: before %d, after %d", during, after)
	}
}

// The cancellation counter is only usable by a canary if the provider serves
// it: every cell the accessor reports must appear in the scrape, with that
// cell's value behind it.
func TestTlsCancellationMetricsExposed(t *testing.T) {
	withTempHome(t)
	connect.SetExtraMetricsProvider(providerExtraMetrics)
	t.Cleanup(func() { connect.SetExtraMetricsProvider(nil) })

	req := httptest.NewRequest("GET", "/metrics", nil)
	w := httptest.NewRecorder()
	connect.PrometheusHandler().ServeHTTP(w, req)
	body := w.Body.String()

	if !strings.Contains(body, "# TYPE urnet_tls_handshake_cancel_total counter") {
		t.Fatal("cancellation family missing from the scrape")
	}
	cells := connect.GetTlsHandshakeCancellationCounts()
	if len(cells) == 0 {
		t.Fatal("no cancellation cells to expose")
	}
	for _, cell := range cells {
		want := fmt.Sprintf(
			"urnet_tls_handshake_cancel_total{source=%s,role=%s,companion=\"%t\"} %d",
			connect.PrometheusLabelValue(cell.Source),
			connect.PrometheusLabelValue(cell.Role),
			cell.Companion,
			cell.Count,
		)
		// whole lines: a count of 10 must not satisfy a wanted count of 1
		found := false
		for _, line := range strings.Split(body, "\n") {
			if line == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing cell %s", want)
		}
	}
}

// The lifetime counters are undatable without this pair: a fresh store and a
// years-old store export identical counters otherwise.
func TestLifetimeStartMetrics(t *testing.T) {
	withTempHome(t)
	prev := lifetimeStore
	t.Cleanup(func() { lifetimeStore = prev })

	lifetimeStore = loadLifetimeMetrics(filepath.Join(t.TempDir(), "lm.json"))
	lifetimeStore.Add(1, 0, 0, 0, 0, 0, 0)

	body := providerExtraMetrics()
	if !strings.Contains(body, "urnet_lifetime_start_timestamp_seconds ") {
		t.Fatal("lifetime start gauge missing from the scrape")
	}
	if !strings.Contains(body, "urnet_lifetime_start_approximate 0") {
		t.Fatal("an exact start must report approximate=0")
	}
	for _, err := range promtext.Lint(body) {
		t.Error(err)
	}
}

// A legacy store must report the caveat through the scrape too, not just in
// the log line: an exact 0 there would make the counters look datable.
func TestLifetimeStartMetricsApproximate(t *testing.T) {
	withTempHome(t)
	prev := lifetimeStore
	t.Cleanup(func() { lifetimeStore = prev })

	path := filepath.Join(t.TempDir(), "legacy.json")
	if err := os.WriteFile(path, []byte(`{"pqe_opens":3,"saved_at":"2026-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lifetimeStore = loadLifetimeMetrics(path)

	body := providerExtraMetrics()
	if !strings.Contains(body, "urnet_lifetime_start_approximate 1") {
		t.Fatal("a legacy store must export approximate=1")
	}
	for _, err := range promtext.Lint(body) {
		t.Error(err)
	}
}

// TestWriteUDPProxyMetrics verifies the five UDP coverage gauges are emitted
// in the same style as the neighbour proxy gauges. The counts are passed in
// directly so the test is deterministic and needs no running provider.
func TestWriteUDPProxyMetrics(t *testing.T) {
	cov := &SnapshotProxyUDP{OK: 312, NoRelay: 31, Mismatch: 7, Unknown: 2, Unchecked: 1650}
	var b strings.Builder
	writeUDPProxyMetrics(&b, cov)
	got := b.String()

	want := []string{
		"# HELP urnet_proxy_udp_proxies Online proxies by cached UDP check result.\n",
		"# TYPE urnet_proxy_udp_proxies gauge\n",
		`urnet_proxy_udp_proxies{state="ok"} 312` + "\n",
		`urnet_proxy_udp_proxies{state="no_relay"} 31` + "\n",
		`urnet_proxy_udp_proxies{state="mismatch"} 7` + "\n",
		`urnet_proxy_udp_proxies{state="unknown"} 2` + "\n",
		`urnet_proxy_udp_proxies{state="unchecked"} 1650` + "\n",
	}
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("UDP metric %q missing from output:\n%s", w, got)
		}
	}
	for _, err := range promtext.Lint(got) {
		t.Error(err)
	}
}
