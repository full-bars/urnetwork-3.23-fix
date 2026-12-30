package main

import (
	"fmt"
	"time"

	"github.com/urnetwork/connect"
)

// paceForcedAfter is how long the warmup waits for the pool before it stops.
const paceForcedAfter = 60 * time.Minute

// paceCounts is the pool as the warmup line counts it: proxies only. Direct is
// not a proxy and is in none of the numbers.
func paceCounts() (up, total, connecting int) {
	up, _, _, _, connectingEntries := connect.ProxyHealthSnapshot()
	total = connect.ProxyHealthCount()
	if direct, ok := connect.ProxyHealthByKey()["direct"]; ok {
		total--
		if direct.Health == "up" {
			up--
		}
	}
	return up, total, len(withoutDirectEntries(connectingEntries))
}

// paceLine is one warmup progress line, and whether the warmup ends with it.
// The warmup ending says nothing about the proxies that are not up, so the line
// counts them. The percent is rounded down: 100% means every proxy.
func paceLine(up, total, connecting int, elapsed time.Duration) (line string, over bool) {
	if total < 5 {
		return fmt.Sprintf("✓ warmup over: a pool under 5 proxies is not waited for, %d of %d up", up, total), true
	}
	rest := max(total-up-connecting, 0)
	state := fmt.Sprintf("%d/%d up (%d%%), %d connecting, %d down or held",
		up, total, up*100/total, connecting, rest)
	switch {
	case elapsed > paceForcedAfter:
		return "⚠ warmup over at the 60m time limit: " + state, true
	case up*2 < total && connecting > 10:
		return "⚠ warmup: " + state, false
	case up*10 > total*9 && connecting < 5:
		return "✓ warmup over: " + state, true
	}
	return "warmup: " + state, false
}
