package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/connect"
)

// healthVerdictAttentionDownPct: how much of the pool may be down before
// the plain-sentence health verdict reads "needs attention" (percent).
const healthVerdictAttentionDownPct = 10

// proxiesServingUnknown is the serving count of a caller that knows clients are
// connected but not through how many proxies.
const proxiesServingUnknown = -1

// heldVerdictClause says that some slots wait on the platform's concurrent
// client limit. That is a hold the platform set, so it is not a proxy fault,
// and the operator should not go looking at the proxies.
func heldVerdictClause(held, total int, earliest time.Time) string {
	until := ""
	if !earliest.IsZero() {
		until = fmt.Sprintf(", the first lifts at %s", earliest.Local().Format("15:04"))
	}
	return fmt.Sprintf("%d of %d on a platform client limit hold (not a proxy fault%s)", held, total, until)
}

// earliestHold returns the soonest retry time of the held slots, or the zero
// time with none.
func earliestHold(held []connect.HeldProxy) time.Time {
	var first time.Time
	for _, h := range held {
		if first.IsZero() || h.Until.Before(first) {
			first = h.Until
		}
	}
	return first
}

// proxyHealthVerdict builds the one-line plain-sentence verdict of the health
// heartbeat, checked in severity order. Held, connecting and parked slots count
// in the total and are named in the line, so a pool never reads as "all proxies
// up" while any are not, and a fully held pool never reads as a failure of the
// proxies.
//
// Serving means a client session RIGHT NOW (serving != 0), not billable-today,
// so a box that is quiet after the midnight reset reads idle rather than
// unhealthy. One serving proxy says nothing about the others, so the line
// gives the count.
func proxyHealthVerdict(uptime, confirmDelay time.Duration, counts proxyHealthDisplayCounts, earliest time.Time) string {
	up, dead, degraded, held := counts.up, counts.dead, counts.degraded, counts.held
	down := dead + degraded
	waiting := counts.connecting + counts.parked + counts.loginFailing
	total := up + down + held + waiting
	heldNote := ""
	if held > 0 {
		heldNote = heldVerdictClause(held, total, earliest)
	}
	var waitingParts []string
	if counts.connecting > 0 {
		waitingParts = append(waitingParts, fmt.Sprintf("%d connecting", counts.connecting))
	}
	if counts.loginFailing > 0 {
		waitingParts = append(waitingParts, fmt.Sprintf("%d failing to log in", counts.loginFailing))
	}
	if counts.parked > 0 {
		waitingParts = append(waitingParts, fmt.Sprintf("%d waiting to reconnect", counts.parked))
	}
	waitingNote := strings.Join(waitingParts, ", ")
	// trailing adds the sentences about slots that are neither up nor down
	trailing := func(line string) string {
		if waiting > 0 {
			line += " " + waitingNote + "."
		}
		if held > 0 {
			line += " " + capitalFirst(heldNote) + "."
		}
		return line
	}
	const prefix = "❤️ [health] Verdict: "
	switch {
	case uptime < confirmDelay:
		return trailing(fmt.Sprintf("%sstarting up — %d of %d proxies up so far; failures are not judged until the first %s have passed.",
			prefix, up, total, roundDur(confirmDelay)))
	case up == 0 && held > 0 && down == 0 && waiting == 0:
		return fmt.Sprintf("%sheld — all %d proxies are on a platform client limit hold (not a proxy fault)%s; nothing can earn until it lifts.",
			prefix, total, untilSuffix(earliest))
	case up == 0 && down == 0 && waiting > 0:
		line := fmt.Sprintf("%sreconnecting — none of the %d proxies is up yet, %s; nothing can earn until one is.",
			prefix, total, waitingNote)
		if held > 0 {
			line += " " + capitalFirst(heldNote) + "."
		}
		return line
	case up == 0:
		return trailing(fmt.Sprintf("%sdown — none of the %d proxies is up; nothing can earn.", prefix, total))
	case down == 0 && waiting == 0 && counts.serving != 0:
		serving := "clients connected now"
		if counts.serving > 0 {
			serving = fmt.Sprintf("%d serving a client now", counts.serving)
		}
		if held > 0 {
			return fmt.Sprintf("%shealthy — %d of %d proxies up, %s, %s.", prefix, up, total, serving, heldNote)
		}
		return fmt.Sprintf("%shealthy — all %d proxies up, %s.", prefix, total, serving)
	case down == 0 && waiting == 0:
		if held > 0 {
			return fmt.Sprintf("%shealthy but idle — %d of %d proxies up, no customer traffic right now, %s.", prefix, up, total, heldNote)
		}
		return fmt.Sprintf("%shealthy but idle — all %d proxies up, no customer traffic right now.", prefix, total)
	case waiting*100 >= total*healthVerdictAttentionDownPct && down*100 < total*healthVerdictAttentionDownPct:
		line := fmt.Sprintf("%sreconnecting — only %d of %d proxies up, %s", prefix, up, total, waitingNote)
		if down > 0 {
			line += fmt.Sprintf(", %d down", down)
		}
		line += "."
		if held > 0 {
			line += " " + capitalFirst(heldNote) + "."
		}
		return line
	case down == 0:
		line := fmt.Sprintf("%smostly healthy — %d of %d proxies up, %s.", prefix, up, total, waitingNote)
		if held > 0 {
			line += " " + capitalFirst(heldNote) + "."
		}
		return line
	case down*100 >= total*healthVerdictAttentionDownPct:
		return trailing(fmt.Sprintf("%sneeds attention — only %d of %d proxies up, %d down (%d dead, %d failing).",
			prefix, up, total, down, dead, degraded))
	default:
		return trailing(fmt.Sprintf("%smostly healthy — %d of %d proxies up, %d down (%d dead, %d failing); see the lists above.",
			prefix, up, total, down, dead, degraded))
	}
}

