package urnettools

import (
	"fmt"
	"strings"
)

// proxyPool is the proxy row of the status block in the terms the owner
// approved: how many proxies are connected, how many are not connected split
// into its parts, and how many proxies that worked before the restart are not
// back yet. Direct is never a proxy: it is named beside the connected count and
// is in none of the numbers.
type proxyPool struct {
	Connected    int
	Direct       string
	NotConnected int
	Parts        []string
}

// proxyPoolBreakdown summarizes the proxy counters. A zero part is omitted
// (including dead) and NotConnected is the exact sum of the parts listed, so
// the line can never disagree with itself.
func proxyPoolBreakdown(p SnapshotProxies) proxyPool {
	b := proxyPool{Connected: p.Up, Direct: p.DirectState}
	add := func(n int, label string) {
		if n <= 0 {
			return
		}
		b.NotConnected += n
		b.Parts = append(b.Parts, fmt.Sprintf("%d %s", n, label))
	}
	add(p.Connecting-p.LoginFailing-p.ReconnectWait, "connecting")
	add(p.ReconnectWait, "waiting to reconnect")
	add(p.LoginFailing, "failing to log in")
	add(p.Held, "held by the platform")
	add(p.Degraded, "dropped")
	add(p.Dead, "dead")
	return b
}

// ConnectedLine renders the first line of the proxy block: "528 connected".
func (b proxyPool) ConnectedLine() string {
	line := fmt.Sprintf("%d connected", b.Connected)
	switch b.Direct {
	case "", "none":
	case "up":
		line += ", plus direct"
	default:
		line += ", direct " + b.Direct
	}
	return line
}

// NotConnectedLine renders the second line: "205 not connected: 189
// connecting, 15 held by the platform, 1 dropped". It is empty when nothing
// is not connected, so the line is omitted.
func (b proxyPool) NotConnectedLine() string {
	segs := b.NotConnectedSegments()
	if len(segs) == 0 {
		return ""
	}
	return strings.Join(segs, ", ")
}

// NotConnectedSegments is NotConnectedLine split at the ", " boundaries so a
// narrow terminal wraps between parts, never inside "1 dropped".
func (b proxyPool) NotConnectedSegments() []string {
	if b.NotConnected == 0 || len(b.Parts) == 0 {
		return nil
	}
	segs := make([]string, 0, len(b.Parts))
	segs = append(segs, fmt.Sprintf("%d not connected: %s", b.NotConnected, b.Parts[0]))
	return append(segs, b.Parts[1:]...)
}

// NotBackYetLine renders the third line: "Of the proxies that worked before
// the restart, 71 are not back yet". It is empty when the count is zero.
func NotBackYetLine(n int) string {
	if n <= 0 {
		return ""
	}
	verb := "are"
	if n == 1 {
		verb = "is"
	}
	return fmt.Sprintf("Of the proxies that worked before the restart, %d %s not back yet", n, verb)
}

// NotBackYetShort is the compact form for top and the one-line status
// summary, keeping the same meaning without the full sentence.
func NotBackYetShort(n int) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf("%d not back yet", n)
}
