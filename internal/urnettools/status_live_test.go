package urnettools

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// stubStatus swaps the discovery and snapshot seams and isolates the
// persisted default provider (read from HOME) from the developer's box.
func stubStatus(t *testing.T, providers []Provider, snaps map[string]json.RawMessage, privileged bool) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	origD, origF, origP, origR, origU := discoverStatusFn, fetchSnapshotFn, isPrivileged, renderSystemctlStatus, checkStatusUpdateFn
	t.Cleanup(func() {
		discoverStatusFn, fetchSnapshotFn, isPrivileged, renderSystemctlStatus, checkStatusUpdateFn = origD, origF, origP, origR, origU
	})
	checkStatusUpdateFn = func(string) statusUpdateState {
		return statusUpdateState{Unavailable: true}
	}
	// Never run the box's real systemctl. The stub fails like an unresolvable
	// unit so the classic table (with its "state-dir:" row) is what prints.
	renderSystemctlStatus = func(Provider) error { return errors.New("stubbed") }
	discoverStatusFn = func() []Provider { return providers }
	isPrivileged = func() bool { return privileged }
	fetchSnapshotFn = func(p Provider) (*NodeSnapshot, json.RawMessage, error) {
		raw, ok := snaps[p.Unit]
		if !ok {
			return nil, nil, errSnapshotUnavailable
		}
		var s NodeSnapshot
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, nil, err
		}
		return &s, raw, nil
	}
}

