package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// liveCountsTimeout bounds one question to the running provider, so a stuck
// provider cannot hang `proxy summary` or freeze `proxy activity`.
const liveCountsTimeout = 5 * time.Second

// liveProxyCounts asks the running provider for its pool, the same snapshot
// `status` shows. The state files are not read for counts: they only say what
// was true when the provider last wrote them.
func liveProxyCounts() (SnapshotProxies, time.Time, error) {
	path, err := controlSocketPath()
	if err != nil {
		return SnapshotProxies{}, time.Time{}, err
	}
	// a socket that does not exist is the same answer on every platform
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return SnapshotProxies{}, time.Time{}, errNoProvider
	}
	resp, err := dialControlSocketTimeout(controlRequest{Cmd: "snapshot"}, liveCountsTimeout)
	if err != nil {
		return SnapshotProxies{}, time.Time{}, err
	}
	if !resp.OK || resp.Snapshot == nil {
		return SnapshotProxies{}, time.Time{}, fmt.Errorf("no snapshot in the reply %s", resp.Error)
	}
	return resp.Snapshot.Proxies, resp.Snapshot.StartedAt, nil
}

// trafficRow is one proxy of the traffic table.
type trafficRow struct {
	id, addr, age, bill, total string
	clients                    int
}

// activeProxiesFromTable reads the proxies with clients from
// proxy_traffic.state. The provider writes it once per heartbeat, so right after
// a restart it is still the previous run's: current is false then, and no row is
// returned. since is the running provider's start, zero when it does not say.
// Direct is not a proxy and a row that was cut off is skipped.
func activeProxiesFromTable(data string, since time.Time) (active []trafficRow, written time.Time, current bool) {
	for _, line := range strings.Split(data, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "Updated: "); ok {
			written, _ = time.Parse(time.RFC3339, value)
			break
		}
	}
	// the header has whole seconds
	if written.IsZero() || written.Before(since.Truncate(time.Second)) {
		return nil, written, false
	}
	for _, line := range strings.Split(data, "\n") {
		if !strings.Contains(line, "proxy[") || strings.Contains(line, "PROXY ID") {
			continue
		}
		// | proxy[42] | 192.0.2.1:1080 | 2 | 5m | 10 MB / 20 MB | 100 MB / 200 MB |
		parts := strings.Split(line, "|")
		if len(parts) < 7 {
			continue
		}
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
		}
		row := trafficRow{id: parts[1], addr: parts[2], age: parts[4], bill: parts[5], total: parts[6]}
		fmt.Sscanf(parts[3], "%d", &row.clients)
		if row.clients > 0 && !isDirectAddr(row.addr) {
			active = append(active, row)
		}
	}
	return active, written, true
}

// liveCountsUnavailable says why there are no counts.
func liveCountsUnavailable(err error) string {
	if errors.Is(err, errNoProvider) {
		return "the provider is not running"
	}
	return "the provider did not answer: " + strings.TrimSpace(err.Error())
}

// proxySummaryCounts renders the count lines of `proxy summary`. The total is
// the sum of the lines under it. Direct is not a proxy and is named apart.
func proxySummaryCounts(px SnapshotProxies, err error) string {
	if err != nil {
		return fmt.Sprintf("  Live counts:        n/a (%s)\n", liveCountsUnavailable(err))
	}
	var b strings.Builder
	line := func(label string, n int) {
		fmt.Fprintf(&b, "  %-19s %d\n", label, n)
	}
	line("Total proxies:", px.Up+px.Connecting+px.Degraded+px.Dead+px.Held+px.Parked)
	line("Up:", px.Up)
	line("Connecting:", px.Connecting-px.LoginFailing-px.ReconnectWait)
	line("Waiting to retry:", px.ReconnectWait)
	line("Failing to log in:", px.LoginFailing)
	line("Dropped:", px.Degraded)
	line("Dead:", px.Dead)
	line("Held by platform:", px.Held)
	line("Held by trim cap:", px.Parked)
	if px.DirectState != "" && px.DirectState != directStateNone {
		fmt.Fprintf(&b, "  %-19s %s\n", "Direct:", px.DirectState)
	}
	return b.String()
}

// proxyActivityCounts renders the count line of `proxy activity`.
func proxyActivityCounts(px SnapshotProxies, err error) string {
	if err != nil {
		return "Proxy counts: n/a (" + liveCountsUnavailable(err) + ")"
	}
	return fmt.Sprintf("Up: %d | Connecting: %d | Waiting to retry: %d | Login failing: %d | Dropped: %d | Dead: %d | Held by platform: %d | Held by trim cap: %d",
		px.Up, px.Connecting-px.LoginFailing-px.ReconnectWait, px.ReconnectWait, px.LoginFailing, px.Degraded, px.Dead, px.Held, px.Parked)
}
