package urnettools

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var updateGolden = flag.Bool("update", false, "rewrite golden files")

func assertGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden")
	if *updateGolden {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -update to create): %v", err)
	}
	if !sameGolden(got, want) {
		t.Fatalf("%s mismatch\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

// sameGolden compares rendered output with a golden file. CRLF pairs in the
// file are treated as LF: a Windows checkout with core.autocrlf rewrites the
// file, and that is not a difference in what the program renders.
func sameGolden(got string, want []byte) bool {
	return got == strings.ReplaceAll(string(want), "\r\n", "\n")
}

func TestRenderLiveBlockFlowing(t *testing.T) {
	s := loadSnapshotFixture(t, "node_snapshot_v1.json")
	assertGolden(t, "live_flowing", renderLiveBlock(s, liveOpts{Color: true}, ""))
}

// The moved row carries the lifetime moved total when the provider reports it.
// Without it the row keeps the billable lifetime segment only.
func TestMovedRowLifetimeTotals(t *testing.T) {
	lifetimeTotal := uint64(90 << 30)
	cases := []struct {
		name  string
		moved *uint64
		want  string
	}{
		{name: "lifetime moved present", moved: &lifetimeTotal, want: "90.0 GiB total lifetime"},
		{name: "lifetime moved absent", moved: nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := loadSnapshotFixture(t, "node_snapshot_v1.json")
			s.Traffic.LifetimeTotalBytes = c.moved
			out := renderLiveBlock(s, liveOpts{Width: 200}, "")
			if c.want != "" {
				if !strings.Contains(out, c.want) {
					t.Fatalf("missing %q on the moved row:\n%s", c.want, out)
				}
				return
			}
			if strings.Contains(out, "total lifetime") {
				t.Fatalf("provider without a lifetime moved total drew one:\n%s", out)
			}
		})
	}
}

func TestRenderLiveBlockShowsPersistedPressureSummary(t *testing.T) {
	s := loadSnapshotFixture(t, "node_snapshot_v1.json")
	summary := "system calm (pressure 0.21); heap at 33% of its soft limit; 981 MB RAM free"
	out := renderLiveBlock(s, liveOpts{}, summary)
	if !strings.Contains(out, summary) {
		t.Fatalf("the pressure row must carry the persisted summary sentence:\n%s", out)
	}
	// Without a summary (older provider, monitor stopped) the bare score
	// renders exactly as before.
	plain := renderLiveBlock(s, liveOpts{}, "")
	if !strings.Contains(plain, "0.21") || strings.Contains(plain, "system calm") {
		t.Fatalf("without a summary the bare score must render:\n%s", plain)
	}
}

func TestRenderLiveBlockIdleWithHint(t *testing.T) {
	s := loadSnapshotFixture(t, "node_snapshot_v1_idle_minimal.json")
	assertGolden(t, "live_idle_hint", renderLiveBlock(s, liveOpts{Color: true}, ""))
}

func TestRenderLiveBlockMinimalOptionals(t *testing.T) {
	s := loadSnapshotFixture(t, "node_snapshot_v1.json")
	s.PreviousVersion = nil
	s.Resources.MemLimitBytes, s.Resources.RSSBytes = nil, nil
	s.Resources.OpenFDs, s.Resources.FDLimit = nil, nil
	out := renderLiveBlock(s, liveOpts{}, "")
	for _, bad := range []string{"limit", "RSS", "fds", "v3.23.0-fix.32.0 to"} {
		if strings.Contains(out, bad) {
			t.Fatalf("omitted field %q leaked into output:\n%s", bad, out)
		}
	}
	assertGolden(t, "live_minimal_optionals", out)
}

func TestRenderLiveBlockEncryptionTable(t *testing.T) {
	s := loadSnapshotFixture(t, "node_snapshot_v1.json")
	wide := renderLiveBlock(s, liveOpts{Width: 200}, "")
	for _, want := range []string{
		"encryption", "now", "all time",
		"post-quantum sessions", "2081", "classical sessions", "270",
		"TLS only peers", "341",
		"TLS 1.3, X25519MLKEM768 key exchange; AES-256-GCM session cipher",
		"TLS 1.3, X25519 key exchange; AES-256-GCM session cipher",
		"no verified end to end session now; all time counts finished visits",
	} {
		if !strings.Contains(wide, want) {
			t.Fatalf("wide status missing %q:\n%s", want, wide)
		}
	}
	for _, ln := range strings.Split(wide, "\n") {
		if strings.Contains(ln, "TLS only peers") || strings.Contains(ln, "encryption ") || strings.Contains(ln, "classical sessions") || strings.Contains(ln, "post-quantum sessions") {
			if strings.Contains(ln, "unknown") {
				t.Fatalf("reported values must not read unknown: %q", ln)
			}
		}
	}
	narrow := renderLiveBlock(s, liveOpts{Width: 80}, "")
	if !strings.Contains(narrow, "detail") || !strings.Contains(narrow, "AES-256-GCM") {
		t.Fatalf("narrow status missing the detail line:\n%s", narrow)
	}
	if strings.Contains(narrow, "key exchange; AES-256-GCM session cipher") {
		t.Fatalf("narrow status must keep the parameter names on the detail line:\n%s", narrow)
	}

	// An older provider that reports neither live TLS only peers nor the
	// persisted totals keeps those figures unknown.
	old := loadSnapshotFixture(t, "node_snapshot_v1_idle_minimal.json")
	unknown := renderLiveBlock(old, liveOpts{Width: 200}, "")
	if !strings.Contains(unknown, "TLS only peers") || !strings.Contains(unknown, "unknown") {
		t.Fatalf("unreported figures must stay unknown:\n%s", unknown)
	}

	// A recorded key-exchange group other than the two defaults is named.
	s.Sessions.Handshake = &SnapshotHandshake{Curves: []SnapshotHandshakeCurve{{Curve: "SecP256r1MLKEM768", Count: new(int64(4))}}}
	other := renderLiveBlock(s, liveOpts{Width: 200}, "")
	if !strings.Contains(other, "negotiated group SecP256r1MLKEM768 (4)") {
		t.Fatalf("recorded other group missing:\n%s", other)
	}
	narrowOther := renderLiveBlock(s, liveOpts{Width: 80}, "")
	if !strings.Contains(narrowOther, "recorded") || !strings.Contains(narrowOther, "SecP256r1MLKEM768 (4)") {
		t.Fatalf("narrow recorded other group missing:\n%s", narrowOther)
	}
}

func TestRenderLiveBlockNarrow80(t *testing.T) {
	s := loadSnapshotFixture(t, "node_snapshot_v1.json")
	for len(s.Rate.HistoryBps) < 60 {
		s.Rate.HistoryBps = append(s.Rate.HistoryBps, s.Rate.HistoryBps...)
	}
	s.Rate.HistoryBps = s.Rate.HistoryBps[:60]
	out := renderLiveBlock(s, liveOpts{Width: 80}, "")
	for _, ln := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if n := len([]rune(ln)); n > 80 {
			t.Fatalf("line is %d columns, want <= 80: %q", n, ln)
		}
	}
	assertGolden(t, "live_narrow_80", out)
}

