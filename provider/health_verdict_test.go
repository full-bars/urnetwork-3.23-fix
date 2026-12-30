package main

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

const verdictTestConfirm = 65 * time.Minute

func TestProxyHealthVerdictUnchangedWithoutHeld(t *testing.T) {
	long := 2 * verdictTestConfirm
	for _, tc := range []struct {
		name                        string
		uptime                      time.Duration
		up, dead, degraded, serving int
		want                        string
	}{
		{"starting", time.Minute, 3, 0, 0, 0, "❤️ [health] Verdict: starting up — 3 of 3 proxies up so far; failures are not judged until the first 1h5m have passed."},
		{"down", long, 0, 2, 1, 0, "❤️ [health] Verdict: down — none of the 3 proxies is up; nothing can earn."},
		{"healthy", long, 4, 0, 0, 1, "❤️ [health] Verdict: healthy — all 4 proxies up and earning, nothing needs attention."},
		{"idle", long, 4, 0, 0, 0, "❤️ [health] Verdict: healthy but idle — all 4 proxies up, no customer traffic right now."},
		{"attention", long, 8, 1, 1, 0, "❤️ [health] Verdict: needs attention — only 8 of 10 proxies up, 2 down (1 dead, 1 failing)."},
		{"mostly", long, 95, 1, 0, 0, "❤️ [health] Verdict: mostly healthy — 95 of 96 proxies up, 1 down (1 dead, 0 failing); see the lists above."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := proxyHealthVerdict(tc.uptime, verdictTestConfirm, proxyHealthDisplayCounts{up: tc.up, dead: tc.dead, degraded: tc.degraded, serving: tc.serving}, time.Time{})
			if tc.name == "starting" {
				// roundDur is the existing formatter, so compare through it
				tc.want = strings.Replace(tc.want, "1h5m", roundDur(verdictTestConfirm), 1)
			}
			if got != tc.want {
				t.Fatalf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestProxyHealthVerdictCountsHeld(t *testing.T) {
	long := 2 * verdictTestConfirm
	until := time.Date(2026, 12, 15, 14, 5, 0, 0, time.Local)

	// half the pool held, the rest up: the total includes the held slots
	got := proxyHealthVerdict(long, verdictTestConfirm, proxyHealthDisplayCounts{up: 1000, held: 1000, serving: 5}, time.Time{})
	for _, want := range []string{"1000 of 2000 proxies up and earning", "1000 of 2000 on a platform client limit hold (not a proxy fault)"} {
		if !strings.Contains(got, want) {
			t.Errorf("verdict %q lacks %q", got, want)
		}
	}
	if strings.Contains(got, "all 1000 proxies") {
		t.Errorf("a half-held pool must not read as all proxies up: %q", got)
	}

	// everything held: not a proxy outage
	got = proxyHealthVerdict(long, verdictTestConfirm, proxyHealthDisplayCounts{held: 7}, until)
	if !strings.Contains(got, "held — all 7 proxies are on a platform client limit hold (not a proxy fault), the first lifts at 14:05") || strings.Contains(got, "down —") {
		t.Errorf("all held verdict: %q", got)
	}

	// nothing up with some dead and some held
	got = proxyHealthVerdict(long, verdictTestConfirm, proxyHealthDisplayCounts{dead: 2, held: 3}, time.Time{})
	if !strings.HasPrefix(got, "❤️ [health] Verdict: down — none of the 5 proxies is up") || !strings.Contains(got, "3 of 5 on a platform client limit hold (not a proxy fault)") {
		t.Errorf("down with held verdict: %q", got)
	}

	// idle, attention and mostly healthy keep the held note
	for _, tc := range []struct{ up, dead, held, serving int }{{4, 0, 2, 0}, {8, 2, 5, 0}, {95, 1, 4, 0}} {
		got = proxyHealthVerdict(long, verdictTestConfirm, proxyHealthDisplayCounts{up: tc.up, dead: tc.dead, held: tc.held, serving: tc.serving}, time.Time{})
		if !strings.Contains(got, "on a platform client limit hold (not a proxy fault)") {
			t.Errorf("verdict lost the held note: %q", got)
		}
	}

	// starting up
	got = proxyHealthVerdict(time.Minute, verdictTestConfirm, proxyHealthDisplayCounts{up: 1, held: 2}, time.Time{})
	if !strings.Contains(got, "1 of 3 proxies up so far") || !strings.Contains(got, "2 of 3 on a platform client limit hold") {
		t.Errorf("starting verdict: %q", got)
	}
}

func TestEarningReasonHeld(t *testing.T) {
	for _, tc := range []struct {
		name        string
		earning     bool
		up          int
		warmup, dUp bool
		held        int
		want        string
	}{
		{"nothing up and held", false, 0, false, false, 3, "held"},
		{"nothing up and none held", false, 0, false, false, 0, "no_proxies"},
		{"held but proxies up", false, 2, false, false, 3, "idle"},
		{"held but direct up", false, 0, false, true, 3, "idle"},
		{"warmup beats held", false, 0, true, false, 3, "warmup"},
		{"earning beats held", true, 0, false, false, 3, "-"},
	} {
		if got := earningReasonHeld(tc.earning, tc.up, 0, tc.warmup, tc.dUp, tc.held); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestCountHeldHealthSkipsDirect(t *testing.T) {
	health := map[string]connect.ProxyHealthStatus{
		"direct":    {Health: "held"},
		"1.1.1.1:1": {Health: "held"},
		"2.2.2.2:1": {Health: "up"},
		"3.3.3.3:1": {Health: "held"},
	}
	if got := countHeldHealth(health); got != 2 {
		t.Fatalf("held=%d, want 2", got)
	}
}

func TestEarliestHold(t *testing.T) {
	a := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC)
	b := a.Add(-time.Hour)
	if got := earliestHold([]connect.HeldProxy{{Until: a}, {Until: b}}); !got.Equal(b) {
		t.Fatalf("got %v, want %v", got, b)
	}
	if !earliestHold(nil).IsZero() {
		t.Fatal("no holds must give the zero time")
	}
}
