package main

import (
	"context"
	"time"

	"github.com/urnetwork/connect"
)

// clientIPv6LogInterval is how often a change in the counts is logged.
const clientIPv6LogInterval = 10 * time.Minute

func clientIPv6Snapshot() *SnapshotClientIPv6 {
	capable, other := connect.ClientIpv6Dials()
	proxies, direct := connect.ProxyBandwidthIpv6Lifetime()
	return &SnapshotClientIPv6{
		OK: capable.OK + other.OK,
		// A dial through a proxy that does not reach IPv6 is not a failure of
		// IPv6; /metrics still counts it.
		Failed:      capable.Failed,
		Rescued:     capable.Rescued + other.Rescued,
		Bytes:       proxies,
		DirectBytes: direct,
	}
}

// startClientIPv6Count tells connect which proxies reach IPv6 and logs the
// counts when they change.
func startClientIPv6Count(ctx context.Context) {
	connect.SetClientIpv6CapableFunc(globalProxyUDPCheck.ipv6Capable)
	go connect.HandleError(func() {
		ticker := time.NewTicker(clientIPv6LogInterval)
		defer ticker.Stop()
		var last SnapshotClientIPv6
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			now := *clientIPv6Snapshot()
			// Log dial changes only; bytes move all the time.
			now.Bytes, now.DirectBytes = 0, 0
			if now != last {
				last = now
				tlog("[ipv6][client] dials through proxies: ok=%d failed=%d rescued=%d\n", now.OK, now.Failed, now.Rescued)
			}
		}
	})
}

func (self *proxyUDPCheckStore) ipv6Capable(key string) bool {
	self.mu.Lock()
	defer self.mu.Unlock()
	entry := self.cachedEntryLocked(key)
	return entry != nil && !entry.ipv6.At.IsZero() && entry.ipv6.retain(time.Now()) && entry.ipv6.Status == proxyIPv6Yes
}
