package connect

import (
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMetricsCacheFreshness(t *testing.T) {
	c := &metricsCache{}
	now := time.Unix(1000, 0)
	if _, ok := c.fresh(now, 15*time.Second); ok {
		t.Fatal("an empty cache returned a body")
	}
	c.store(now, "body")
	for _, tc := range []struct {
		after time.Duration
		want  bool
	}{{0, true}, {14 * time.Second, true}, {15 * time.Second, false}, {time.Minute, false}, {-time.Second, false}} {
		if _, ok := c.fresh(now.Add(tc.after), 15*time.Second); ok != tc.want {
			t.Errorf("fresh after %v = %v, want %v", tc.after, ok, tc.want)
		}
	}
}

func scrapeOnce(t *testing.T) string {
	t.Helper()
	rec := httptest.NewRecorder()
	PrometheusHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	return rec.Body.String()
}

// With the cache on, scrapes inside the TTL return the same render, concurrent
// scrapes share one render, and turning the cache off renders fresh again.
func TestPrometheusHandlerUsesCache(t *testing.T) {
	renders := 0
	SetExtraMetricsProvider(func() string { renders++; return "urnet_test_cache_render " + strings.Repeat("1", renders) + "\n" })
	SetMetricsCacheTTLFunc(func() time.Duration { return time.Hour })
	globalMetricsCache.mu.Lock()
	globalMetricsCache.body = ""
	globalMetricsCache.mu.Unlock()
	defer func() { SetExtraMetricsProvider(nil); SetMetricsCacheTTLFunc(nil) }()

	first := scrapeOnce(t)
	var wg sync.WaitGroup
	bodies := make([]string, 8)
	for i := range bodies {
		wg.Add(1)
		go func() { defer wg.Done(); bodies[i] = scrapeOnce(t) }()
	}
	wg.Wait()
	for i, b := range bodies {
		if b != first {
			t.Fatalf("scrape %d differs from the cached render", i)
		}
	}
	if renders != 1 {
		t.Fatalf("rendered %d times for 9 scrapes, want 1", renders)
	}
	SetMetricsCacheTTLFunc(func() time.Duration { return 0 })
	if again := scrapeOnce(t); again == first || renders != 2 {
		t.Fatalf("with the cache off the scrape was not rendered again (renders=%d)", renders)
	}
}