// extenderBlockedAfter is how long tcp 443 must stay blocked before the main
// verdict says so. A shorter block is usually a restart race.
const extenderBlockedAfter = 15 * time.Minute

// extenderBlockedClause is the clause the main health verdict gets when the
// extender is on and tcp 443 has been blocked for more than 15 minutes, for
// example "Extender not listed: tcp 443 held by nginx for 1h20m." It is empty
// otherwise, and always empty when the extender is off.
func extenderBlockedClause(reading extenderControlReading, now time.Time) string {
	if !reading.Known || !reading.Running || reading.TcpBlockedSinceMs <= 0 {
		return ""
	}
	blocked := now.Sub(time.UnixMilli(reading.TcpBlockedSinceMs))
	if blocked <= extenderBlockedAfter {
		return ""
	}
	who := "blocked"
	if reading.TcpHolder != "" {
		who = "held by " + reading.TcpHolder
	}
	minutes := int(blocked.Round(time.Minute) / time.Minute)
	span := fmt.Sprintf("%dm", minutes)
	if minutes >= 60 {
		span = fmt.Sprintf("%dh%02dm", minutes/60, minutes%60)
	}
	if extenderReadingWebRtcOffering(reading) {
		return fmt.Sprintf("Extender on webrtc: tcp 443 %s for %s.", who, span)
	}
	return fmt.Sprintf("Extender not listed: tcp 443 %s for %s.", who, span)
}

// withExtenderClause appends the blocked-port clause to the verdict. A node with
// no proxies has no verdict, so the clause gets a line of its own there.
func withExtenderClause(verdict, clause string) string {
	switch {
	case clause == "":
		return verdict
	case verdict == "":
		return "❤️ [health] " + clause
	}
	return verdict + " " + clause
}

func untilSuffix(earliest time.Time) string {
	if earliest.IsZero() {
		return ""
	}
	return fmt.Sprintf(", the first lifts at %s", earliest.Local().Format("15:04"))
}

func capitalFirst(s string) string {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return s
	}
	return string(s[0]-32) + s[1:]
}

// countHeldHealth counts the proxy slots the health map reports as held. The
// direct slot is not a proxy and is not counted.
func countHeldHealth(health map[string]connect.ProxyHealthStatus) int {
	n := 0
	for key, h := range health {
		if h.Health == "held" && !isDirectAddr(key) {
			n++
		}
	}
	return n
}