func fixtureRaw(t *testing.T, name string) json.RawMessage {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(livestatusFixtures, name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// statusStateDirLabel is the state directory row label of this platform's
// existing status output (see the test below for why it differs).
func statusStateDirLabel() string { return statusStateDirLabelFor(runtime.GOOS) }

func statusStateDirLabelFor(goos string) string {
	if goos == "windows" || goos == "darwin" {
		return "state dir:"
	}
	return "state-dir:"
}

func TestStatusUDPRows(t *testing.T) {
	origOpts := statusLiveOptsFn
	statusLiveOptsFn = func() liveOpts { return liveOpts{Color: true, ASCII: false, Width: 200} }
	t.Cleanup(func() { statusLiveOptsFn = origOpts })
	p := Provider{User: "u", StateDir: t.TempDir(), Running: true}
	s := loadSnapshotFixture(t, "node_snapshot_v1.json")
	s.Proxies.UDP = &SnapshotProxyUDP{OK: 3, NoRelay: 1, Mismatch: 1, Unknown: 1, Unchecked: 4}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	stubStatus(t, []Provider{p}, map[string]json.RawMessage{"": raw}, true)
	for _, args := range [][]string{nil, {"--plain"}} {
		out := captureStdout(t, func() {
			if err := cmdStatus(args); err != nil {
				t.Fatal(err)
			}
		})
		// The UDP row is part of the one-screen summary; the percentage
		// suffix may be clipped on an 80 column screen, so assert on the
		// tokens that survive clipping.
		for _, want := range []string{"3 ok", "4 unchecked", "50%"} {
			if !strings.Contains(out, want) {
				t.Errorf("args %v missing %q: %s", args, want, out)
			}
		}
		if len(args) > 0 {
			// plain output: no ANSI and no escape sequences.
			if strings.Contains(out, "\x1b") {
				t.Error("plain output contains ANSI")
			}
			for _, r := range out {
				if r > 127 {
					t.Fatalf("plain output contains non-ASCII rune %q", r)
				}
			}
			// The summary rows also lack escape sequences.
			if strings.ContainsAny(out, "\x1b") {
				t.Error("plain summary contains ANSI")
			}
		} else if !strings.Contains(out, "\x1b") {
			t.Error("default TTY output missing ANSI")
		}
	}
}
func TestStatusAppendsLiveBlockWhenProviderAnswers(t *testing.T) {
	p := Provider{User: "u", StateDir: t.TempDir(), Running: true}
	stubStatus(t, []Provider{p}, map[string]json.RawMessage{"": fixtureRaw(t, "node_snapshot_v1.json")}, true)
	out := captureStdout(t, func() {
		if err := cmdStatus([]string{"--detail"}); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "user:") || !strings.Contains(out, "Live (provider v3.23.0-fix.32.1)") {
		t.Fatalf("want classic output then live block:\n%s", out)
	}
	if strings.Index(out, "user:") > strings.Index(out, "Live (provider") {
		t.Fatalf("live block must come after the existing output:\n%s", out)
	}
}

func TestStatusShowsPersistedPressureSummary(t *testing.T) {
	dir := t.TempDir()
	summary := "system calm (pressure 0.21); heap at 33% of its soft limit; 981 MB RAM free"
	if err := os.WriteFile(filepath.Join(dir, "pressure_status"),
		[]byte(`{"summary":"`+summary+`","thrash_state":"calm"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p := Provider{User: "u", StateDir: dir, Running: true}
	stubStatus(t, []Provider{p}, map[string]json.RawMessage{"": fixtureRaw(t, "node_snapshot_v1.json")}, true)
	out := captureStdout(t, func() {
		if err := cmdStatus([]string{"--detail"}); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, summary) {
		t.Fatalf("status must print the persisted summary sentence:\n%s", out)
	}
}

func TestStatusFallsBackToBarePressureScore(t *testing.T) {
	// No pressure_status file (older provider / monitor stopped): the live
	// block still shows the score row, unchanged.
	p := Provider{User: "u", StateDir: t.TempDir(), Running: true}
	stubStatus(t, []Provider{p}, map[string]json.RawMessage{"": fixtureRaw(t, "node_snapshot_v1.json")}, true)
	out := captureStdout(t, func() {
		if err := cmdStatus([]string{"--detail"}); err != nil {
			t.Fatal(err)
		}
	})
	if strings.Contains(out, "system calm") {
		t.Fatalf("no summary must not be invented:\n%s", out)
	}
	if !strings.Contains(out, "0.21") {
		t.Fatalf("the bare score row must remain:\n%s", out)
	}
}

func TestPressureSummaryLine(t *testing.T) {
	dir := t.TempDir()
	if got := pressureSummaryLine(dir); got != "" {
		t.Fatalf("a missing file must render nothing, got %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "pressure_status"), []byte(`{"summary":"  hello calm  "}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := pressureSummaryLine(dir); got != "hello calm" {
		t.Fatalf("summary trimmed, got %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "pressure_status"), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := pressureSummaryLine(dir); got != "" {
		t.Fatalf("garbage must render nothing, got %q", got)
	}
	// A symlink planted at the name must not be followed: status can run as
	// root against a provider-owned state dir (the assertion is skipped where
	// the platform cannot create symlinks, e.g. unprivileged Windows).
	if err := os.Symlink("/etc/hostname", filepath.Join(dir, "pressure_status")); err == nil {
		if got := pressureSummaryLine(dir); got != "" {
			t.Fatalf("a symlinked pressure_status must render nothing, got %q", got)
		}
		if err := os.Remove(filepath.Join(dir, "pressure_status")); err != nil {
			t.Fatal(err)
		}
	}
	// JSON without the summary key renders nothing.
	if err := os.WriteFile(filepath.Join(dir, "pressure_status"), []byte(`{"thrash_state":"calm"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := pressureSummaryLine(dir); got != "" {
		t.Fatalf("a summary-less file must render nothing, got %q", got)
	}
	// Embedded newlines are normalized to single spaces so a corrupted or
	// hand-edited file cannot break the live block's line layout.
	if err := os.WriteFile(filepath.Join(dir, "pressure_status"), []byte("{\"summary\":\"line1\\nline2\"}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := pressureSummaryLine(dir); got != "line1 line2" {
		t.Fatalf("embedded newlines must normalize to spaces, got %q", got)
	}
	// Control runes are dropped: a planted file must not dump escape
	// sequences into a possibly-root terminal.
	if err := os.WriteFile(filepath.Join(dir, "pressure_status"), []byte("{\"summary\":\"calm\\u001b[31mred\\u001b[0m\"}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := pressureSummaryLine(dir); got != "calmred" {
		t.Fatalf("escape sequences must be stripped, got %q", got)
	}
	// The sentence is capped to a sane display bound.
	if err := os.WriteFile(filepath.Join(dir, "pressure_status"), []byte(`{"summary":"`+strings.Repeat("x", 250)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := pressureSummaryLine(dir); len([]rune(got)) > 203 {
		t.Fatalf("the summary must be capped, got %d runes", len([]rune(got)))
	}
	// The cap counts RUNES, not bytes: multi-byte runes still cap at 200.
	if err := os.WriteFile(filepath.Join(dir, "pressure_status"), []byte(`{"summary":"`+strings.Repeat("界", 250)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := pressureSummaryLine(dir); len([]rune(got)) > 203 {
		t.Fatalf("the cap must count runes, got %d runes", len([]rune(got)))
	}
	// A directory at the name is refused like any other non-regular file.
	if err := os.Remove(filepath.Join(dir, "pressure_status")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "pressure_status"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := pressureSummaryLine(dir); got != "" {
		t.Fatalf("a directory must render nothing, got %q", got)
	}
	if err := os.Remove(filepath.Join(dir, "pressure_status")); err != nil {
		t.Fatal(err)
	}
	if got := pressureSummaryLine(""); got != "" {
		t.Fatalf("an empty state dir must render nothing, got %q", got)
	}
}

func TestStatusSkipsLiveBlockSilentlyWhenUnreachable(t *testing.T) {
	p := Provider{User: "u", StateDir: t.TempDir(), Running: true}
	stubStatus(t, []Provider{p}, nil, true)
	out := captureStdout(t, func() {
		if err := cmdStatus([]string{"--detail"}); err != nil {
			t.Fatal(err)
		}
	})
	if strings.Contains(out, "Live (provider") || !strings.Contains(out, "user:") {
		t.Fatalf("existing output must stand alone:\n%s", out)
	}
}

func TestStatusJSONSummaryPrintsSchemaDocument(t *testing.T) {
	raw := fixtureRaw(t, "node_snapshot_v1.json")
	p := Provider{Unit: "a.service", User: "u", StateDir: t.TempDir(), Running: true}
	stubStatus(t, []Provider{p}, map[string]json.RawMessage{"a.service": raw}, true)
	out := captureStdout(t, func() {
		if err := cmdStatus([]string{"--json-summary"}); err != nil {
			t.Fatal(err)
		}
	})
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, out)
	}
	if got["schema"] != "urnet-tools-status/1" {
		t.Fatalf("--json-summary must carry schema=urnet-tools-status/1, got %v", got)
	}
	if _, ok := got["rows"].([]any); !ok {
		t.Fatalf("--json-summary must carry the summary rows, got %v", got)
	}
	if _, ok := got["provider"].(map[string]any); !ok {
		t.Fatalf("--json-summary must carry the provider block, got %v", got)
	}
	if strings.Contains(out, "user:") {
		t.Fatalf("--json-summary must not print the classic output:\n%s", out)
	}
}

func TestStatusJSONPrintsRawSnapshot(t *testing.T) {
	raw := fixtureRaw(t, "node_snapshot_v1.json")
	p := Provider{Unit: "a.service", User: "u", StateDir: t.TempDir(), Running: true}
	stubStatus(t, []Provider{p}, map[string]json.RawMessage{"a.service": raw}, true)
	out := captureStdout(t, func() {
		if err := cmdStatus([]string{"--json"}); err != nil {
			t.Fatal(err)
		}
	})
	var got, want map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, out)
	}
	json.Unmarshal(raw, &want)
	if got["version"] != want["version"] || got["state"] != "flowing" {
		t.Fatalf("got %v", got)
	}
	if strings.Contains(out, "user:") {
		t.Fatalf("--json must not print the classic output:\n%s", out)
	}
	if got["schema"] != nil {
		t.Fatalf("--json must stay the raw snapshot, not the summary document: %v", got)
	}
}

func TestStatusJSONErrorsWhenUnavailable(t *testing.T) {
	p := Provider{Unit: "a.service", User: "u", StateDir: t.TempDir(), Running: true}
	stubStatus(t, []Provider{p}, nil, true)
	var err error
	out := captureStdout(t, func() { err = cmdStatus([]string{"--json"}) })
	if err == nil || !errors.Is(err, errSnapshotUnavailable) {
		t.Fatalf("err = %v; want a wrapped errSnapshotUnavailable", err)
	}
	if out != "" {
		t.Fatalf("stdout must stay empty on failure, got %q", out)
	}
}

func TestStatusJSONSummaryReportsUnreachable(t *testing.T) {
	p := Provider{Unit: "a.service", User: "u", StateDir: t.TempDir(), Running: true}
	stubStatus(t, []Provider{p}, nil, true)
	var err error
	out := captureStdout(t, func() { err = cmdStatus([]string{"--json-summary"}) })
	if err != nil {
		t.Fatalf("err = %v; --json-summary stays usable when the snapshot is unreachable", err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, out)
	}
	if got["exit_code"] != float64(3) {
		t.Fatalf("--json-summary must report exit_code 3 when unreachable, got %v", got)
	}
	if out == "" {
		t.Fatal("stdout must not stay empty when the snapshot is unavailable")
	}
}

func TestStatusManyProvidersNoTargetPrintsSummary(t *testing.T) {
	ps := []Provider{
		{Unit: "a.service", User: "ua", StateDir: t.TempDir(), Running: true},
		{Unit: "b.service", User: "ub", StateDir: t.TempDir(), Running: true, Version: "v3.22.0"},
	}
	stubStatus(t, ps, map[string]json.RawMessage{"a.service": fixtureRaw(t, "node_snapshot_v1.json")}, true)
	out := captureStdout(t, func() {
		if err := cmdStatus(nil); err != nil {
			t.Fatal(err)
		}
	})
	for _, want := range []string{"2 providers found", "a.service", "FLOWING", "b.service", "RUNNING", "v3.22.0"} {
		if !strings.Contains(out, want) {
			t.Errorf("summary missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "user:") {
		t.Errorf("summary must not print the detail view:\n%s", out)
	}
}

func TestStatusManyProvidersTargetShowsDetail(t *testing.T) {
	ps := []Provider{
		{Unit: "a.service", User: "ua", StateDir: t.TempDir(), Running: true},
		{Unit: "b.service", User: "ub", StateDir: t.TempDir(), Running: true},
	}
	stubStatus(t, ps, map[string]json.RawMessage{"b.service": fixtureRaw(t, "node_snapshot_v1_idle_minimal.json")}, true)
	out := captureStdout(t, func() {
		if err := cmdStatus([]string{"--unit", "b.service"}); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "b.service") || !strings.Contains(out, "idle") || strings.Contains(out, "providers found") {
		t.Fatalf("want detail for b only:\n%s", out)
	}
}

// An unknown target still errors exactly as before; the summary only replaces
// the no-target refusal.
func TestStatusManyProvidersBadTargetStillErrors(t *testing.T) {
	ps := []Provider{
		{Unit: "a.service", User: "ua", StateDir: t.TempDir(), Running: true},
		{Unit: "b.service", User: "ub", StateDir: t.TempDir(), Running: true},
	}
	stubStatus(t, ps, nil, true)
	if err := cmdStatus([]string{"--unit", "nope.service"}); err == nil || !strings.Contains(err.Error(), "matches no provider") {
		t.Fatalf("err = %v", err)
	}
	// the JSON modes with several providers and no target still need a target.
	for _, flag := range []string{"--json", "--json-summary"} {
		if err := cmdStatus([]string{flag}); err == nil || !strings.Contains(err.Error(), "specify a target") {
			t.Fatalf("%s without target: err = %v", flag, err)
		}
	}
}

// The sudo re-exec for another user's provider must carry --json through to
// the elevated child.
func TestStatusJSONSurvivesCrossUserElevation(t *testing.T) {
	logoOffByFlag = false
	t.Cleanup(func() { logoOffByFlag = false })
	for _, flag := range []string{"--json", "--json-summary"} {
		p := Provider{Unit: "a.service", User: "someone-else-entirely", StateDir: t.TempDir(), Running: true}
		stubStatus(t, []Provider{p}, nil, false)
		var got []string
		origE := elevateSelfFunc
		elevateSelfFunc = func(args []string) error { got = args; return nil }
		err := cmdStatus([]string{flag})
		elevateSelfFunc = origE
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(got, " ") != "status "+flag {
			t.Fatalf("elevated argv for %s = %v", flag, got)
		}
	}
}

// The existing status output differs by platform: Linux prints a table with a
// "state-dir:" row, while Windows and macOS print a styled panel whose row is
// "state dir:". The live-block tests look for that row to tell "the existing
// output" from the live block, so they must ask which label this platform uses.
func TestStatusStateDirLabelMatchesWhatEachPlatformPrints(t *testing.T) {
	for goos, want := range map[string]string{"linux": "state-dir:", "windows": "state dir:", "darwin": "state dir:"} {
		if got := statusStateDirLabelFor(goos); got != want {
			t.Errorf("statusStateDirLabelFor(%q) = %q, want %q", goos, got, want)
		}
	}
	// The label promised for Windows and macOS must really be in the panel they render.
	panel := captureStdout(t, func() {
		renderStatusPanel(Provider{User: "u", StateDir: t.TempDir(), Running: true})
	})
	if !strings.Contains(panel, statusStateDirLabelFor("windows")) {
		t.Fatalf("the styled panel used on Windows and macOS has no %q row:\n%s", statusStateDirLabelFor("windows"), panel)
	}
}
