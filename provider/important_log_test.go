package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsImportantLogLine(t *testing.T) {
	important := []string{
		"0625 01:18:34 [profit] earning=no reason=idle clients=0 rate=0 B/s proxies_up=12 serving=0 idle=12",
		"0625 01:19:19 [earn] billable_1m=0 B billable_60m=119 KB active=no",
		"0625 01:20:00 [health] uptime=5m ...",
		"[outage] backend degraded",
		"[pace] ✓ warmup: 12/12 up — done",
		"proxy[437] client_id=019e... connected",
		"instance_id=019e...",
		"[proxy][init] proxy[1] (1.2.3.4:1080) ... Permanently removed after 10 give-ups, will not be retried.",
		"[proxy][authrate] limiter pinned at floor",
		// Capacity-control decisions: rare, high-value, and the only record of
		// why a box ran fewer proxies. They must survive main-log flooding.
		"0926 01:02:03 [proxy][trim] received: cap=2000 (was none); 4127 running, 4127 desired, applying",
		"0926 01:02:03 [proxy][trim] applied: cap=2000: shed 2127 worst-graded running, held 0 additions (pool ~2000)",
		"0926 01:02:03 [proxy][trim] startup: cap=2000, launching 2000 of 4127 desired, holding 2127 worst-graded until the cap is raised",
		"0926 01:02:03 [oomcap] shadow: OOM kill since the last start (peak running 4127): would reduce the automatic start cap none -> 3301 (not enforced; set URNETWORK_OOM_CAP=on to enforce)",
		"0926 01:02:03 ✓ [oomcap] mode set to off via control socket (the automatic cap applies on the next reload)",
		"0926 01:02:03 [proxy][resources] warning: GOMEMLIMIT=400 MiB is below the ~581 MiB this pool ...",
		"0926 01:02:03 [proxy][resources] low memory headroom: 132 MiB available, below 193 MiB (2001 proxies, 77780 goroutines); ...",
		"0926 01:02:03 [proxy][resources] memory headroom recovered: 420 MiB available (2001 proxies, 41000 goroutines)",
		// The process-wide STUN aggregate: the only success signal for STUN and
		// the only record of the ok/fail balance.
		"1005 00:00:00 📡 [stun] ok=12 fail=0 | google: v4=ok v6=ok · meteredca: v4=ok v6=fail",
		// The per-source reason behind "N failed" in the cycle summary.
		"1024 18:00:00 [proxy][url] fetch failed for raw.githubusercontent.com/x/y/socks5.txt: fetch: context deadline exceeded (skipping this cycle)",
	}
	for _, l := range important {
		if !isImportantLogLine(l) {
			t.Errorf("expected important: %q", l)
		}
	}

	noise := []string{
		"  proxy[753] 94.198.218.123:1080 (<no user>/<no password>)",
		"0625 01:18:37 [proxy][init] proxy[7316] (1.2.3.4:1) auth failed (attempt 2/3): proxy unreachable. Will retry in 2.48s",
		"I0625 01:18:47 [net][s]select: proxy[437] (..) success=3 dur=728ms",
		"pool[2048] tag=0 [] r=1/t=1/c=0 = 100% return",
		"0625 01:18:34 [proxy] reloaded: +989 added, -0 removed",
		"0625 01:18:34 [proxy][trim] warn: reload trigger write failed: boom",
		// A bare "[stun]" without the aggregate's emoji is not the aggregate
		// line and must not ride into the important buffer.
		"1005 00:00:01 [stun] unrelated line mentioning stun in prose",
	}
	for _, l := range noise {
		if isImportantLogLine(l) {
			t.Errorf("expected NOT important: %q", l)
		}
	}
}

// importantLogf feeds tlog, whose callers carry the newline in the format, and
// critLog, which adds one. Both must come out with exactly one newline: the
// double newline was the blank line after nearly every entry in events.log.
func TestImportantLogfWritesOneLineWithOneNewline(t *testing.T) {
	home := withTempHome(t)
	old := importantLogHook
	importantLogHook = nil
	t.Cleanup(func() { importantLogHook = old })

	// Both caller shapes: with the tlog newline and without it.
	out := captureTlog(t, func() {
		importantLogf("[test] important with newline\n")
		importantLogf("[test] important without newline")
	})
	if strings.Contains(out, "\n\n") {
		t.Fatalf("the ramlog line gained a blank line, got %q", out)
	}

	b, err := os.ReadFile(filepath.Join(home, ".urnetwork", "events.log"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "\n\n") {
		t.Fatalf("events.log gained a blank line, got %q", string(b))
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	want := []string{"[test] important with newline", "[test] important without newline"}
	if len(lines) != len(want) {
		t.Fatalf("got %d lines, want %d: %q", len(lines), len(want), string(b))
	}
	for i, suffix := range want {
		if !strings.HasPrefix(lines[i], "20") || !strings.HasSuffix(lines[i], " "+suffix) {
			t.Fatalf("line %d = %q, want the timestamp then %q", i, lines[i], suffix)
		}
	}
}
