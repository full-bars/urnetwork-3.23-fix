package main

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// The verdict never says that all proxies are up while some are connecting or
// parked, and those count in the total.
func TestProxyHealthVerdictCountsConnectingAndParked(t *testing.T) {
	long := 2 * verdictTestConfirm
	for _, tc := range []struct {
		name                                  string
		up, dead, connecting, parked, serving int
		want                                  string
	}{
		{"most parked", 100, 0, 0, 400, 1, "❤️ [health] Verdict: reconnecting — only 100 of 500 proxies up, 400 waiting to reconnect."},
		{"most connecting", 100, 0, 400, 0, 1, "❤️ [health] Verdict: reconnecting — only 100 of 500 proxies up, 400 connecting."},
		{"few connecting", 499, 0, 1, 0, 1, "❤️ [health] Verdict: mostly healthy — 499 of 500 proxies up, 1 connecting."},
		{"none up yet", 0, 0, 3, 2, 0, "❤️ [health] Verdict: reconnecting — none of the 5 proxies is up yet, 3 connecting, 2 waiting to reconnect; nothing can earn until one is."},
		{"attention", 80, 20, 5, 0, 0, "❤️ [health] Verdict: needs attention — only 80 of 105 proxies up, 20 down (20 dead, 0 failing). 5 connecting."},
		{"small down, many waiting", 92, 8, 400, 0, 0, "❤️ [health] Verdict: reconnecting — only 92 of 500 proxies up, 400 connecting, 8 down."},
		{"down", 0, 2, 1, 0, 0, "❤️ [health] Verdict: down — none of the 3 proxies is up; nothing can earn. 1 connecting."},
	} {
		got := proxyHealthVerdict(long, verdictTestConfirm, proxyHealthDisplayCounts{
			up: tc.up, dead: tc.dead, connecting: tc.connecting, parked: tc.parked, serving: tc.serving,
		}, time.Time{})
		if got != tc.want {
			t.Errorf("%s:\ngot  %q\nwant %q", tc.name, got, tc.want)
		}
		if strings.Contains(got, "all ") {
			t.Errorf("%s: claims all proxies: %q", tc.name, got)
		}
	}
	got := proxyHealthVerdict(time.Minute, verdictTestConfirm, proxyHealthDisplayCounts{up: 1, connecting: 4}, time.Time{})
	if !strings.Contains(got, "1 of 5 proxies up so far") || !strings.HasSuffix(got, " 4 connecting.") {
		t.Errorf("starting verdict: %q", got)
	}
}

func TestProxyHealthDisplayCountsConnectingAndParked(t *testing.T) {
	report := connect.ProxyHealthReport{
		Up:         1,
		Connecting: []string{"proxy[0] (direct)", "proxy[2] (p2)", "proxy[3] (p3)"},
		Parked:     []string{"proxy[4] (p4)"},
	}
	c := proxyDisplayCounts(report, map[string]connect.ProxyHealthStatus{"p1": {Health: "up"}})
	if c.connecting != 2 || c.parked != 1 {
		t.Fatalf("connecting %d parked %d, want 2/1", c.connecting, c.parked)
	}
	line := formatProxyHealthSummaryLine(c, "x")
	want := "❤️ [health][proxies] up=1 dead=0 degraded=0 held=0 connecting=2 parked=1 login_failing=0 (since-start x)"
	if line != want {
		t.Fatalf("summary = %q, want %q", line, want)
	}
}

// A proxy the trim cap holds back is not waiting to reconnect: it was never
// meant to run. The bundle names the hold and leaves it out of the pool.
func TestDiagVerdictNamesTrimHeldSeparately(t *testing.T) {
	line := diagVerdictLine(diagStats{
		ProxiesKnown: true, ProxyCount: 1000, Uptime: 2 * diagConfirmDelay,
		ProxyUp: 100, ProxyTrimHeld: 900,
	}, time.Now())
	want := "healthy but idle — all 100 proxies up, no customer traffic right now. 900 more are held back by the trim cap."
	if line != want {
		t.Fatalf("diag verdict = %q, want %q", line, want)
	}
}

func TestDiagVerdictCountsConnecting(t *testing.T) {
	line := diagVerdictLine(diagStats{
		ProxiesKnown: true, ProxyCount: 10, Uptime: 2 * diagConfirmDelay,
		ProxyUp: 5, ProxyConnecting: 5,
	}, time.Now())
	if strings.Contains(line, "all ") || !strings.Contains(line, "5 of 10 proxies up") {
		t.Fatalf("diag verdict = %q", line)
	}
}

// One client proves one proxy is serving. The verdict says how many are, and
// never that all of them earn.
func TestProxyHealthVerdictSaysHowManyServe(t *testing.T) {
	long := 2 * verdictTestConfirm
	for _, tc := range []struct {
		counts proxyHealthDisplayCounts
		want   string
	}{
		{proxyHealthDisplayCounts{up: 500, serving: 1}, "❤️ [health] Verdict: healthy — all 500 proxies up, 1 serving a client now."},
		{proxyHealthDisplayCounts{up: 500, serving: proxiesServingUnknown}, "❤️ [health] Verdict: healthy — all 500 proxies up, clients connected now."},
		{proxyHealthDisplayCounts{up: 4, held: 2, serving: 3}, "❤️ [health] Verdict: healthy — 4 of 6 proxies up, 3 serving a client now, 2 of 6 on a platform client limit hold (not a proxy fault)."},
	} {
		if got := proxyHealthVerdict(long, verdictTestConfirm, tc.counts, time.Time{}); got != tc.want {
			t.Errorf("got  %q\nwant %q", got, tc.want)
		}
	}
}

func TestDiagVerdictDoesNotInventAServingCount(t *testing.T) {
	line := diagVerdictLine(diagStats{
		ProxiesKnown: true, ProxyCount: 5, Uptime: 2 * diagConfirmDelay, ProxyUp: 5, Clients: 9,
	}, time.Now())
	if line != "healthy — all 5 proxies up, clients connected now." {
		t.Fatalf("diag verdict = %q", line)
	}
}
