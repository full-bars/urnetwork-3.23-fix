package main

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

// proxyLineSchemeKind classifies the protocol prefix on a raw proxy config line.
type proxyLineSchemeKind int

const (
	proxyLineSchemeNone  proxyLineSchemeKind = iota
	proxyLineSchemeSocks                     // socks5://, socks5h://, socks4://
	proxyLineSchemeHTTP                      // http://, https://, or HTTP CSV prefix
)

// classifyProxyLineScheme inspects a raw proxy line and reports whether it
// carries an HTTP/HTTPS scheme, a SOCKS scheme, or no scheme. Blank lines and
// comments return proxyLineSchemeNone and isProxyLine=false.
func classifyProxyLineScheme(line string) (kind proxyLineSchemeKind, isProxyLine bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "//") {
		return proxyLineSchemeNone, false
	}
	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		return proxyLineSchemeHTTP, true
	case strings.HasPrefix(lower, "socks5://"), strings.HasPrefix(lower, "socks5h://"), strings.HasPrefix(lower, "socks4://"):
		return proxyLineSchemeSocks, true
	case strings.HasPrefix(lower, "http,"), strings.HasPrefix(lower, "https,"):
		return proxyLineSchemeHTTP, true
	default:
		return proxyLineSchemeNone, true
	}
}

// httpProxyLineSummary records how many loaded proxy lines carried an HTTP or
// HTTPS scheme. It holds counts and optional 1-based line numbers only, never
// hosts, addresses, or credentials.
type httpProxyLineSummary struct {
	TotalLines  int
	HTTPCount   int
	LineNumbers []int
}

// scanProxyLinesForHTTP counts non-empty proxy lines and records which ones
// start with an HTTP or HTTPS scheme. When recordLineNumbers is true, 1-based
// line numbers are captured for file-backed lists.
func scanProxyLinesForHTTP(lines []string, recordLineNumbers bool) httpProxyLineSummary {
	var summary httpProxyLineSummary
	for i, line := range lines {
		kind, isProxy := classifyProxyLineScheme(line)
		if !isProxy {
			continue
		}
		summary.TotalLines++
		if kind == proxyLineSchemeHTTP {
			summary.HTTPCount++
			if recordLineNumbers {
				summary.LineNumbers = append(summary.LineNumbers, i+1)
			}
		}
	}
	return summary
}

const maxReportedHTTPLineNumbers = 10

// formatHTTPProxyConfigProblemBlock builds the startup warning block shown when
// one or more configured proxy lines carry an HTTP or HTTPS scheme. It prints
// counts and line numbers only, never proxy hosts, addresses, or credentials.
func formatHTTPProxyConfigProblemBlock(summary httpProxyLineSummary) string {
	if summary.HTTPCount <= 0 {
		return ""
	}
	total := summary.TotalLines
	if total < summary.HTTPCount {
		total = summary.HTTPCount
	}
	lines := []string{
		"==== PROXY CONFIG PROBLEM ====",
		fmt.Sprintf("%d of %d proxy lines start with http:// or https://. URnetwork providers only support SOCKS5 proxies.", summary.HTTPCount, total),
		"HTTP proxies cannot carry provider traffic. Replace them with socks5:// (or host:port:user:pass for a SOCKS5 proxy).",
		"Your provider will earn nothing through these proxies.",
	}
	if len(summary.LineNumbers) > 0 {
		shown := summary.LineNumbers
		extra := 0
		if len(shown) > maxReportedHTTPLineNumbers {
			extra = len(shown) - maxReportedHTTPLineNumbers
			shown = shown[:maxReportedHTTPLineNumbers]
		}
		parts := make([]string, len(shown))
		for i, n := range shown {
			parts[i] = strconv.Itoa(n)
		}
		lineNote := "Affected line numbers: " + strings.Join(parts, ", ")
		if extra > 0 {
			lineNote += fmt.Sprintf(" (+%d more)", extra)
		}
		lines = append(lines, lineNote)
	}
	return strings.Join(lines, "\n")
}

// logHTTPProxyConfigProblem writes the startup HTTP proxy warning block once
// through the provider's normal important log path (terminal, ramlog, and
// events.log).
func logHTTPProxyConfigProblem(summary httpProxyLineSummary) {
	block := formatHTTPProxyConfigProblemBlock(summary)
	if block == "" {
		return
	}
	importantLogf("%s\n", block)
}

const (
	httpProxyReminderInterval = 10 * time.Minute
	httpProxySilentMinCount   = 3
	httpProxySilentMinPct     = 80
)

// httpProxyVerdict describes what the provider has observed about one proxy's
// protocol behavior during this run.
type httpProxyVerdict int

