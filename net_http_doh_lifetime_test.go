package connect

// A lookup's hold on the cache's lifetime: it lets go on return, and Close
// still ends a lookup under way.

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
	"weak"
)

type testDohCallerKey struct{}

type testDohCallerValue struct {
	name [64]byte
}

// A lookup registers on the cache's lifetime so Close ends it. It must let go
// when it returns: a name that keeps failing is asked again and again, and each
// registration would keep its caller's context until Close.
func TestDohLookupLetsGoOfTheCacheLifetime(t *testing.T) {
	cache := NewDohCache(testDohAnswerSettings(DohFormatWire, testDohAnswerFirstUrl))
	defer cache.Close()
	cache.httpClient.Transport = testDohRoundTripper(func(request *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("the server is away")
	})
	lookup := func() weak.Pointer[testDohCallerValue] {
		value := &testDohCallerValue{}
		ctx := context.WithValue(context.Background(), testDohCallerKey{}, value)
		cache.QueryResult(ctx, "A", "page.example")
		return weak.Make(value)
	}
	values := []weak.Pointer[testDohCallerValue]{}
	for range 8 {
		values = append(values, lookup())
	}
	// the request goroutines of the last lookup end on their own
	held := len(values)
	for deadline := time.Now().Add(5 * time.Second); 0 < held && time.Now().Before(deadline); {
		runtime.GC()
		held = 0
		for _, value := range values {
			if value.Value() != nil {
				held += 1
			}
		}
		runtime.Gosched()
	}
	if held != 0 {
		t.Errorf("%d of %d callers' contexts are still held by the open cache", held, len(values))
	}
}

// Guard: Close still ends a lookup under way.
func TestDohCacheCloseEndsALiveLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := NewDohCache(testDohAnswerSettings(DohFormatWire, testDohAnswerFirstUrl))
		cache.httpClient.Transport = testDohRoundTripper(func(request *http.Request) (*http.Response, error) {
			<-request.Context().Done()
			return nil, request.Context().Err()
		})
		done := make(chan struct{})
		start := time.Now()
		go func() {
			defer close(done)
			cache.QueryResult(context.Background(), "A", "page.example")
		}()
		synctest.Wait()
		cache.Close()
		<-done
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("the lookup ran on for %s after Close", elapsed)
		}
	})
}
