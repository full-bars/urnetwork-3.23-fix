package main

import (
	"maps"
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

// newNormalTestReporter is a reporter with the normal level state left nil, so
// each test also proves the lazy setup.
func newNormalTestReporter(tracker *connect.BackendHealthTracker, states []connect.BackendProxyState, logf func(string)) *backendReporter {
	return &backendReporter{
		tracker: tracker,
		states:  func() []connect.BackendProxyState { return states },
		bytes:   func() map[string][2]uint64 { return map[string][2]uint64{} },
		totals:  func() connect.ContractTotals { return connect.ContractTotals{} },
		logf:    logf,
	}
}

func failBackend(tracker *connect.BackendHealthTracker, index int, now time.Time) {
	for range connect.BackendFailMinErrors {
		tracker.Record(index, "dial socks5://user:secret@192.0.2.1:1080: refused", now)
	}
}

func assertNoBackendSummary(t *testing.T, lines []string) {
	t.Helper()
	for _, line := range lines {
		if strings.Contains(line, "talk to the backend normally") || strings.Contains(line, "last 5m") {
			t.Fatalf("summary written at the normal level: %s", line)
		}
	}
}

// The failing and recovery lines show at the normal level too, coalesced to at
// most one of each per backendWarnInterval. The summary stays quiet only.
func TestBackendReporterNormalWarnsAndRateLimits(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tracker := connect.NewBackendHealthTracker()
	states := []connect.BackendProxyState{
		{Index: 1, Address: "192.0.2.1:1080", Up: true},
		{Index: 2, Address: "192.0.2.2:1080", Up: true},
		{Index: 3, Address: "192.0.2.3:1080", Up: true},
	}
	var lines []string
	reporter := newNormalTestReporter(tracker, states, func(line string) { lines = append(lines, line) })

	failBackend(tracker, 1, start)
	failBackend(tracker, 2, start)
	reporter.tickNormal(start.Add(backendCheckInterval))
	if len(lines) != 0 {
		t.Fatalf("warned before the failure is 5m old: %v", lines)
	}
	reporter.tickNormal(start.Add(backendSummaryInterval))
	if len(lines) != 1 {
		t.Fatalf("want one warning, got %v", lines)
	}
	warn := lines[0]
	for _, want := range []string{
		"2 proxies have no good backend request",
		"2x dial",
		"proxy[1] (192.0.2.1:1080) for 5m",
		"proxy[2] (192.0.2.2:1080) for 5m",
	} {
		if !strings.Contains(warn, want) {
			t.Fatalf("warning lacks %q: %s", want, warn)
		}
	}
	if strings.Contains(warn, "secret") {
		t.Fatalf("credential in line: %s", warn)
	}
	assertNoBackendSummary(t, lines)

	// a new failure and a recovery inside the interval wait for the next line
	lines = nil
	failBackend(tracker, 3, start.Add(backendSummaryInterval))
	tracker.Record(1, "", start.Add(backendSummaryInterval+time.Minute))
	for _, offset := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 3 * time.Minute, 4 * time.Minute} {
		reporter.tickNormal(start.Add(backendSummaryInterval + offset))
		if 0 < len(lines) {
			t.Fatalf("rate limit broken at %s: %v", offset, lines)
		}
	}
	reporter.tickNormal(start.Add(2 * backendSummaryInterval))
	if len(lines) != 2 {
		t.Fatalf("want one warning and one recovery, got %v", lines)
	}
	if !strings.Contains(lines[0], "no good backend request: proxy[3]") || !strings.Contains(lines[0], "for 5m") {
		t.Fatalf("warning: %s", lines[0])
	}
	if !strings.Contains(lines[1], "1 reach the backend again: proxy[1] (192.0.2.1:1080)") {
		t.Fatalf("recovery: %s", lines[1])
	}
	assertNoBackendSummary(t, lines)

	// reported slots stay quiet until their state changes again
	lines = nil
	reporter.tickNormal(start.Add(3 * backendSummaryInterval))
	if len(lines) != 0 {
		t.Fatalf("repeated a reported failure: %v", lines)
	}
}