const (
	httpProxyVerdictUnknown httpProxyVerdict = iota
	httpProxyVerdictSocks5
	httpProxyVerdictSilent
	httpProxyVerdictNonSocks
	httpProxyVerdictHTTPReply
	httpProxyVerdictConfirmed
	httpProxyVerdictScheme
)

type httpProxyRecord struct {
	index            int
	safeLabel        string
	reachedHandshake bool
	verdict          httpProxyVerdict
	parked           bool
}

// httpProxyTracker aggregates per-run SOCKS5 handshake observations across all
// configured proxies and produces rate-limited operator warnings.
type httpProxyTracker struct {
	mu                      sync.Mutex
	now                     func() time.Time
	totalProxies            int
	records                 map[string]*httpProxyRecord
	parkedCh                map[string]chan struct{}
	lastReplyLogAt          time.Time
	lastAllHTTPLogAt        time.Time
	silentBlockShown        bool
	lastSilentReminderAt    time.Time
	confirmedBlockShown     bool
	lastConfirmedReminderAt time.Time
}

func newHTTPProxyTracker(now func() time.Time) *httpProxyTracker {
	if now == nil {
		now = time.Now
	}
	return &httpProxyTracker{
		now:      now,
		records:  make(map[string]*httpProxyRecord),
		parkedCh: make(map[string]chan struct{}),
	}
}

var globalHTTPProxyTracker = newHTTPProxyTracker(time.Now)

// SetTotalProxies updates the configured proxy count used for all-proxies
// detection.
func (t *httpProxyTracker) SetTotalProxies(total int) {
	t.mu.Lock()
	if total < 0 {
		total = 0
	}
	t.totalProxies = total
	t.mu.Unlock()
}

// Reset clears all tracked observations (used on tests or full list resets).
func (t *httpProxyTracker) Reset() {
	t.mu.Lock()
	t.totalProxies = 0
	t.records = make(map[string]*httpProxyRecord)
	t.parkedCh = make(map[string]chan struct{})
	t.lastReplyLogAt = time.Time{}
	t.lastAllHTTPLogAt = time.Time{}
	t.silentBlockShown = false
	t.lastSilentReminderAt = time.Time{}
	t.confirmedBlockShown = false
	t.lastConfirmedReminderAt = time.Time{}
	t.mu.Unlock()
}

func (t *httpProxyTracker) markParkedLocked(key string, rec *httpProxyRecord) {
	if rec.parked {
		return
	}
	rec.parked = true
	if ch, ok := t.parkedCh[key]; ok {
		close(ch)
		delete(t.parkedCh, key)
	}
}

// ParkScheme parks a proxy key at load time because its configured line carried
// an http:// or https:// scheme. Scheme-parked proxies are never dialed.
func (t *httpProxyTracker) ParkScheme(key string) {
	if key == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	rec, ok := t.records[key]
	if !ok {
		rec = &httpProxyRecord{}
		t.records[key] = rec
	}
	rec.verdict = httpProxyVerdictScheme
	t.markParkedLocked(key, rec)
}

// IsParked reports whether key is parked because it is an HTTP proxy.
func (t *httpProxyTracker) IsParked(key string) bool {
	if key == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if rec, ok := t.records[key]; ok {
		return rec.parked
	}
	return false
}

// ParkedChan returns a channel that is closed once key becomes parked. If key
// is already parked, the returned channel is already closed.
func (t *httpProxyTracker) ParkedChan(key string) <-chan struct{} {
	if key == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if rec, ok := t.records[key]; ok && rec.parked {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	ch, ok := t.parkedCh[key]
	if !ok {
		ch = make(chan struct{})
		t.parkedCh[key] = ch
	}
	return ch
}

// ParkedCount returns the number of proxies currently parked as HTTP proxies.
func (t *httpProxyTracker) ParkedCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, r := range t.records {
		if r.parked {
			n++
		}
	}
	return n
}

// Release clears the cached verdict and parked state for key, used when a
// proxy list reload removes or changes the entry.
func (t *httpProxyTracker) Release(key string) {
	if key == "" {
		return
	}
	t.mu.Lock()
	delete(t.records, key)
	delete(t.parkedCh, key)
	t.mu.Unlock()
}

// formatConfirmedHTTPProxyProblemBlock builds the multi-line warning shown
// once active CONNECT confirmation or HTTP reply confirms one or more proxies
// are HTTP proxies. It prints counts only, never hosts or credentials.
func formatConfirmedHTTPProxyProblemBlock(confirmedCount, totalCount int) string {
	if confirmedCount <= 0 {
		return ""
	}
	if totalCount < confirmedCount {
		totalCount = confirmedCount
	}
	lines := []string{
		"==== PROXY CONFIG PROBLEM ====",
		fmt.Sprintf("%d of %d proxies are HTTP proxies. URnetwork providers only support SOCKS5 proxies.", confirmedCount, totalCount),
		"HTTP proxies cannot carry provider traffic. Replace them with socks5:// (or host:port:user:pass for a SOCKS5 proxy).",
		"Your provider will earn nothing through these proxies.",
	}
	return strings.Join(lines, "\n")
}