func TestRenderLiveBlockNarrow80WithSummary(t *testing.T) {
	// The persisted summary sentence runs 75-110+ chars; split at clause
	// boundaries it must fold onto indented continuation lines, never
	// hard-overflow the terminal.
	s := loadSnapshotFixture(t, "node_snapshot_v1.json")
	summary := "system calm (pressure 0.21); heap at 33% of its soft limit; 981 MB RAM free; 14% swap committed"
	out := renderLiveBlock(s, liveOpts{Width: 80}, summary)
	if !strings.Contains(out, "system calm") {
		t.Fatalf("the summary sentence must render:\n%s", out)
	}
	for _, ln := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if n := len([]rune(ln)); n > 80 {
			t.Fatalf("line is %d columns, want <= 80: %q", n, ln)
		}
	}
}

func TestRenderLiveBlockNoColor(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("TERM", "xterm-256color")
	s := loadSnapshotFixture(t, "node_snapshot_v1.json")
	o := liveOptsFromEnv(true, 100)
	if o.Color || o.ASCII {
		t.Fatalf("NO_COLOR opts = %+v; want no color, unicode sparkline", o)
	}
	out := renderLiveBlock(s, o, "")
	if strings.Contains(out, "\x1b") {
		t.Fatalf("NO_COLOR output contains an escape: %q", out)
	}
	assertGolden(t, "live_no_color", out)
}

func TestRenderLiveBlockDumbTerminal(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "dumb")
	s := loadSnapshotFixture(t, "node_snapshot_v1.json")
	o := liveOptsFromEnv(true, 100)
	if o.Color || !o.ASCII {
		t.Fatalf("TERM=dumb opts = %+v; want plain, ascii", o)
	}
	out := renderLiveBlock(s, o, "")
	for _, r := range out {
		if r > 127 {
			t.Fatalf("non-ascii rune %q on a dumb terminal:\n%s", r, out)
		}
	}
	assertGolden(t, "live_dumb", out)
}

