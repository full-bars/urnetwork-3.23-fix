package main

import (
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
)

func TestGovernHealthLine_CarriesTheOperatorFacts(t *testing.T) {
	line := governHealthLine(connect.GovernorStatus{
		Mode: "enforce", Verdict: "degraded", BudgetRate: 8, Waiting: 3100,
		Attempts: 138, Connected: 45, DiedYoung: 42, WouldHold: 18, FlapBackoffs: 77,
	})
	for _, want := range []string{
		"[health][govern]", "mode=enforce", "verdict=degraded", "rate=8.0/s",
		"waiting=3100", "attempts=138", "connected=45", "died_young=42", "flap_backoffs=77",
		"speedtests=", "echoed=",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("missing %q in %q", want, line)
		}
	}
}

func TestGovernHealthLineFormatsEchoedBytes(t *testing.T) {
	s := connect.GovernorStatus{Mode: "enforce", Verdict: "ok", BudgetRate: 200}
	for _, tc := range []struct {
		name   string
		stats  connect.SpeedEchoStats
		want   string
		absent string
	}{
		{"sub-MiB is not truncated to 0 MiB", connect.SpeedEchoStats{Tests: 3, EchoedBytes: 1_000_000}, "speedtests=3 echoed=977 KiB", "echoed=0"},
		{"large total in GiB", connect.SpeedEchoStats{Tests: 2368, EchoedBytes: 3 << 30}, "speedtests=2368 echoed=3.00 GiB", "echoed_MB"},
		{"zero and negative stay zero", connect.SpeedEchoStats{Tests: 0, EchoedBytes: -5}, "echoed=0 B", "echoed_MB"},
	} {
		line := governHealthLineFor(s, tc.stats)
		if !strings.Contains(line, tc.want) {
			t.Errorf("%s: line %q lacks %q", tc.name, line, tc.want)
		}
		if strings.Contains(line, tc.absent) {
			t.Errorf("%s: line %q contains %q", tc.name, line, tc.absent)
		}
	}
}

func TestProviderMetrics_ExposeTheGovernor(t *testing.T) {
	body := providerExtraMetrics()
	for _, want := range []string{
		"urnet_govern_degraded", "urnet_govern_budget_rate", "urnet_govern_waiting",
		"urnet_govern_attempts", "urnet_govern_died_young", "urnet_govern_flap_backoffs_total",
		"urnet_govern_mode",
		"urnet_transfer_send_frames_total", "urnet_transfer_resend_deferred_total",
		"urnet_speedtest_total", "urnet_speedtest_echo_bytes_total",
		// ack yield and the new transfer measurements
		"urnet_transfer_acked_bytes_total", "urnet_transfer_ack_sent_total",
		"urnet_transfer_destination_sent_total", "urnet_transfer_sequence_exits_total",
		"urnet_transfer_retained_bytes", "urnet_transfer_resend_would_defer_total",
		"urnet_transfer_budget_tokens",
		// dead-client release
		"urnet_dead_client_released_total", "urnet_dead_client_would_release_total",
		"urnet_dead_client_reason_total", "urnet_dead_client_silent",
		"urnet_dead_client_fleet_collapsed", "urnet_dead_client_fleet",
		"urnet_dead_client_recovered_silence_seconds", "urnet_dead_client_return_after_release_seconds",
		"urnet_dead_client_released_held_bytes_total",
		// where the proxy socket bytes go
		"urnet_socket_bytes_total", "urnet_connect_attempt_bytes_total",
		"urnet_connect_attempts_total", "urnet_transport_ping_frames_total",
		"urnet_transport_session_lifetime_seconds", "urnet_transport_mass_disconnects_total", "urnet_transport_close_cause_total",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics are missing %s", want)
		}
	}
}

func TestProviderMetricsBillablePackets(t *testing.T) {
	bw := connect.RegisterProxyBandwidth(712345)
	defer connect.UnregisterProxy(712345)
	// The packet totals come from the traffic tracker, which a scrape feeds, so
	// read them through the handler the way a real scrape does. The tracker keeps
	// its totals after a proxy goes away, so a repeated run starts from what the
	// last run added. Read the totals first and check the increase.
	connect.SetExtraMetricsProvider(providerExtraMetrics)
	defer connect.SetExtraMetricsProvider(nil)
	scrape := func() string {
		rec := httptest.NewRecorder()
		connect.PrometheusHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
		return rec.Body.String()
	}
	total := func(body, dir string) int64 {
		prefix := `urnet_billable_packets_total{dir="` + dir + `"} `
		for _, line := range strings.Split(body, "\n") {
			if rest, ok := strings.CutPrefix(line, prefix); ok {
				n, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
				if err != nil {
					t.Fatalf("bad %s total %q: %v", dir, rest, err)
				}
				return n
			}
		}
		return 0
	}
	before := scrape()
	rx0, tx0 := total(before, "rx"), total(before, "tx")
	bw.BillableRxPackets.Store(31)
	bw.BillableTxPackets.Store(47)
	body := scrape()
	for _, want := range []string{"# HELP urnet_billable_packets_total ", "# TYPE urnet_billable_packets_total counter"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q", want)
		}
	}
	if got := total(body, "rx") - rx0; got != 31 {
		t.Fatalf("rx packets rose by %d, want 31", got)
	}
	if got := total(body, "tx") - tx0; got != 47 {
		t.Fatalf("tx packets rose by %d, want 47", got)
	}
}
