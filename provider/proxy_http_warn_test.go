package main

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestClassifyProxyLineScheme(t *testing.T) {
	cases := []struct {
		name     string
		line     string
		wantKind proxyLineSchemeKind
		wantLine bool
	}{
		{"blank", "   ", proxyLineSchemeNone, false},
		{"hash comment", "# http://1.2.3.4:8080", proxyLineSchemeNone, false},
		{"slash comment", "// http://1.2.3.4:8080", proxyLineSchemeNone, false},
		{"http url", "http://user:pass@1.2.3.4:8080", proxyLineSchemeHTTP, true},
		{"https url", "HTTPS://user:pass@1.2.3.4:8443", proxyLineSchemeHTTP, true},
		{"http csv", "http,1.2.3.4:8080,user,pass", proxyLineSchemeHTTP, true},
		{"socks5 url", "socks5://user:pass@1.2.3.4:1080", proxyLineSchemeSocks, true},
		{"socks5h url", "socks5h://user:pass@1.2.3.4:1080", proxyLineSchemeSocks, true},
		{"socks4 url", "socks4://1.2.3.4:1080", proxyLineSchemeSocks, true},
		{"bare host port user pass", "1.2.3.4:1080:user:pass", proxyLineSchemeNone, true},
		{"bare ipv6", "[2001:db8::1]:1080:user:pass", proxyLineSchemeNone, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotKind, gotLine := classifyProxyLineScheme(tc.line)
			if gotKind != tc.wantKind || gotLine != tc.wantLine {
				t.Fatalf("classifyProxyLineScheme(%q) = (%v, %v), want (%v, %v)", tc.line, gotKind, gotLine, tc.wantKind, tc.wantLine)
			}
		})
	}
}

func TestFormatHTTPProxyConfigProblemBlock_NoHostOrCreds(t *testing.T) {
	lines := []string{
		"# comment",
		"http://secretuser:secretpass@198.51.100.10:8080",
		"198.51.100.11:1080:u:p",
		"https://otheruser:otherpass@198.51.100.12:8443",
	}
	summary := scanProxyLinesForHTTP(lines, true)
	if summary.TotalLines != 3 || summary.HTTPCount != 2 {
		t.Fatalf("summary = %+v, want TotalLines=3 HTTPCount=2", summary)
	}
	if len(summary.LineNumbers) != 2 || summary.LineNumbers[0] != 2 || summary.LineNumbers[1] != 4 {
		t.Fatalf("LineNumbers = %v, want [2 4]", summary.LineNumbers)
	}
	block := formatHTTPProxyConfigProblemBlock(summary)
	for _, want := range []string{
		"==== PROXY CONFIG PROBLEM ====",
		"2 of 3 proxy lines start with http:// or https://. URnetwork providers only support SOCKS5 proxies.",
		"HTTP proxies cannot carry provider traffic.",
		"Your provider will earn nothing through these proxies.",
		"Affected line numbers: 2, 4",
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("block missing %q:\n%s", want, block)
		}
	}
	for _, forbidden := range []string{"secretuser", "secretpass", "otheruser", "otherpass", "198.51.100.10", "198.51.100.12"} {
		if strings.Contains(block, forbidden) {
			t.Fatalf("block leaked %q:\n%s", forbidden, block)
		}
	}
}

func TestHTTPProxyTracker_ReplyRateLimitAndAllProxies(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	tracker := newHTTPProxyTracker(func() time.Time { return now })
	tracker.SetTotalProxies(2)

	lines := tracker.RecordOutcome(1, "k1", "198.51.100.1:8080", connect.ProxyDialStageGreetingHTTP)
	if len(lines) != 1 || !strings.Contains(lines[0], "proxy 1 (198.51.100.1:8080) answered a SOCKS5 handshake with an HTTP reply: this is an HTTP proxy, SOCKS5 is required") {
		t.Fatalf("first reply lines = %#v", lines)
	}

	// Second proxy within 10 minutes: per-proxy reply line is rate-limited,
	// but all-proxies line fires immediately.
	now = now.Add(time.Minute)
	lines = tracker.RecordOutcome(2, "k2", "198.51.100.2:8080", connect.ProxyDialStageGreetingHTTP)
	if len(lines) != 1 || lines[0] != "every proxy looks like an HTTP proxy" {
		t.Fatalf("second reply lines = %#v, want [every proxy looks like an HTTP proxy]", lines)
	}

	// Still within 10 minutes: neither line repeats.
	now = now.Add(5 * time.Minute)
	lines = tracker.RecordOutcome(1, "k1", "198.51.100.1:8080", connect.ProxyDialStageGreetingHTTP)
	if len(lines) != 0 {
		t.Fatalf("within rate limit got %#v, want empty", lines)
	}

	// After 10 minutes: both rate-limited lines may fire again.
	now = now.Add(10 * time.Minute)
	lines = tracker.RecordOutcome(1, "k1", "198.51.100.1:8080", connect.ProxyDialStageGreetingHTTP)
	if len(lines) != 2 {
		t.Fatalf("after 10m got %#v, want 2 lines", lines)
	}
}

func TestHTTPProxyTracker_SilentGreetingThresholdAndReminder(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	tracker := newHTTPProxyTracker(func() time.Time { return now })
	tracker.SetTotalProxies(4)

	// 1 silent, 1 socks5 -> 50% (below 80% and below 3)
	if lines := tracker.RecordOutcome(1, "k1", "198.51.100.1:8080", connect.ProxyDialStageGreetingSilent); len(lines) != 0 {
		t.Fatalf("unexpected lines after 1 silent: %#v", lines)
	}
	if lines := tracker.RecordOutcome(2, "k2", "198.51.100.2:8080", connect.ProxyDialStageGreetingSilent); len(lines) != 0 {
		t.Fatalf("unexpected lines after 2 silent: %#v", lines)
	}

	// 3rd silent -> 3/3 (100% >= 80% and >= 3): emits the startup block once.
	lines := tracker.RecordOutcome(3, "k3", "198.51.100.3:8080", connect.ProxyDialStageGreetingSilent)
	if len(lines) != 1 {
		t.Fatalf("expected 1 silent block, got %#v", lines)
	}
	if !strings.Contains(lines[0], "==== PROXY CONFIG PROBLEM ====") ||
		!strings.Contains(lines[0], "most of your proxies accepted the connection and then stayed silent. This is what an HTTP proxy does when it receives a SOCKS5 handshake. URnetwork providers only support SOCKS5 proxies.") {
		t.Fatalf("unexpected silent block:\n%s", lines[0])
	}
	if strings.Contains(lines[0], "198.51.100.") {
		t.Fatalf("silent block must not contain proxy addresses:\n%s", lines[0])
	}

	// 4th silent within 10 minutes: no repeat.
	now = now.Add(2 * time.Minute)
	if lines := tracker.RecordOutcome(4, "k4", "198.51.100.4:8080", connect.ProxyDialStageGreetingSilent); len(lines) != 0 {
		t.Fatalf("expected no repeat within 10m, got %#v", lines)
	}

	// After 10 minutes: emits reminder line (not the full block).
	now = now.Add(10 * time.Minute)
	lines = tracker.RecordOutcome(4, "k4", "198.51.100.4:8080", connect.ProxyDialStageGreetingSilent)
	if len(lines) != 1 || !strings.Contains(lines[0], "reminder: 4 of 4 proxies accepted the connection and stayed silent") {
		t.Fatalf("expected 10m reminder, got %#v", lines)
	}
}
