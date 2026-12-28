package main

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestResolveLogLevel(t *testing.T) {
	t.Setenv("URNETWORK_LOG_LEVEL", "")
	state := newControlState()
	if got := resolveLogLevel(state); got != logLevelNormal {
		t.Fatalf("default is %q, the default must be normal", got)
	}
	t.Setenv("URNETWORK_LOG_LEVEL", "Quiet")
	if got := resolveLogLevel(state); got != logLevelQuiet {
		t.Fatalf("env: %q", got)
	}
	state.values["log_level"] = "normal"
	if got := resolveLogLevel(state); got != logLevelNormal {
		t.Fatalf("saved setting beats env: %q", got)
	}
}

func TestLogLevelControlValueAndLiveApply(t *testing.T) {
	previous := connect.QuietLog()
	defer connect.SetQuietLog(previous)

	if err := validateControlValue("log_level", "loud"); err == nil {
		t.Fatal("bad value accepted")
	}
	if needsRestart("log_level") {
		t.Fatal("log_level must apply live")
	}
	if err := applyLiveSideEffect("log_level", "quiet"); err != nil || !connect.QuietLog() {
		t.Fatalf("quiet not applied: %v", err)
	}
	if err := applyLiveSideEffect("log_level", "normal"); err != nil || connect.QuietLog() {
		t.Fatalf("normal not applied: %v", err)
	}
}

func TestBackendReporterGroupsAndSummarizes(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tracker := connect.NewBackendHealthTracker()
	var states []connect.BackendProxyState
	for i := 1; i <= 2000; i++ {
		states = append(states, connect.BackendProxyState{Index: i, Address: "192.0.2.1:1080", Up: true})
	}
	totals := connect.ContractTotals{}
	bytes := map[string][2]uint64{"a": {100, 100}}
	var lines []string
	reporter := &backendReporter{
		tracker: tracker,
		states:  func() []connect.BackendProxyState { return states },
		bytes: func() map[string][2]uint64 {
			out := map[string][2]uint64{}
			for k, v := range bytes {
				out[k] = v
			}
			return out
		},
		totals: func() connect.ContractTotals { return totals },
		logf:   func(line string) { lines = append(lines, line) },
	}
	reporter.reset(start)

	for i := 1; i <= 1000; i++ {
		for range 3 {
			tracker.Record(i, "dial socks5://user:secret@192.0.2.1:1080: refused", start)
		}
	}
	tracker.Record(1001, "", start)
	totals = connect.ContractTotals{Opened: 7, Closed: 5}
	bytes["a"] = [2]uint64{1100, 100}

	reporter.tick(start.Add(backendSummaryInterval))
	if len(lines) != 2 {
		t.Fatalf("want one grouped warning and one summary, got %d lines: %v", len(lines), lines)
	}
	warning, summary := lines[0], lines[1]
	if !strings.Contains(warning, "1000 proxies") || !strings.Contains(warning, "and 995 more") {
		t.Fatalf("warning: %s", warning)
	}
	for _, want := range []string{"1 of 2000 proxies", "1000 failing", "999 idle (no requests, not a failure)", "errors=3000", "opened=7", "closed=5"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary lacks %q: %s", want, summary)
		}
	}
	for _, line := range lines {
		if strings.Contains(line, "secret") {
			t.Fatalf("credential in line: %s", line)
		}
		if !isImportantLogLine(line) {
			t.Fatalf("not kept in the important log: %s", line)
		}
	}

	lines = nil
	tracker.Record(1, "", start.Add(backendSummaryInterval))
	reporter.tick(start.Add(backendSummaryInterval + backendCheckInterval))
	if len(lines) != 1 || !strings.Contains(lines[0], "reach the backend again") {
		t.Fatalf("recovery: %v", lines)
	}
}

func TestMergeContractEventsOrdersByTime(t *testing.T) {
	got := mergeContractEvents([]string{"I1227 10:00:02 [contract] denied"}, "1227 10:00:01 [contract] acquired\n1227 10:00:03 [contract] acquired\n", 2)
	if len(got) != 2 || !strings.HasPrefix(got[0], "I1227 10:00:02") || !strings.HasPrefix(got[1], "1227 10:00:03") {
		t.Fatalf("got %v", got)
	}
}
