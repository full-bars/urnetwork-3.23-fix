package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/urnetwork/connect"
)

// The log level is `normal` (the default) or `quiet`. Quiet hides the high
// volume info lines and writes a backend health summary instead. It is set by
// the control key log_level, or by URNETWORK_LOG_LEVEL at start.
const (
	logLevelNormal = "normal"
	logLevelQuiet  = "quiet"
)

const (
	backendCheckInterval   = 30 * time.Second
	backendSummaryInterval = 5 * time.Minute
	// backendNamedLimit is how many proxies one line names. The rest are counted.
	backendNamedLimit = 5
)

func parseLogLevel(value string) (string, bool) {
	switch v := strings.ToLower(strings.TrimSpace(value)); v {
	case logLevelNormal, logLevelQuiet:
		return v, true
	}
	return "", false
}

// resolveLogLevel is the saved setting, then URNETWORK_LOG_LEVEL, then normal.
func resolveLogLevel(state *controlState) string {
	if state != nil {
		if v, ok := state.get("log_level"); ok {
			if level, ok := parseLogLevel(v); ok {
				return level
			}
		}
	}
	if level, ok := parseLogLevel(os.Getenv("URNETWORK_LOG_LEVEL")); ok {
		return level
	}
	return logLevelNormal
}

func applyLogLevel(value string) error {
	level, ok := parseLogLevel(value)
	if !ok {
		return fmt.Errorf("log_level: must be quiet or normal (got %q)", value)
	}
	quiet := level == logLevelQuiet
	if connect.SetQuietLog(quiet) == quiet {
		return nil
	}
	if quiet {
		tlog("⚙️ [control] log level quiet: per-request and per-contract lines are hidden. Errors and state changes stay. [health][backend] sums up every %s.\n", formatDuration(backendSummaryInterval))
	} else {
		tlog("⚙️ [control] log level normal\n")
	}
	return nil
}