// RecordConfirmedHTTP records a positive active CONNECT confirmation for a
// proxy and returns any operator-facing warning lines to emit.
func (t *httpProxyTracker) RecordConfirmedHTTP(index int, key, safeLabel string) []string {
	if key == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	rec, ok := t.records[key]
	if !ok {
		rec = &httpProxyRecord{index: index, safeLabel: safeLabel}
		t.records[key] = rec
	} else {
		if index > 0 {
			rec.index = index
		}
		if safeLabel != "" {
			rec.safeLabel = safeLabel
		}
	}
	wasConfirmed := rec.verdict == httpProxyVerdictConfirmed
	rec.reachedHandshake = true
	if rec.verdict != httpProxyVerdictScheme {
		rec.verdict = httpProxyVerdictConfirmed
	}
	t.markParkedLocked(key, rec)

	now := t.now()
	var lines []string
	if !wasConfirmed {
		lines = append(lines, fmt.Sprintf("proxy %d is an HTTP proxy. URnetwork needs SOCKS5.", rec.index))
	}

	confirmedCount := 0
	httpCount := 0
	for _, r := range t.records {
		switch r.verdict {
		case httpProxyVerdictConfirmed, httpProxyVerdictHTTPReply, httpProxyVerdictScheme:
			confirmedCount++
			httpCount++
		case httpProxyVerdictNonSocks:
			httpCount++
		}
	}
	total := t.totalProxies
	if total < confirmedCount {
		total = confirmedCount
	}

	if confirmedCount > 0 {
		if !t.confirmedBlockShown {
			t.confirmedBlockShown = true
			t.lastConfirmedReminderAt = now
			lines = append(lines, formatConfirmedHTTPProxyProblemBlock(confirmedCount, total))
		} else if now.Sub(t.lastConfirmedReminderAt) >= httpProxyReminderInterval {
			t.lastConfirmedReminderAt = now
			lines = append(lines, fmt.Sprintf("reminder: %d of %d proxies are HTTP proxies. URnetwork providers only support SOCKS5 proxies.", confirmedCount, total))
		}
	}

	if t.totalProxies > 0 && httpCount >= t.totalProxies {
		if t.lastAllHTTPLogAt.IsZero() || now.Sub(t.lastAllHTTPLogAt) >= httpProxyReminderInterval {
			t.lastAllHTTPLogAt = now
			lines = append(lines, "every proxy looks like an HTTP proxy")
		}
	}

	return lines
}

// IsConfirmedHTTP reports whether key was confirmed to be an HTTP proxy via
// active CONNECT probing, an HTTP reply, or an HTTP scheme line.
func (t *httpProxyTracker) IsConfirmedHTTP(key string) bool {
	if key == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	rec, ok := t.records[key]
	if !ok {
		return false
	}
	return rec.verdict == httpProxyVerdictConfirmed ||
		rec.verdict == httpProxyVerdictHTTPReply ||
		rec.verdict == httpProxyVerdictScheme
}