func TestRenderLiveBlockDumbTerminalWithSummary(t *testing.T) {
	// The summary sentence carries an em dash in its elevated form; a dumb
	// terminal must still get ASCII-only output, with the few fancy runes
	// folded to their ASCII lookalikes.
	s := loadSnapshotFixture(t, "node_snapshot_v1.json")
	out := renderLiveBlock(s, liveOpts{ASCII: true, Width: 100}, "memory pressure 0.21 — system calm; heap at 33% of its soft limit; “note”… it’s fine")
	for _, r := range out {
		if r > 127 {
			t.Fatalf("non-ascii rune %q on an ascii terminal:\n%s", r, out)
		}
	}
	if !strings.Contains(out, "memory pressure 0.21 - system calm") {
		t.Fatalf("the em dash must fold to '-':\n%s", out)
	}
	if !strings.Contains(out, "\"note\".") || !strings.Contains(out, "it's") {
		t.Fatalf("curly quotes and the ellipsis must fold:\n%s", out)
	}
}

func TestRenderLiveBlockWhitespaceSummaryFallsBack(t *testing.T) {
	// A whitespace-only summary must not render an empty pressure row: the
	// bare score stays.
	s := loadSnapshotFixture(t, "node_snapshot_v1.json")
	out := renderLiveBlock(s, liveOpts{Width: 80}, "   ")
	if !strings.Contains(out, "0.21") {
		t.Fatalf("a whitespace-only summary must keep the bare score:\n%s", out)
	}
}

func TestLiveOptsFromEnvColorNeedsTTY(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm")
	if liveOptsFromEnv(false, 80).Color {
		t.Fatal("color enabled on a non-terminal")
	}
	if !liveOptsFromEnv(true, 80).Color {
		t.Fatal("color disabled on a terminal with no NO_COLOR")
	}
}

func TestRenderLiveBlockStatesAndFlags(t *testing.T) {
	s := loadSnapshotFixture(t, "node_snapshot_v1.json")
	cases := []struct{ state, code string }{
		{"flowing", "\x1b[32m"}, {"idle", "\x1b[33m"}, {"degraded", "\x1b[31m"},
		{"starting", "\x1b[2m"}, {"stopped", "\x1b[2m"},
	}
	for _, c := range cases {
		s.State = c.state
		out := renderLiveBlock(s, liveOpts{Color: true}, "")
		if !strings.Contains(out, c.code+strings.ToUpper(c.state)+"\x1b[0m") {
			t.Errorf("state %s not painted %q:\n%s", c.state, c.code, out)
		}
	}
	s.State = "flowing"
	if strings.Contains(renderLiveBlock(s, liveOpts{}, ""), "RESTART PENDING") {
		t.Error("RESTART PENDING shown when not pending")
	}
	s.RestartPending = true
	first := strings.SplitN(renderLiveBlock(s, liveOpts{}, ""), "\n", 2)[0]
	if !strings.Contains(first, "FLOWING") || !strings.HasSuffix(first, "RESTART PENDING") {
		t.Errorf("header = %q; want state then RESTART PENDING flag", first)
	}
}

func TestRenderLiveBlockIdleHintOnlyWhenIdle(t *testing.T) {
	s := loadSnapshotFixture(t, "node_snapshot_v1_idle_minimal.json")
	if !strings.Contains(renderLiveBlock(s, liveOpts{}, ""), "why idle") {
		t.Fatal("idle node lost its hint")
	}
	s.State = "degraded" // hint present but state is not idle
	if strings.Contains(renderLiveBlock(s, liveOpts{}, ""), "why idle") {
		t.Fatal("hint shown for a non-idle state")
	}
}