// A slot that fails and recovers between two lines was never announced, so it
// produces no line at all, while one that is still failing is named once with
// its full age.
func TestBackendReporterNormalCoalescesFlaps(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tracker := connect.NewBackendHealthTracker()
	states := []connect.BackendProxyState{
		{Index: 1, Address: "192.0.2.1:1080", Up: true},
		{Index: 2, Address: "192.0.2.2:1080", Up: true},
		{Index: 3, Address: "192.0.2.3:1080", Up: true},
	}
	var lines []string
	reporter := newNormalTestReporter(tracker, states, func(line string) { lines = append(lines, line) })

	failBackend(tracker, 1, start)
	reporter.tickNormal(start.Add(backendSummaryInterval))
	if len(lines) != 1 {
		t.Fatalf("want one warning, got %v", lines)
	}
	lines = nil

	failBackend(tracker, 2, start.Add(4*time.Minute))
	failBackend(tracker, 3, start.Add(4*time.Minute))
	// both failing edges arrive inside the interval, so neither is written yet
	reporter.tickNormal(start.Add(9 * time.Minute))
	if len(lines) != 0 {
		t.Fatalf("warned inside the interval: %v", lines)
	}
	tracker.Record(2, "", start.Add(9*time.Minute+30*time.Second))
	reporter.tickNormal(start.Add(9*time.Minute + 30*time.Second))
	if len(lines) != 0 {
		t.Fatalf("warned inside the interval: %v", lines)
	}
	reporter.tickNormal(start.Add(2 * backendSummaryInterval))
	if len(lines) != 1 {
		t.Fatalf("want one warning and no recovery for the slot that came back, got %v", lines)
	}
	if !strings.Contains(lines[0], "no good backend request: proxy[3] (192.0.2.3:1080) for 6m") {
		t.Fatalf("warning: %s", lines[0])
	}
	lines = nil
	reporter.tickNormal(start.Add(3 * backendSummaryInterval))
	if len(lines) != 0 {
		t.Fatalf("repeated a reported failure: %v", lines)
	}
}

// Quiet mode re-announces a failing slot when it starts, so switching to normal
// names the trouble that is there now, without waiting for a new failure.
func TestBackendReporterNormalWarnsAfterQuiet(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tracker := connect.NewBackendHealthTracker()
	states := []connect.BackendProxyState{{Index: 1, Address: "192.0.2.1:1080", Up: true}}
	var lines []string
	reporter := newNormalTestReporter(tracker, states, func(line string) { lines = append(lines, line) })

	failBackend(tracker, 1, start)
	reporter.tickNormal(start.Add(backendSummaryInterval))
	if len(lines) != 1 {
		t.Fatalf("want one warning, got %v", lines)
	}
	lines = nil

	reporter.reset(start.Add(6 * time.Minute))
	reporter.resetNormal()
	reporter.tickNormal(start.Add(6*time.Minute + backendCheckInterval))
	if len(lines) != 1 || !strings.Contains(lines[0], "no good backend request: proxy[1]") {
		t.Fatalf("want the failing slot named again, got %v", lines)
	}
}

func TestMergeContractEventsOrdersByTime(t *testing.T) {
	got := mergeContractEvents([]string{"I1227 10:00:02 [contract] denied"}, "1227 10:00:01 [contract] acquired\n1227 10:00:03 [contract] acquired\n", 2, time.Date(2026, 12, 27, 10, 0, 5, 0, time.UTC))
	if len(got) != 2 || !strings.HasPrefix(got[0], "I1227 10:00:02") || !strings.HasPrefix(got[1], "1227 10:00:03") {
		t.Fatalf("got %v", got)
	}
}

func TestMergeContractEventsAcrossNewYear(t *testing.T) {
	recent := []string{"I1231 23:59:58 [contract] denied", "1231 23:59:59 [contract] acquired"}
	data := "0101 00:00:01 [contract] acquired\n"
	for _, now := range []time.Time{
		time.Date(2027, 1, 1, 0, 0, 2, 0, time.UTC),
		// a viewer whose zone is behind the provider's is still in December
		time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC),
	} {
		got := mergeContractEvents(append([]string(nil), recent...), data, 2, now)
		if len(got) != 2 || !strings.HasPrefix(got[0], "1231") || !strings.HasPrefix(got[1], "0101") {
			t.Fatalf("now=%s got %v", now, got)
		}
	}
}

func TestBackendReporterCountsProxyAddedInWindow(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	bytes := map[string][2]uint64{"a": {100, 100}}
	var lines []string
	reporter := &backendReporter{
		tracker: connect.NewBackendHealthTracker(),
		states:  func() []connect.BackendProxyState { return nil },
		bytes:   func() map[string][2]uint64 { return maps.Clone(bytes) },
		totals:  func() connect.ContractTotals { return connect.ContractTotals{} },
		logf:    func(line string) { lines = append(lines, line) },
	}
	reporter.reset(start)
	bytes["b"] = [2]uint64{100 << 20, 1 << 20}
	reporter.tick(start.Add(backendSummaryInterval))
	want := "traffic rx=" + fmtBytes(100<<20) + " tx=" + fmtBytes(1<<20)
	if len(lines) != 1 || !strings.Contains(lines[0], want) {
		t.Fatalf("want %q in %v", want, lines)
	}
}

// The default byte source counts from zero for a proxy that starts in this
// process, which is what makes a key without a baseline all in-window.
func TestProxyByteTotalsOfNewProxy(t *testing.T) {
	const index, key = 7310, "quiet-window-proxy"
	connect.RegisterProxy(index, "192.0.2.1:1080", key)
	defer connect.UnregisterProxy(index)
	connect.RegisterProxyBandwidth(index).TotalRx.Add(42)
	for k, v := range proxyByteTotals() {
		if strings.Contains(k, key) && v[0] == 42 {
			return
		}
	}
	t.Fatalf("new proxy missing: %v", proxyByteTotals())
}
