package main

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

const (
	// The STUN hosts publish TTLs of a few minutes. The standard resolver does
	// not report the TTL, so keep an address for a fixed time well below that.
	proxyIPv4STUNCacheTTL = 60 * time.Second
	// An unanswered check is usually a bad proxy, not a stale address. Look an
	// address up again early only once it is this old, so bad proxies cannot
	// force a lookup for every check.
	proxyIPv4STUNCacheMinAge = 10 * time.Second
	// One slow resolver must leave the check time for the fallback host.
	proxyIPv4STUNLookupLimit = 4 * time.Second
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
	pending map[string]*proxyIPv4STUNLookup
	now     func() time.Time
	resolve func(context.Context, string, string) ([]net.IP, error)
}

func newProxyIPv4STUNCache(now func() time.Time, resolve func(context.Context, string, string) ([]net.IP, error)) *proxyIPv4STUNCache {
	return &proxyIPv4STUNCache{
		entries: map[string]proxyIPv4STUNCacheEntry{},
		pending: map[string]*proxyIPv4STUNLookup{},
		now:     now,
		resolve: resolve,
	}
}

// proxyIPv4STUNLookup is one lookup that every caller for a host waits on. ips
// added and err are set before done is closed.
type proxyIPv4STUNLookup struct {
	done  chan struct{}
	ips   []net.IP
	added time.Time
	err   error
}

// lookup returns the address kept for host, or resolves it.
func (c *proxyIPv4STUNCache) lookup(ctx context.Context, network string, host string) ([]net.IP, error) {
	ips, _, err := c.get(ctx, network, host, proxyIPv4STUNCacheTTL)
	return ips, err
}

// refresh resolves host again unless its address was looked up moments ago. A
// check uses it before it blames a proxy for silence from a kept address.
func (c *proxyIPv4STUNCache) refresh(ctx context.Context, network string, host string) ([]net.IP, error) {
	ips, _, err := c.get(ctx, network, host, proxyIPv4STUNCacheMinAge)
	return ips, err
}

// get also returns when the address it gives was looked up.
func (c *proxyIPv4STUNCache) get(ctx context.Context, network string, host string, maxAge time.Duration) ([]net.IP, time.Time, error) {
	c.mu.Lock()
	if entry, ok := c.entries[host]; ok && c.now().Sub(entry.added) < maxAge {
		c.mu.Unlock()
		return entry.ips, entry.added, nil
	}
	shared := c.pending[host]
	if shared == nil {
		shared = &proxyIPv4STUNLookup{done: make(chan struct{})}
		c.pending[host] = shared
		// The lookup outlives the caller that started it: others may wait on it.
		lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), proxyIPv4STUNLookupLimit)
		go connect.HandleError(func() {
			defer cancel()
			ips, err := c.resolve(lookupCtx, network, host)
			c.mu.Lock()
			defer c.mu.Unlock()
			added := c.now()
			if err == nil && len(ips) > 0 {
				c.entries[host] = proxyIPv4STUNCacheEntry{ips: ips, added: added}
			}
			shared.ips, shared.added, shared.err = ips, added, err
			delete(c.pending, host)
			close(shared.done)
		})
	}
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, time.Time{}, ctx.Err()
	case <-shared.done:
		return shared.ips, shared.added, shared.err
	}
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

var defaultProxyIPv4STUNCache = newProxyIPv4STUNCache(time.Now, lookupSTUNHost)

// A STUN server under a platform domain follows the connection region.
func lookupSTUNHost(ctx context.Context, network string, host string) ([]net.IP, error) {
	if !connect.IsPlatformName(host) {
		return net.DefaultResolver.LookupIP(ctx, network, host)
	}
	addrs, err := connect.LookupPlatformNetIP(ctx, network, host)
	ips := make([]net.IP, len(addrs))
	for i, addr := range addrs {
		ips[i] = addr.AsSlice()
	}
	return ips, err
}
