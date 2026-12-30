package main

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestProxiesConnectedNowLine(t *testing.T) {
	cases := []struct {
		name    string
		proxies int
		direct  bool
		want    string
	}{
		{"none connected", 0, false, "❤️ [health] Proxies connected now: 0, no direct"},
		{"proxies with direct", 12, true, "❤️ [health] Proxies connected now: 12, plus direct"},
		{"proxies without direct", 1, false, "❤️ [health] Proxies connected now: 1, no direct"},
		{"direct only", 0, true, "❤️ [health] Proxies connected now: 0, plus direct"},
	}
	for _, tc := range cases {
		if got := proxiesConnectedNowLine(tc.proxies, tc.direct); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestProxyEventLines(t *testing.T) {
	cases := []struct {
		name                                        string
		interval                                    time.Duration
		connections, disconnections                 int
		lifetimeConnections, lifetimeDisconnections int
		wantWindow, wantRestart                     string
	}{
		{
			"default interval", 5 * time.Minute, 2, 1, 42, 7,
			"❤️ [health] Last 5 minutes: 2 proxy connections, 1 disconnection",
			"❤️ [health] Since restart: 42 proxy connections, 7 disconnections",
		},
		{
			"one minute singular", time.Minute, 1, 1, 1, 1,
			"❤️ [health] Last 1 minute: 1 proxy connection, 1 disconnection",
			"❤️ [health] Since restart: 1 proxy connection, 1 disconnection",
		},
		{
			"zero counts plural", 10 * time.Minute, 0, 0, 0, 0,
			"❤️ [health] Last 10 minutes: 0 proxy connections, 0 disconnections",
			"❤️ [health] Since restart: 0 proxy connections, 0 disconnections",
		},
	}
	for _, tc := range cases {
		windowLine, restartLine := proxyEventLines(tc.interval, tc.connections, tc.disconnections, tc.lifetimeConnections, tc.lifetimeDisconnections)
		if windowLine != tc.wantWindow {
			t.Errorf("%s: window line = %q, want %q", tc.name, windowLine, tc.wantWindow)
		}
		if restartLine != tc.wantRestart {
			t.Errorf("%s: restart line = %q, want %q", tc.name, restartLine, tc.wantRestart)
		}
	}
}

func TestTrafficServingNowLine(t *testing.T) {
	cases := []struct {
		name    string
		proxies int
		direct  bool
		want    string
	}{
		{"idle direct not mentioned", 3, false, "📈 [traffic] Proxies serving a client now: 3"},
		{"direct with client", 3, true, "📈 [traffic] Proxies serving a client now: 3, plus direct"},
		{"zero proxies direct with client", 0, true, "📈 [traffic] Proxies serving a client now: 0, plus direct"},
	}
	for _, tc := range cases {
		if got := trafficServingNowLine(tc.proxies, tc.direct); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestDirectServing(t *testing.T) {
	idleDirect := &connect.ProxyBandwidth{}
	busyDirect := &connect.ProxyBandwidth{}
	busyDirect.Clients.Store(1)
	busyProxy := &connect.ProxyBandwidth{}
	busyProxy.Clients.Store(2)
	cases := []struct {
		name string
		bw   map[string]*connect.ProxyBandwidth
		want bool
	}{
		{"no bandwidth", map[string]*connect.ProxyBandwidth{}, false},
		{"busy proxy only", map[string]*connect.ProxyBandwidth{"proxy[1] (1.2.3.4:1080)": busyProxy}, false},
		{"idle direct and busy proxy", map[string]*connect.ProxyBandwidth{"proxy[0] (direct)": idleDirect, "proxy[1] (1.2.3.4:1080)": busyProxy}, false},
		{"busy direct display key", map[string]*connect.ProxyBandwidth{"proxy[0] (direct)": busyDirect}, true},
		{"busy direct bare key", map[string]*connect.ProxyBandwidth{"direct": busyDirect}, true},
	}
	for _, tc := range cases {
		if got := directServing(tc.bw); got != tc.want {
			t.Errorf("%s: directServing = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestHealthSummaryLineOmitsProxyCount(t *testing.T) {
	line := healthSummaryLine("15m0s", "auto", 80, 255, 2156, 998, 0)
	want := "❤️ [health] uptime=15m0s profile=auto heap=80MiB sys=255MiB goroutines=2156 connections=998"
	if line != want {
		t.Fatalf("health summary = %q, want %q", line, want)
	}
	if strings.Contains(line, "proxies=") {
		t.Fatalf("health summary still carries proxies=: %q", line)
	}
	withDNS := healthSummaryLine("15m0s", "auto", 80, 255, 2156, 998, 3)
	if !strings.HasSuffix(withDNS, " dns_failures=3") {
		t.Fatalf("health summary dns suffix = %q", withDNS)
	}
}

func TestProxyHealthSummaryLineOmitsTransitionCounters(t *testing.T) {
	counts := proxyHealthDisplayCounts{
		up: 9, dead: 1, degraded: 2, held: 3,
	}
	line := formatProxyHealthSummaryLine(counts, "2026-12-28 10:00 PST")
	want := "❤️ [health][proxies] up=9 dead=1 degraded=2 held=3 connecting=0 parked=0 login_failing=0 (since-start 2026-12-28 10:00 PST)"
	if line != want {
		t.Fatalf("proxy health summary = %q, want %q", line, want)
	}
	for _, field := range []string{"recovered=", "lost=", "lifetime_recovered=", "lifetime_lost="} {
		if strings.Contains(line, field) {
			t.Fatalf("proxy health summary still carries %s: %q", field, line)
		}
	}
}

func TestTrafficTotalLineOmitsActiveProxies(t *testing.T) {
	line := formatTrafficTotalLine("1.0 KB/s", "2.0 KB/s", 3, "1.0 GiB", "yes", "5.0 KB/s", "6.0 KB/s")
	want := "📈 [traffic] total rx=1.0 KB/s tx=2.0 KB/s clients=3 billable_today=1.0 GiB earning=yes peak_rx=5.0 KB/s peak_tx=6.0 KB/s"
	if line != want {
		t.Fatalf("traffic total = %q, want %q", line, want)
	}
	if strings.Contains(line, "active_proxies") {
		t.Fatalf("traffic total still carries active_proxies: %q", line)
	}
}

func TestDirectDownLineKeepsTheReason(t *testing.T) {
	proxy := `proxy[1] (192.0.2.1:1080) [auth:2]`
	direct := `proxy[0] (direct) [timeout:3, last_err:"dial timeout"]`
	want := "❤️ [health] Direct connection is down: " + direct
	if got := directDownLine(connect.ProxyHealthReport{Dead: []string{direct, proxy}}); got != want {
		t.Fatalf("dead direct = %q, want %q", got, want)
	}
	if got := directDownLine(connect.ProxyHealthReport{Degraded: []string{proxy, direct}}); got != want {
		t.Fatalf("degraded direct = %q, want %q", got, want)
	}
	if got := directDownLine(connect.ProxyHealthReport{Up: 1, Dead: []string{proxy}}); got != "" {
		t.Fatalf("direct up = %q, want no line", got)
	}
}

func TestExtenderClauseWithoutProxyVerdict(t *testing.T) {
	clause := "Extender not listed: tcp 443 blocked for 20m."
	for _, tc := range []struct{ verdict, clause, want string }{
		{"", "", ""},
		{"", clause, "❤️ [health] " + clause},
		{"v.", clause, "v. " + clause},
		{"v.", "", "v."},
	} {
		if got := withExtenderClause(tc.verdict, tc.clause); got != tc.want {
			t.Errorf("withExtenderClause(%q, %q) = %q, want %q", tc.verdict, tc.clause, got, tc.want)
		}
	}
}