// Verdict returns the cached per-run HTTP proxy verdict for key.
func (t *httpProxyTracker) Verdict(key string) httpProxyVerdict {
	if key == "" {
		return httpProxyVerdictUnknown
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if rec, ok := t.records[key]; ok {
		return rec.verdict
	}
	return httpProxyVerdictUnknown
}

// formatSilentGreetingProblemBlock builds the multi-line warning shown when
// most proxies accept TCP and then stay silent on the SOCKS5 greeting. It
// prints counts only, never proxy hosts, addresses, or credentials.
func formatSilentGreetingProblemBlock(silentCount, reachedCount int) string {
	lines := []string{
		"==== PROXY CONFIG PROBLEM ====",
		fmt.Sprintf("%d of %d proxies accepted the connection and then stayed silent.", silentCount, reachedCount),
		"most of your proxies accepted the connection and then stayed silent. This is what an HTTP proxy does when it receives a SOCKS5 handshake. URnetwork providers only support SOCKS5 proxies.",
		"HTTP proxies cannot carry provider traffic. Replace them with socks5:// (or host:port:user:pass for a SOCKS5 proxy).",
		"Your provider will earn nothing through these proxies.",
	}
	return strings.Join(lines, "\n")
}

// RecordOutcome records one SOCKS5 dial stage for a proxy and returns any
// operator-facing warning lines that should be emitted now.
func (t *httpProxyTracker) RecordOutcome(index int, key, safeLabel string, stage connect.ProxyDialStage) []string {
	if key == "" || stage == connect.ProxyDialStageUnknown {
		return nil
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	rec, ok := t.records[key]
	if !ok {
		rec = &httpProxyRecord{index: index, safeLabel: safeLabel}
		t.records[key] = rec
	} else {
		if index > 0 {
			rec.index = index
		}
		if safeLabel != "" {
			rec.safeLabel = safeLabel
		}
	}

	switch stage {
	case connect.ProxyDialStageTCPConnect:
		// TCP failed before the SOCKS5 greeting was sent.
	case connect.ProxyDialStageEstablished, connect.ProxyDialStageAuth, connect.ProxyDialStageConnect:
		rec.reachedHandshake = true
		if rec.verdict != httpProxyVerdictConfirmed && rec.verdict != httpProxyVerdictScheme {
			rec.verdict = httpProxyVerdictSocks5
		}
	case connect.ProxyDialStageGreetingSilent:
		rec.reachedHandshake = true
		if rec.verdict == httpProxyVerdictUnknown || rec.verdict == httpProxyVerdictSocks5 {
			rec.verdict = httpProxyVerdictSilent
		}
	case connect.ProxyDialStageGreetingNonSocks:
		rec.reachedHandshake = true
		if rec.verdict != httpProxyVerdictConfirmed && rec.verdict != httpProxyVerdictScheme && rec.verdict != httpProxyVerdictHTTPReply {
			rec.verdict = httpProxyVerdictNonSocks
		}
	case connect.ProxyDialStageGreetingHTTP:
		rec.reachedHandshake = true
		if rec.verdict != httpProxyVerdictConfirmed && rec.verdict != httpProxyVerdictScheme {
			rec.verdict = httpProxyVerdictHTTPReply
		}
		t.markParkedLocked(key, rec)
	}

	now := t.now()
	var lines []string

	if stage == connect.ProxyDialStageGreetingHTTP || stage == connect.ProxyDialStageGreetingNonSocks {
		if t.lastReplyLogAt.IsZero() || now.Sub(t.lastReplyLogAt) >= httpProxyReminderInterval {
			t.lastReplyLogAt = now
			if stage == connect.ProxyDialStageGreetingHTTP {
				lines = append(lines, fmt.Sprintf("proxy %d (%s) answered a SOCKS5 handshake with an HTTP reply: this is an HTTP proxy, SOCKS5 is required", rec.index, rec.safeLabel))
			} else {
				lines = append(lines, fmt.Sprintf("proxy %d (%s) answered a SOCKS5 handshake with a non-SOCKS reply: this looks like an HTTP proxy, SOCKS5 is required", rec.index, rec.safeLabel))
			}
		}
	}

	httpReplyCount := 0
	silentCount := 0
	reachedCount := 0
	for _, r := range t.records {
		if r.reachedHandshake {
			reachedCount++
		}
		switch r.verdict {
		case httpProxyVerdictHTTPReply, httpProxyVerdictNonSocks, httpProxyVerdictConfirmed, httpProxyVerdictScheme:
			httpReplyCount++
		case httpProxyVerdictSilent:
			silentCount++
		}
	}

	if t.totalProxies > 0 && httpReplyCount >= t.totalProxies {
		if t.lastAllHTTPLogAt.IsZero() || now.Sub(t.lastAllHTTPLogAt) >= httpProxyReminderInterval {
			t.lastAllHTTPLogAt = now
			lines = append(lines, "every proxy looks like an HTTP proxy")
		}
	}

	if silentCount >= httpProxySilentMinCount && reachedCount > 0 && silentCount*100 >= reachedCount*httpProxySilentMinPct {
		if !t.silentBlockShown {
			t.silentBlockShown = true
			t.lastSilentReminderAt = now
			lines = append(lines, formatSilentGreetingProblemBlock(silentCount, reachedCount))
		} else if now.Sub(t.lastSilentReminderAt) >= httpProxyReminderInterval {
			t.lastSilentReminderAt = now
			lines = append(lines, fmt.Sprintf("reminder: %d of %d proxies accepted the connection and stayed silent on the SOCKS5 handshake (likely HTTP proxies, URnetwork needs SOCKS5)", silentCount, reachedCount))
		}
	}

	return lines
}

// Stats returns the current per-run counts for HTTP replies, silent greetings,
// proxies that reached the handshake, and total configured proxies.
func (t *httpProxyTracker) Stats() (httpReplyCount, silentCount, reachedCount, totalProxies int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	totalProxies = t.totalProxies
	for _, r := range t.records {
		if r.reachedHandshake {
			reachedCount++
		}
		switch r.verdict {
		case httpProxyVerdictHTTPReply, httpProxyVerdictNonSocks, httpProxyVerdictConfirmed, httpProxyVerdictScheme:
			httpReplyCount++
		case httpProxyVerdictSilent:
			silentCount++
		}
	}
	return httpReplyCount, silentCount, reachedCount, totalProxies
}
