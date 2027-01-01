package connect

// The moment a cached answer is due (DohResult.pruneTime), which the cache's
// prune timer goes by, and the timer's life (net_http_doh_cache_prune.go).

import (
	"net/http"
	"net/netip"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	"golang.org/x/net/dns/dnsmessage"
)

// For every shape of answer the cache keeps, and the degenerate ones besides,
// an answer is due at a moment exactly when it is neither Valid nor
// staleUsable then.
func TestDohResultPruneTimeIsWhenNeitherValidNorStaleUsable(t *testing.T) {
	storeTime := time.Now()
	missExpiration := 300 * time.Second
	addrs := func(ttls ...time.Duration) map[netip.Addr]time.Time {
		expirations := map[netip.Addr]time.Time{}
		for i, ttl := range ttls {
			expirations[netip.AddrFrom4([4]byte{192, 0, 2, byte(i + 1)})] = storeTime.Add(ttl)
		}
		return expirations
	}
	offsets := []time.Duration{0, 30 * time.Second, 60 * time.Second, dohStaleServeBound, missExpiration, 600 * time.Second, 900 * time.Second}
	for _, c := range []struct {
		label  string
		result *DohResult
	}{
		{"addresses", &DohResult{Time: storeTime, AddrExpirations: addrs(60*time.Second, 600*time.Second)}},
		{"one short address", &DohResult{Time: storeTime, AddrExpirations: addrs(30 * time.Second)}},
		{"one long address", &DohResult{Time: storeTime, AddrExpirations: addrs(900 * time.Second)}},
		{"fallback address", &DohResult{Time: storeTime, AddrExpirations: addrs(60 * time.Second), HardExpiration: storeTime.Add(60 * time.Second)}},
		{"miss", &DohResult{Time: storeTime, Miss: true}},
		{"brief miss", &DohResult{Time: storeTime, Miss: true, HardExpiration: storeTime.Add(30 * time.Second)}},
		{"neither addresses nor a miss", &DohResult{Time: storeTime}},
	} {
		pruneTime := c.result.pruneTime(missExpiration)
		moments := []time.Time{pruneTime}
		for _, offset := range offsets {
			moments = append(moments, storeTime.Add(offset))
		}
		for _, moment := range moments {
			for _, now := range []time.Time{moment.Add(-time.Nanosecond), moment, moment.Add(time.Nanosecond)} {
				if now.Before(storeTime) {
					continue
				}
				drop := !c.result.Valid(now, missExpiration) && !c.result.staleUsable(now)
				if due := !now.Before(pruneTime); due != drop {
					t.Errorf("%s at %s: due %t at its prune time %s, but neither valid nor stale-usable %t", c.label, now.Sub(storeTime), due, pruneTime.Sub(storeTime), drop)
				}
			}
		}
	}
}

// A cache whose one server answers every question with an address that lives
// ttl seconds.
func testDohPruneCache(t *testing.T, ttl uint32) *DohCache {
	cache := NewDohCache(testDohAnswerSettings(DohFormatWire, testDohAnswerFirstUrl))
	cache.httpClient.Transport = testDohRoundTripper(func(request *http.Request) (*http.Response, error) {
		var message dnsmessage.Message
		if err := message.Unpack(testDohRequestWire(t, request)); err != nil {
			t.Fatal(err)
		}
		message.Response = true
		message.Answers = []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{Name: message.Questions[0].Name, Class: dnsmessage.ClassINET, TTL: ttl},
			Body:   &dnsmessage.AResource{A: testDohAnswerAddr.As4()},
		}}
		body, err := message.Pack()
		if err != nil {
			t.Fatal(err)
		}
		return testDohBodyResponse(request, body), nil
	})
	return cache
}

func testDohCachedCount(cache *DohCache) int {
	cache.stateLock.Lock()
	defer cache.stateLock.Unlock()
	return len(cache.queryResultExpiration)
}

