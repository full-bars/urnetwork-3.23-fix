package connect

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestApiRouteNamesAreBounded(t *testing.T) {
	for _, tc := range []struct {
		dialer *clientDialer
		want   string
	}{
		{&clientDialer{description: "normal"}, "normal"},
		{&clientDialer{description: "fragment"}, "fragment"},
		{&clientDialer{description: "reorder"}, "reorder"},
		{&clientDialer{description: "fragment+reorder"}, "fragment_reorder"},
		{&clientDialer{description: "fragment+segment"}, "fragment_segment"},
		{&clientDialer{description: "alt h3"}, "alt_h3"},
		{&clientDialer{description: "alt whodis"}, "alt_whodis"},
		{&clientDialer{description: "dns"}, "dns"},
		{&clientDialer{description: "dnspump"}, "dnspump"},
		{&clientDialer{description: "vless"}, "vless"},
		{&clientDialer{description: "anything host.example 192.0.2.1", extenderConfig: &ExtenderConfig{}}, "extender"},
		{&clientDialer{description: "host.example"}, "other"},
	} {
		if got := apiRouteNames[apiRouteOf(tc.dialer)]; got != tc.want {
			t.Fatalf("dialer %q: route %q, want %q", tc.dialer.description, got, tc.want)
		}
	}
}

func TestApiRouteStatsCountsOutcomesBytesAndLatency(t *testing.T) {
	stats := &apiRouteStats{}
	alt := &clientDialer{description: "alt h3"}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	stats.record(context.Background(), alt, false, nil, 200*time.Millisecond, 10, 100)
	stats.record(context.Background(), alt, false, nil, 400*time.Millisecond, -1, 50)
	stats.record(context.Background(), alt, false, errors.New("dial host.example: refused"), time.Second, 10, 0)
	// a losing race attempt is neither a success nor a failure
	stats.record(canceled, alt, false, context.Canceled, time.Second, 10, 0)
	// proxy egress is a row of its own, never part of direct
	stats.record(context.Background(), &clientDialer{description: "normal"}, true, nil, time.Second, 0, 7)

	rows := stats.snapshot()
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	proxy, altRow := rows[0], rows[1]
	if proxy.Route != "normal" || proxy.Egress != "proxy" || proxy.Ok != 1 || proxy.RxBytes != 7 {
		t.Fatalf("proxy row = %+v", proxy)
	}
	if altRow.Route != "alt_h3" || altRow.Egress != "direct" || altRow.Ok != 2 || altRow.Errors != 1 ||
		altRow.Canceled != 1 || altRow.TxBytes != 10 || altRow.RxBytes != 150 ||
		altRow.LatencySum != 600*time.Millisecond || altRow.AverageLatency() != 300*time.Millisecond {
		t.Fatalf("alt row = %+v", altRow)
	}

	var body strings.Builder
	writeApiRouteMetrics(&body, rows)
	out := body.String()
	for _, want := range []string{
		`urnet_api_route_requests_total{route="alt_h3",egress="direct",outcome="ok"} 2`,
		`urnet_api_route_requests_total{route="alt_h3",egress="direct",outcome="error"} 1`,
		`urnet_api_route_requests_total{route="alt_h3",egress="direct",outcome="canceled"} 1`,
		`urnet_api_route_requests_total{route="normal",egress="proxy",outcome="ok"} 1`,
		`urnet_api_route_payload_bytes_total{route="alt_h3",egress="direct",dir="tx"} 10`,
		`urnet_api_route_payload_bytes_total{route="alt_h3",egress="direct",dir="rx"} 150`,
		`urnet_api_route_latency_seconds_bucket{route="alt_h3",egress="direct",le="0.25"} 1`,
		`urnet_api_route_latency_seconds_bucket{route="alt_h3",egress="direct",le="0.5"} 2`,
		`urnet_api_route_latency_seconds_bucket{route="alt_h3",egress="direct",le="+Inf"} 2`,
		`urnet_api_route_latency_seconds_sum{route="alt_h3",egress="direct"} 0.6`,
		`urnet_api_route_latency_seconds_count{route="alt_h3",egress="direct"} 2`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "host.example") {
		t.Fatalf("a host name reached the metrics:\n%s", out)
	}
	line := apiRouteHealthLine(rows)
	want := "[health][api] normal proxy: ok=1 err=0 avg=1000ms rx=7 tx=0 | alt_h3 direct: ok=2 err=1 avg=300ms rx=150 tx=10"
	if line != want {
		t.Fatalf("health line\n%q\nwant\n%q", line, want)
	}
	if apiRouteHealthLine(nil) != "" {
		t.Fatal("a provider with no api request logged a line")
	}
}

