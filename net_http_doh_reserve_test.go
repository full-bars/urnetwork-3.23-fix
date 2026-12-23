package connect

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type dohRoundTripper func(*http.Request) (*http.Response, error)

func (self dohRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return self(r) }

func dohTestServers() []DohServer {
	return []DohServer{
		{Url: "https://live.test/dns-query", Format: DohFormatJson},
		{Url: "https://named.test/dns-query", Format: DohFormatJson},
	}
}

// The named servers launch first whatever the draw, and the caller's list is
// not reordered.
func TestDohNamedServersLaunchFirst(t *testing.T) {
	servers := dohTestServers()
	settings := &DohSettings{NamedRemoteDohUrls: []string{servers[1].Url}}
	ordered := namedDohServersFirst(settings, servers)
	if ordered[0].Url != servers[1].Url || ordered[1].Url != servers[0].Url {
		t.Fatalf("order = %v", ordered)
	}
	if servers[0].Url != dohTestServers()[0].Url {
		t.Fatal("the caller's list was reordered")
	}
}

// Each lookup first asks a server that never answers. However many lookups wait
// on it, each one's hedge to the live server still goes out one stagger later.
func TestDohDeadFirstServerDoesNotHoldUpHedges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		servers := dohTestServers()
		settings := DefaultDohSettings()
		settings.RequestTimeout = 15 * time.Second
		settings.NamedRemoteDohUrls = []string{servers[1].Url}
		client := &http.Client{Transport: dohRoundTripper(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "named.test" {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r, Body: io.NopCloser(
				strings.NewReader(`{"Status":0,"Answer":[{"type":1,"TTL":60,"data":"192.0.2.1"}]}`))}, nil
		})}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cache := NewDohCache(settings)
		defer cache.Close()
		const lookups = 4 * defaultMaxConcurrentHttpRequests
		took := make(chan time.Duration, lookups)
		for range lookups {
			go func() {
				start := time.Now()
				result := dohQueryWithClientResult(ctx, client, cache.stats, servers, 4, "A", settings, "example.com")
				if len(result.AddrTtls) == 0 {
					took <- time.Hour
					return
				}
				took <- time.Since(start)
			}()
		}
		for range lookups {
			if d := <-took; d != settings.DohServerStagger {
				t.Fatalf("a lookup took %s, want one stagger (%s)", d, settings.DohServerStagger)
			}
		}
	})
}
