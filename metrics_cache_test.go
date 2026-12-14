package connect

import (
	"bytes"
	"net/http"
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

type blockingResponseWriter struct {
	header  http.Header
	buf     bytes.Buffer
	once    sync.Once
	writing chan struct{}
	release chan struct{}
}

func newBlockingResponseWriter() *blockingResponseWriter {
	return &blockingResponseWriter{
		header:  make(http.Header),
		writing: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (w *blockingResponseWriter) Header() http.Header        { return w.header }
func (w *blockingResponseWriter) WriteHeader(statusCode int) {}
func (w *blockingResponseWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.writing) })
	<-w.release
	return w.buf.Write(p)
}

// A slow or stalled client reading the response must not keep the cache mutex
// locked and block other scrapes, on either a cache miss or a cache hit.
func TestPrometheusHandlerReleasesCacheLockBeforeWrite(t *testing.T) {
	renders := 0
	SetExtraMetricsProvider(func() string { renders++; return "urnet_test_cache_block 1\n" })
	SetMetricsCacheTTLFunc(func() time.Duration { return time.Hour })
	globalMetricsCache.mu.Lock()
	globalMetricsCache.body = ""
	globalMetricsCache.mu.Unlock()
	defer func() { SetExtraMetricsProvider(nil); SetMetricsCacheTTLFunc(nil) }()

	// Cache miss path: scrape 1 renders and blocks while writing.
	w1 := newBlockingResponseWriter()
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		PrometheusHandler().ServeHTTP(w1, httptest.NewRequest("GET", "/metrics", nil))
	}()
	<-w1.writing
	if !globalMetricsCache.mu.TryLock() {
		close(w1.release)
		<-done1
		t.Fatal("cache mutex was held while writing a newly rendered response")
	}
	globalMetricsCache.mu.Unlock()

	second := scrapeOnce(t)
	close(w1.release)
	<-done1
	if w1.buf.String() != second {
		t.Fatal("second scrape body differs from first scrape body")
	}
	if renders != 1 {
		t.Fatalf("rendered %d times, want 1", renders)
	}

	// Cache hit path: scrape 3 hits the cache and blocks while writing.
	w3 := newBlockingResponseWriter()
	done3 := make(chan struct{})
	go func() {
		defer close(done3)
		PrometheusHandler().ServeHTTP(w3, httptest.NewRequest("GET", "/metrics", nil))
	}()
	<-w3.writing
	if !globalMetricsCache.mu.TryLock() {
		close(w3.release)
		<-done3
		t.Fatal("cache mutex was held while writing a cached response")
	}
	globalMetricsCache.mu.Unlock()

	fourth := scrapeOnce(t)
	close(w3.release)
	<-done3
	if fourth != second || w3.buf.String() != second {
		t.Fatal("cached scrape bodies differ")
	}
	if renders != 1 {
		t.Fatalf("rendered %d times after cache hits, want 1", renders)
	}
}

// Disabling the cache must drop any retained body so re-enabling it later
// renders fresh instead of serving a pre-disable snapshot, while ttl == 0
// still renders every request.
func TestPrometheusHandlerInvalidatesCacheWhenDisabled(t *testing.T) {
	renders := 0
	SetExtraMetricsProvider(func() string {
		renders++
		return "urnet_test_cache_disable " + strings.Repeat("1", renders) + "\n"
	})
	SetMetricsCacheTTLFunc(func() time.Duration { return time.Hour })
	globalMetricsCache.mu.Lock()
	globalMetricsCache.body = ""
	globalMetricsCache.mu.Unlock()
	defer func() { SetExtraMetricsProvider(nil); SetMetricsCacheTTLFunc(nil) }()

	first := scrapeOnce(t)
	if renders != 1 {
		t.Fatalf("initial renders = %d, want 1", renders)
	}

	SetMetricsCacheTTLFunc(func() time.Duration { return 0 })
	second := scrapeOnce(t)
	third := scrapeOnce(t)
	if renders != 3 || second == first || third == second {
		t.Fatalf("uncached scrapes did not render every request (renders=%d)", renders)
	}

	SetMetricsCacheTTLFunc(func() time.Duration { return time.Hour })
	fourth := scrapeOnce(t)
	if renders != 4 || fourth == first {
		t.Fatalf("re-enabling cache served a stale pre-disable body (renders=%d)", renders)
	}
}
