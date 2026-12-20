package main

import (
	"fmt"
	"strconv"
	"strings"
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