// An idle cache drops its answers when they are due, with no later store.
func TestDohCacheIdleDropsExpiredAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := testDohPruneCache(t, 60)
		defer cache.Close()
		cache.QueryResult(t.Context(), "A", "first.example")
		time.Sleep(100 * time.Second)
		cache.QueryResult(t.Context(), "A", "second.example")
		for _, step := range []struct {
			sleep time.Duration
			want  int
		}{
			{dohStaleServeBound - 100*time.Second - time.Nanosecond, 2},
			{time.Nanosecond, 1},
			{100 * time.Second, 0},
		} {
			time.Sleep(step.sleep)
			synctest.Wait()
			if count := testDohCachedCount(cache); count != step.want {
				t.Fatalf("after %s more: %d answers, want %d", step.sleep, count, step.want)
			}
		}
		cache.stateLock.Lock()
		defer cache.stateLock.Unlock()
		if !cache.pruneTimerTime.IsZero() || cache.pruneTimer.Stop() {
			t.Error("the prune timer still runs with no answer")
		}
	})
}

// Close stops the timer and a store after it arms none.
func TestDohCacheCloseEndsThePruneTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := testDohPruneCache(t, 60)
		cache.QueryResult(t.Context(), "A", "first.example")
		cache.Close()
		cache.stateLock.Lock()
		defer cache.stateLock.Unlock()
		if cache.pruneTimer.Stop() {
			t.Error("the prune timer still runs after Close")
		}
		now := time.Now()
		cache.storeLocked(NewDohKey("A", "late.example"), &DohResult{Time: now, Miss: true}, now)
		if !cache.pruneTimerTime.IsZero() {
			t.Error("a store after Close armed the prune timer")
		}
	})
}

// The runtime can keep a stopped timer until the moment it was armed for, so a
// closed cache's timer must not reach the cache.
func TestDohCacheClosedTimerLetsGoOfTheCache(t *testing.T) {
	cacheWeak, pruneTimer := testDohClosedCacheWithTimer(t)
	runtime.GC()
	runtime.GC()
	if cacheWeak.Value() != nil {
		t.Fatal("the closed cache's timer keeps it live")
	}
	// held throughout, as the runtime may hold it
	runtime.KeepAlive(pruneTimer)
}

func testDohClosedCacheWithTimer(t *testing.T) (weak.Pointer[DohCache], *time.Timer) {
	cache := testDohPruneCache(t, 3600)
	cache.QueryResult(t.Context(), "A", "first.example")
	cache.Close()
	return weak.Make(cache), cache.pruneTimer.timer
}

// Replacing an answer that is still kept takes no other answer's place.
func TestDohCacheReplaceKeepsTheOtherAnswer(t *testing.T) {
	for _, c := range []struct {
		label string
		// how long the replaced answer has left
		left time.Duration
	}{
		{"fresh, as a refresh replaces it", time.Minute},
		{"expired and stale-usable", -time.Second},
	} {
		t.Run(c.label, func(t *testing.T) {
			settings := testDohAnswerSettings(DohFormatWire, testDohAnswerFirstUrl)
			settings.CacheMaxEntries = 2
			cache := NewDohCache(settings)
			defer cache.Close()
			answer := func(age time.Duration, left time.Duration) *DohResult {
				now := time.Now()
				return &DohResult{
					Time:            now.Add(-age),
					AddrExpirations: map[netip.Addr]time.Time{testDohAnswerAddr: now.Add(left)},
				}
			}
			older := NewDohKey("A", "older.example")
			replaced := NewDohKey("A", "replaced.example")
			cache.stateLock.Lock()
			defer cache.stateLock.Unlock()
			cache.storeLocked(older, answer(2*time.Minute, time.Hour), time.Now())
			cache.storeLocked(replaced, answer(time.Minute, c.left), time.Now())
			cache.storeLocked(replaced, answer(0, time.Hour), time.Now())
			if _, ok := cache.queryResultExpiration[older]; !ok || len(cache.queryResultExpiration) != 2 {
				t.Errorf("the other answer kept %t, %d answers", ok, len(cache.queryResultExpiration))
			}
		})
	}
}
