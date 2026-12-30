package main

import (
	"fmt"
	"time"

	"github.com/urnetwork/connect"
)

// pluralCount renders "1 connection" / "2 connections".
func pluralCount(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}

// healthWindowLabel names the heartbeat interval for the "Last ..." line. It
// uses the real configured interval, in whole minutes when it is one.
func healthWindowLabel(interval time.Duration) string {
	seconds := int64(interval / time.Second)
	if seconds >= 60 && seconds%60 == 0 {
		minutes := seconds / 60
		if minutes == 1 {
			return "Last 1 minute"
		}
		return fmt.Sprintf("Last %d minutes", minutes)
	}
	if seconds == 1 {
		return "Last 1 second"
	}
	return fmt.Sprintf("Last %d seconds", seconds)
}

// proxiesConnectedNowLine names the live proxy identities with a platform
// transport and says whether the native direct connection is up. The direct
// connection is never counted as a proxy.
func proxiesConnectedNowLine(proxies int, direct bool) string {
	directNote := ", no direct"
	if direct {
		directNote = ", plus direct"
	}
	return fmt.Sprintf("❤️ [health] Proxies connected now: %d%s", proxies, directNote)
}

// directDownLine says why the native direct connection is not up, with the same
// failure counts and last error the proxy lists print. It is empty while direct
// is up or connecting, or when there is none.
func directDownLine(report connect.ProxyHealthReport) string {
	for _, entries := range [][]string{report.Dead, report.Degraded} {
		for _, entry := range entries {
			if isDirectAddr(entry) {
				return "❤️ [health] Direct connection is down: " + entry
			}
		}
	}
	for _, held := range report.Held {
		if isDirectAddr(held.Entry) {
			return "❤️ [health] Direct connection is on a platform client limit hold until " + held.Until.Local().Format("15:04")
		}
	}
	return ""
}

// proxyEventLines renders the proxy connection and disconnection event counts:
// the events since the previous heartbeat and the events since process start.
// A first connection counts as a connection; a never-connected proxy that turns
// dead is not a disconnection. The direct connection is excluded from both.
func proxyEventLines(interval time.Duration, connections, disconnections, lifetimeConnections, lifetimeDisconnections int) (windowLine, restartLine string) {
	windowLine = fmt.Sprintf("❤️ [health] %s: %s, %s",
		healthWindowLabel(interval),
		pluralCount(connections, "proxy connection", "proxy connections"),
		pluralCount(disconnections, "disconnection", "disconnections"))
	restartLine = fmt.Sprintf("❤️ [health] Since restart: %s, %s",
		pluralCount(lifetimeConnections, "proxy connection", "proxy connections"),
		pluralCount(lifetimeDisconnections, "disconnection", "disconnections"))
	return
}

// trafficServingNowLine names how many proxies carry a client right now. The
// direct connection is only mentioned when it has a client now.
func trafficServingNowLine(proxies int, direct bool) string {
	line := fmt.Sprintf("📈 [traffic] Proxies serving a client now: %d", proxies)
	if direct {
		line += ", plus direct"
	}
	return line
}

// directServing reports whether the native direct slot has a client right now.
func directServing(bw map[string]*connect.ProxyBandwidth) bool {
	for key, b := range bw {
		if isDirectAddr(key) && b != nil && b.Clients.Load() > 0 {
			return true
		}
	}
	return false
}

// healthSummaryLine builds the main heartbeat line. Proxy counts are named on
// their own line by proxiesConnectedNowLine.
func healthSummaryLine(uptime, profile string, heapMiB, sysMiB uint64, goroutines int, connections int64, dnsFailures uint64) string {
	line := fmt.Sprintf("❤️ [health] uptime=%s profile=%s heap=%dMiB sys=%dMiB goroutines=%d connections=%d",
		uptime, profile, heapMiB, sysMiB, goroutines, connections)
	if dnsFailures > 0 {
		line += fmt.Sprintf(" dns_failures=%d", dnsFailures)
	}
	return line
}

// formatProxyHealthSummaryLine builds the [health][proxies] summary line. The
// transition events are reported on their own lines by proxyEventLines.
func formatProxyHealthSummaryLine(counts proxyHealthDisplayCounts, sinceStart string) string {
	return fmt.Sprintf("❤️ [health][proxies] up=%d dead=%d degraded=%d held=%d connecting=%d parked=%d login_failing=%d (since-start %s)",
		counts.up, counts.dead, counts.degraded, counts.held, counts.connecting, counts.parked, counts.loginFailing, sinceStart)
}

// formatTrafficTotalLine builds the [traffic] total line. Proxies serving a
// client are named on their own line by trafficServingNowLine.
func formatTrafficTotalLine(rx, tx string, clients int64, billableToday, earning, peakRx, peakTx string) string {
	return fmt.Sprintf("📈 [traffic] total rx=%s tx=%s clients=%d billable_today=%s earning=%s peak_rx=%s peak_tx=%s",
		rx, tx, clients, billableToday, earning, peakRx, peakTx)
}