// The strategy reports the requests it sends.
func TestClientStrategyRecordsApiRoutes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "answer")
	}))
	defer server.Close()
	settings := DefaultClientStrategySettings()
	settings.EnableResilient = false
	settings.ExposeServerHostNames = true
	clientStrategy := NewClientStrategy(t.Context(), settings)
	defer clientStrategy.Close()
	count := func() (ok, rx uint64) {
		for _, row := range ApiRouteStats() {
			if row.Route == "normal" && row.Egress == "direct" {
				ok, rx = row.Ok, row.RxBytes
			}
		}
		return
	}
	for name, send := range map[string]func(*http.Request) (*httpResult, error){
		"parallel": clientStrategy.HttpParallel,
		"serial": func(request *http.Request) (*httpResult, error) {
			return clientStrategy.HttpSerial(request, nil)
		},
	} {
		ok, rx := count()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := send(request); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if nextOk, nextRx := count(); nextOk != ok+1 || nextRx != rx+6 {
			t.Fatalf("%s: ok %d -> %d, rx %d -> %d", name, ok, nextOk, rx, nextRx)
		}
	}
}

// A scrape can read the counters while a request is being recorded. The finite
// buckets never pass +Inf and the count, whatever it catches.
func TestApiRouteHistogramStaysMonotonic(t *testing.T) {
	stats := &apiRouteStats{}
	dialer := &clientDialer{description: "normal"}
	check := func(rows []ApiRouteSnapshot) {
		for _, row := range rows {
			previous := uint64(0)
			for _, bucket := range row.buckets {
				if bucket < previous {
					t.Fatalf("buckets %v", row.buckets)
				}
				previous = bucket
			}
			if row.LatencyCount < previous {
				t.Fatalf("buckets %v pass the count %d", row.buckets, row.LatencyCount)
			}
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 200000 {
			stats.record(context.Background(), dialer, false, nil, time.Duration(i%12)*time.Second, 0, 0)
		}
	}()
	count := uint64(0)
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		rows := stats.snapshot()
		check(rows)
		if 0 < len(rows) {
			if rows[0].LatencyCount < count {
				t.Fatalf("the count went back from %d to %d", count, rows[0].LatencyCount)
			}
			count = rows[0].LatencyCount
		}
	}
	if count != 200000 {
		t.Fatalf("count = %d", count)
	}

	// what a scrape between the two halves of a record sees: the bucket
	// counted, the outcome not yet
	stats = &apiRouteStats{}
	stats.record(context.Background(), dialer, false, nil, time.Millisecond, 0, 0)
	stats.routes[apiRouteOf(dialer)][0].buckets[0].Add(1)
	check(stats.snapshot())
	var body strings.Builder
	writeApiRouteMetrics(&body, stats.snapshot())
	for _, want := range []string{`le="+Inf"} 2`, `urnet_api_route_latency_seconds_count{route="normal",egress="direct"} 2`} {
		if !strings.Contains(body.String(), want) {
			t.Fatalf("missing %q in\n%s", want, body.String())
		}
	}
}

// The bytes sent are the declared body length, and the help says so.
func TestApiRouteByteHelpSaysDeclaredLength(t *testing.T) {
	var body strings.Builder
	writeApiRouteMetrics(&body, nil)
	if !strings.Contains(body.String(), "declared request body length") {
		t.Fatalf("help:\n%s", body.String())
	}
}
