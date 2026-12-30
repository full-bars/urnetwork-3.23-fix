package main

import (
	"fmt"
	"time"

	"github.com/urnetwork/connect"
)

// paceForcedAfter is how long the warmup waits for the pool before it stops.
const paceForcedAfter = 60 * time.Minute

// paceCounts is the pool as the warmup line counts it: proxies only. Direct is
// not a proxy and is in none of the numbers. All three come from one registry
// pass.
func paceCounts() (up, total, connecting int) {
	pool := connect.ProxyPoolSnapshotExcluding(nil)
	up, _ = poolProxiesUp(pool)
	connecting = len(withoutDirectEntries(pool.Connecting))
	total = up + connecting + len(withoutDirectEntries(pool.Degraded)) +
		len(withoutDirectEntries(pool.Dead)) + len(withoutDirectHeld(pool.PlatformHeld))
	return
}

// poolProxiesUp is the up proxies of one pool reading, and whether direct is up.
func poolProxiesUp(pool connect.ProxyPoolSnapshot) (up int, directUp bool) {
	// Online holds the up and dropped proxies without direct
	state := directConnectionState(len(pool.Online) < pool.Up+len(pool.Degraded),
		pool.Dead, pool.Degraded, pool.Connecting, pool.PlatformHeld)
	if state == directStateUp {
		return pool.Up - 1, true
	}
	return pool.Up, false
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
