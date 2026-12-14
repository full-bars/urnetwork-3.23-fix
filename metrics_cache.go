package connect

import (
	"sync"
	"time"
)

// metrics_cache.go keeps the last rendered scrape for a few seconds. A scrape of a
// host with thousands of proxies is expensive, and several scrapers or retries
// within a few seconds would each pay for a full render. A value in the cache is
// at most the TTL old, which rate() over a window of a minute or more does not
// notice. The TTL is zero (off) until the provider sets it.

// DefaultMetricsCacheSeconds is the TTL the provider uses when the operator has
// not set one.
const DefaultMetricsCacheSeconds = 15

var (
	metricsCacheMu    sync.Mutex
	metricsCacheTTLFn = func() time.Duration { return 0 }
)

// SetMetricsCacheTTLFunc sets where the handler reads the cache TTL at each
// scrape. A zero or negative duration turns the cache off.
func SetMetricsCacheTTLFunc(fn func() time.Duration) {
	if fn == nil {
		fn = func() time.Duration { return 0 }
	}
	metricsCacheMu.Lock()
	metricsCacheTTLFn = fn
	metricsCacheMu.Unlock()
}

func metricsCacheTTL() time.Duration {
	metricsCacheMu.Lock()
	fn := metricsCacheTTLFn
	metricsCacheMu.Unlock()
	return fn()
}

type metricsCache struct {
	mu   sync.Mutex // held for a whole render, so concurrent scrapes share it
	at   time.Time
	body string
}

var globalMetricsCache = &metricsCache{}

// fresh returns the cached body when it is younger than ttl. The caller holds mu.
func (c *metricsCache) fresh(now time.Time, ttl time.Duration) (string, bool) {
	if c.body == "" || now.Before(c.at) || now.Sub(c.at) >= ttl {
		return "", false
	}
	return c.body, true
}

// store keeps a rendered body. The caller holds mu.
func (c *metricsCache) store(now time.Time, body string) {
	c.at, c.body = now, body
}

// invalidate drops any cached body so re-enabling the cache renders fresh.
func (c *metricsCache) invalidate() {
	c.mu.Lock()
	c.at = time.Time{}
	c.body = ""
	c.mu.Unlock()
}