// backendNames lists the first proxies of a group, each with its error.
func backendNames(problems []connect.BackendProxyProblem, withError bool) string {
	parts := make([]string, 0, backendNamedLimit)
	for i, p := range problems {
		if i == backendNamedLimit {
			parts = append(parts, fmt.Sprintf("and %d more", len(problems)-backendNamedLimit))
			break
		}
		part := p.Name()
		if withError {
			part += fmt.Sprintf(" for %s: %s", formatDuration(p.Since.Truncate(time.Second)), shortBackendError(p.Error))
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ")
}

func shortBackendError(s string) string {
	s = strings.ReplaceAll(connect.RedactProxyCredentials(s), "\n", " ")
	if 160 < len(s) {
		s = strings.ToValidUTF8(s[:160], "") + "..."
	}
	return s
}

// commonBackendErrors counts the causes of a group, most frequent first.
func commonBackendErrors(problems []connect.BackendProxyProblem) string {
	counts := map[string]int{}
	for _, p := range problems {
		counts[shortBackendError(p.Error)] += 1
	}
	causes := make([]string, 0, len(counts))
	for cause := range counts {
		causes = append(causes, cause)
	}
	sort.Slice(causes, func(i int, j int) bool {
		if counts[causes[i]] != counts[causes[j]] {
			return counts[causes[i]] > counts[causes[j]]
		}
		return causes[i] < causes[j]
	})
	if 3 < len(causes) {
		causes = causes[:3]
	}
	for i, cause := range causes {
		causes[i] = fmt.Sprintf("%dx %s", counts[cause], cause)
	}
	return strings.Join(causes, ", ")
}

func backendFailingLine(failing []connect.BackendProxyProblem) string {
	if len(failing) == 1 {
		return fmt.Sprintf("⚠️ [health][backend] no good backend request: %s", backendNames(failing, true))
	}
	return fmt.Sprintf("⚠️ [health][backend] %d proxies have no good backend request (causes: %s): %s",
		len(failing), commonBackendErrors(failing), backendNames(failing, true))
}

func backendRecoveredLine(recovered []connect.BackendProxyProblem) string {
	return fmt.Sprintf("✅ [health][backend] %d reach the backend again: %s", len(recovered), backendNames(recovered, false))
}

// backendTraffic is the bytes moved and the contract events in one window.
type backendTraffic struct {
	rx, tx    uint64
	contracts connect.ContractTotals
}

func backendSummaryLine(w connect.BackendWindow, t backendTraffic, window time.Duration) string {
	var b strings.Builder
	fmt.Fprintf(&b, "❤️ [health][backend] last %s: ", formatDuration(window))
	if w.Total == 0 {
		b.WriteString("no proxies registered")
	} else {
		fmt.Fprintf(&b, "%d of %d proxies talk to the backend normally, %d failing, %d idle (no requests, not a failure), %d transport down, %d starting, %d held, %d with few errors",
			w.Normal, w.Total, len(w.Failing), w.Idle, w.Down, w.Start, w.Held, w.Errors)
	}
	fmt.Fprintf(&b, "; requests ok=%d errors=%d", w.Ok, w.Err)
	fmt.Fprintf(&b, "; contracts opened=%d (%s) closed=%d acked=%s denied=%d",
		t.contracts.Opened, fmtBytes(t.contracts.OpenedBytes), t.contracts.Closed, fmtBytes(t.contracts.AckedBytes), t.contracts.Denied)
	fmt.Fprintf(&b, "; traffic rx=%s tx=%s", fmtBytes(t.rx), fmtBytes(t.tx))
	if 0 < len(w.Failing) {
		fmt.Fprintf(&b, "; failing: %s", backendNames(w.Failing, true))
	}
	return b.String()
}

// backendReporter turns the tracker and the registry into log lines. The caller
// passes the time, so tests need no clock.
type backendReporter struct {
	tracker *connect.BackendHealthTracker
	states  func() []connect.BackendProxyState
	bytes   func() map[string][2]uint64
	totals  func() connect.ContractTotals
	logf    func(string)

	lastSummary time.Time
	prevBytes   map[string][2]uint64
	prevTotals  connect.ContractTotals
}

// reset starts a new window, for the moment quiet is turned on.
func (self *backendReporter) reset(now time.Time) {
	self.lastSummary = now
	self.prevBytes = self.bytes()
	self.prevTotals = self.totals()
	// drop request counts from before
	self.tracker.TakeWindow(nil, now)
	self.tracker.ResetReported()
}

func (self *backendReporter) tick(now time.Time) {
	failing, recovered := self.tracker.Check(self.states(), now)
	if 0 < len(failing) {
		self.logf(backendFailingLine(failing))
	}
	if 0 < len(recovered) {
		self.logf(backendRecoveredLine(recovered))
	}
	if now.Sub(self.lastSummary) < backendSummaryInterval {
		return
	}
	window := now.Sub(self.lastSummary)
	self.lastSummary = now
	current := self.bytes()
	t := backendTraffic{}
	for key, c := range current {
		// a key with no baseline started in this window, and the byte source
		// holds no restored totals, so all of its bytes are in-window
		p := self.prevBytes[key]
		if p[0] < c[0] {
			t.rx += c[0] - p[0]
		}
		if p[1] < c[1] {
			t.tx += c[1] - p[1]
		}
	}
	self.prevBytes = current
	totals := self.totals()
	t.contracts = connect.ContractTotals{
		Opened:      totals.Opened - self.prevTotals.Opened,
		OpenedBytes: totals.OpenedBytes - self.prevTotals.OpenedBytes,
		Closed:      totals.Closed - self.prevTotals.Closed,
		AckedBytes:  totals.AckedBytes - self.prevTotals.AckedBytes,
		Denied:      totals.Denied - self.prevTotals.Denied,
	}
	self.prevTotals = totals
	self.logf(backendSummaryLine(self.tracker.TakeWindow(self.states(), now), t, window.Truncate(time.Second)))
}

// proxyByteTotals is the bytes this process moved per proxy identity. It leaves
// out totals restored from disk and continues across a proxy that leaves and
// returns.
func proxyByteTotals() map[string][2]uint64 {
	out := map[string][2]uint64{}
	for key, usage := range connect.ProxyUsageByKey() {
		out[key] = [2]uint64{usage.TotalRx, usage.TotalTx}
	}
	return out
}

// contractEventsFileName is the list of hidden "acquired" lines that
// `proxy activity` shows while the log level is quiet.
const contractEventsFileName = "contract_events.state"

func writeContractEvents(dir string, lines []string) error {
	path := filepath.Join(dir, contractEventsFileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// runBackendHealthLog writes the quiet level's replacement lines.
func runBackendHealthLog(ctx context.Context) {
	reporter := &backendReporter{
		tracker: connect.BackendHealth(),
		states:  connect.ProxyBackendStates,
		bytes:   proxyByteTotals,
		totals:  connect.ContractTotalsNow,
		logf:    func(line string) { tlog("%s\n", line) },
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	quiet := false
	var lastCheck time.Time
	var written uint64
	for {
		var now time.Time
		select {
		case <-ctx.Done():
			return
		case now = <-ticker.C:
		}
		if !connect.QuietLog() {
			if quiet {
				quiet = false
				if dir, ok := proxyHealthDir(); ok {
					os.Remove(filepath.Join(dir, contractEventsFileName))
				}
			}
			continue
		}
		if !quiet {
			quiet = true
			reporter.reset(now)
			lastCheck = now
		}
		if lines, generation := connect.QuietContractEvents(); generation != written {
			if dir, ok := proxyHealthDir(); ok && writeContractEvents(dir, lines) == nil {
				written = generation
			}
		}
		if backendCheckInterval <= now.Sub(lastCheck) {
			lastCheck = now
			reporter.tick(now)
		}
	}
}