func TestFormatUptime(t *testing.T) {
	for _, c := range []struct {
		in   float64
		want string
	}{{273871, "3d 4h"}, {3600*5 + 720, "5h 12m"}, {450, "7m 30s"}, {42.9, "42s"}, {-3, "0s"}} {
		if got := formatUptime(c.in); got != c.want {
			t.Errorf("formatUptime(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestFormatBytes(t *testing.T) {
	for _, c := range []struct {
		in   float64
		want string
	}{{0, "0 B"}, {1536, "1.5 KiB"}, {1932735283, "1.8 GiB"}, {4294967296, "4.0 GiB"}, {5 << 20, "5.0 MiB"}} {
		if got := formatBytes(c.in); got != c.want {
			t.Errorf("formatBytes(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestLastRestartText(t *testing.T) {
	s := loadSnapshotFixture(t, "node_snapshot_v1.json")
	if got := lastRestartText(s); got != "last restart: update (v3.23.0-fix.32.0 to v3.23.0-fix.32.1)" {
		t.Fatalf("got %q", got)
	}
	same := s.Version
	s.PreviousVersion = &same
	if got := lastRestartText(s); got != "last restart: update" {
		t.Fatalf("unchanged version: got %q", got)
	}
	s.Restart.Reason = ""
	if got := lastRestartText(s); got != "" {
		t.Fatalf("empty reason: got %q", got)
	}
}

func TestRenderProviderTable(t *testing.T) {
	flow := loadSnapshotFixture(t, "node_snapshot_v1.json")
	idle := loadSnapshotFixture(t, "node_snapshot_v1_idle_minimal.json")
	out := renderProviderTable([]providerRow{
		{Name: "urnetwork-a.service", Running: true, Snap: flow},
		{Name: "urnetwork-b.service", Running: true, Snap: idle},
		{Name: "urnetwork-c.service", Running: true, Version: "v3.22.0"},
		{Name: "urnetwork-d.service"},
	}, liveOpts{})
	assertGolden(t, "live_provider_table", out)
}

// Golden files are compared byte for byte, and a Windows checkout with
// core.autocrlf (the default on GitHub's Windows runners) rewrites them with
// CRLF while the program renders LF. The comparison must not care.
func TestSameGoldenIgnoresLineEndingConversion(t *testing.T) {
	const lf = "line one\nline two\n"
	if !sameGolden(lf, []byte(lf)) {
		t.Fatal("identical text must match")
	}
	if !sameGolden(lf, []byte("line one\r\nline two\r\n")) {
		t.Fatal("a golden file checked out with CRLF must still match LF output")
	}
	if sameGolden(lf, []byte("line one\nline TWO\n")) {
		t.Fatal("a real difference must still fail")
	}
	if sameGolden(lf, []byte("line one\nline two")) {
		t.Fatal("a missing trailing newline is a real difference")
	}
	// A lone CR inside a line is content, not a line ending.
	if sameGolden("a\rb\n", []byte("a\nb\n")) {
		t.Fatal("only CRLF pairs are normalized")
	}
}

func TestRenderLiveBlockStateReason(t *testing.T) {
	s := loadSnapshotFixture(t, "node_snapshot_v1_idle_minimal.json")
	reason := "startup stuck: resolving proxies for 6 min"

	s.State, s.StateReason, s.IdleHint = "degraded", &reason, nil
	out := renderLiveBlock(s, liveOpts{}, "")
	if !strings.Contains(out, "why degraded") || !strings.Contains(out, reason) {
		t.Fatalf("degraded node lost its reason:\n%s", out)
	}

	starting := "resolving proxies (3 min)"
	s.State, s.StateReason = "starting", &starting
	if out := renderLiveBlock(s, liveOpts{}, ""); !strings.Contains(out, "why starting") || !strings.Contains(out, starting) {
		t.Fatalf("starting node lost its reason:\n%s", out)
	}

	// Flowing never shows a why row, even if a stale reason is present.
	s.State = "flowing"
	if out := renderLiveBlock(s, liveOpts{}, ""); strings.Contains(out, "why ") {
		t.Fatalf("flowing node shows a why row:\n%s", out)
	}

	// A provider that predates the field renders exactly as before.
	s.State, s.StateReason = "degraded", nil
	if out := renderLiveBlock(s, liveOpts{}, ""); strings.Contains(out, "why ") {
		t.Fatalf("degraded node with no reason shows a why row:\n%s", out)
	}
}

// A capped provider must say so on the live block, including how much the cap
// is holding back, and an uncapped one must stay quiet.
func TestLiveBlockShowsTrimCap(t *testing.T) {
	parked := 3
	capped := &NodeSnapshot{
		State:   "flowing",
		Proxies: SnapshotProxies{Up: 480, Connecting: 20, Parked: &parked, Configured: 1200, TrimCap: 500, TrimCapSource: "operator"},
	}
	out := renderLiveBlock(capped, liveOpts{}, "")
	for _, want := range []string{"trim", "holding at 500 running", "1200 configured", "3 parked", "operator cap"} {
		if !strings.Contains(out, want) {
			t.Errorf("capped block missing %q:\n%s", want, out)
		}
	}

	uncapped := &NodeSnapshot{State: "flowing", Proxies: SnapshotProxies{Up: 10, Configured: 10}}
	if out := renderLiveBlock(uncapped, liveOpts{}, ""); strings.Contains(out, "trim") {
		t.Errorf("uncapped block should not carry a trim row:\n%s", out)
	}
}

func TestRenderLivePlatformHold(t *testing.T) {
	s := &NodeSnapshot{}
	from := time.Date(2030, 1, 2, 10, 37, 0, 0, time.Local)
	to := from.Add(8 * time.Minute)
	s.Proxies.Held = 9
	s.Proxies.HeldUntilMin = from.Unix()
	s.Proxies.HeldUntilMax = to.Unix()
	got := renderLiveBlock(s, liveOpts{Width: 120}, "")
	for _, want := range []string{"0 connected", "9 not connected: 9 held by the platform", "9, retry between 10:37 and 10:45"} {
		if !strings.Contains(got, want) {
			t.Fatalf("status is missing %q:\n%s", want, got)
		}
	}
}
