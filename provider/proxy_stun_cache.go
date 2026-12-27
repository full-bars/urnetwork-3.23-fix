package main

import (
	"context"
	"net"
	"sync"
	"time"
)

const (
	// The STUN hosts publish TTLs of a few minutes. The standard resolver does
	// not report the TTL, so keep an address for a fixed time well below that.
	proxyIPv4STUNCacheTTL = 60 * time.Second
	// An unanswered check is usually a bad proxy, not a stale address. Drop an
	// address early only once it is this old, so bad proxies cannot force a
	// lookup for every check.
	proxyIPv4STUNCacheMinAge = 10 * time.Second
)

type proxyIPv4STUNCacheEntry struct {
	ips   []net.IP
	added time.Time
}

// proxyIPv4STUNCache keeps the IPv4 addresses of the STUN hosts for the proxy
// UDP checks. Failed lookups are not kept.
type proxyIPv4STUNCache struct {
	mu      sync.Mutex
	entries map[string]proxyIPv4STUNCacheEntry
	now     func() time.Time
	resolve func(context.Context, string, string) ([]net.IP, error)
}

func newProxyIPv4STUNCache(now func() time.Time, resolve func(context.Context, string, string) ([]net.IP, error)) *proxyIPv4STUNCache {
	return &proxyIPv4STUNCache{
		entries: map[string]proxyIPv4STUNCacheEntry{},
		now:     now,
		resolve: resolve,
	}
}

func (c *proxyIPv4STUNCache) lookup(ctx context.Context, network string, host string) ([]net.IP, error) {
	c.mu.Lock()
	entry, ok := c.entries[host]
	c.mu.Unlock()
	if ok && c.now().Sub(entry.added) < proxyIPv4STUNCacheTTL {
		return entry.ips, nil
	}
	ips, err := c.resolve(ctx, network, host)
	if err != nil || len(ips) == 0 {
		return ips, err
	}
	c.mu.Lock()
	c.entries[host] = proxyIPv4STUNCacheEntry{ips: ips, added: c.now()}
	c.mu.Unlock()
	return ips, nil
}

// forget drops the address of a "host:port" server that did not answer.
func (c *proxyIPv4STUNCache) forget(server string) {
	host, _, err := net.SplitHostPort(server)
	if err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[host]; ok && c.now().Sub(entry.added) >= proxyIPv4STUNCacheMinAge {
		delete(c.entries, host)
	}
}

var defaultProxyIPv4STUNCache = newProxyIPv4STUNCache(time.Now, net.DefaultResolver.LookupIP)
