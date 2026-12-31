package connect

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// Go's resolver makes its state on the first lookup of the process. Made inside
// a synctest bubble it belongs to that bubble, and a later lookup of another
// test ends the test binary, so it is made here.
func init() {
	resolver := &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) { return nil, errTestRefused }}
	resolver.LookupNetIP(context.Background(), "ip4", "resolver-state.invalid")
}

// Only a region gives a plain websocket another dial than the library default.
func TestRegionKeepsThePlainWebsocketDial(t *testing.T) {
	setTestIngressCountry(t, "")
	called := false
	owned := &DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) { called = true; return nil, errTestRefused }}
	for _, injected := range []*DialContextSettings{nil, owned} {
		settings := DefaultClientStrategySettings()
		settings.SetPlatformNames("https://api.other.example")
		settings.DialContextSettings = injected
		wrapped, _ := clientStrategySettingsWithInternalDoh(settings)
		if wrapped.DialContextSettings == nil || wrapped.regionOnlyDial != (injected == nil) {
			t.Fatalf("injected=%t regionOnlyDial=%t", injected != nil, wrapped.regionOnlyDial)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		called = false
		(&clientDialer{settings: wrapped}).WsDialer(wrapped).NetDialContext(ctx, "tcp", "192.0.2.1:80")
		if called != (injected != nil) {
			t.Fatalf("injected=%t called=%t", injected != nil, called)
		}
	}
}

// A source that is removed while a read of it runs cannot store its old value.
func TestIngressSourceRemovalIsFinal(t *testing.T) {
	setTestIngressCountry(t, "")
	reading, release, removed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	SetIngressSource(func() string { close(reading); <-release; return "" })
	go IngressCountryCode()
	<-reading
	go func() {
		defer close(removed)
		SetIngressSource(nil)
		SetIngressCountryCode("ir")
	}()
	close(release)
	<-removed
	if code := IngressCountryCode(); code != "ir" {
		t.Fatalf("region %q", code)
	}
}

func TestRegionDuringOuterFallback(t *testing.T) {
	for _, path := range []string{"txt", "addresses", "proxy"} {
		t.Run(path, func(t *testing.T) {
			recorder := newTestDnsRecorder(t)
			setTestIngressCountry(t, "")
			const name = "api.midlookup.example"
			ProtectPlatformNames("https://" + name)
			recorder.onDoh = func() { SetIngressCountryCode("cn") }
			settings := recorder.dohSettings()
			client := &ExtenderNetworkClient{settings: &ExtenderNetworkClientSettings{DohSettings: settings, IpVersionSupported: func(f int) bool { return f == 4 }}}
			switch path {
			case "txt":
				client.resolveDnsTxt(t.Context(), name)
			case "addresses":
				client.resolveDnsProgress(t.Context(), name, nil)
			case "proxy":
				sharedDohCacheMu.Lock()
				prev := sharedDohCacheVal
				sharedDohCacheVal = NewDohCache(settings)
				sharedDohCacheMu.Unlock()
				defer func() { sharedDohCacheMu.Lock(); sharedDohCacheVal = prev; sharedDohCacheMu.Unlock() }()
				lookupProxyTarget(t.Context(), name)
			}
			plain, doh := recorder.counts()
			if len(plain) != 0 || len(doh) == 0 || IngressCountryCode() != "cn" {
				t.Fatalf("plain=%v encrypted=%v", plain, doh)
			}
		})
	}
}

func TestRegionColdAuthClient(t *testing.T) {
	for _, lost := range []bool{false, true} {
		settings := testFallbackSettings(newTestFallbackDirectory(t))
		settings.DialContextSettings = &DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, errTestRefused }, PacketConnFactory: func(context.Context) (net.PacketConn, error) { return nil, errTestRefused }}
		settings.MaxExtenderCount = 1
		settings.ExpandExtenderProfileCount = 1
		strategy := NewClientStrategy(t.Context(), settings)
		defer strategy.Close()
		if !strategy.relayReady() {
			t.Fatal("no relay")
		}
		var writes, hellos atomic.Int32
		for d := range strategy.dialerWeights() {
			d.HttpClient().Transport = dohRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == "POST" {
					writes.Add(1)
					if !d.fromDirectory || req.URL.Path != "/network/auth-client" || hellos.Load() == 0 {
						t.Errorf("unexpected write %v relay=%v", req.URL, d.fromDirectory)
					}
					if lost {
						return nil, io.ErrUnexpectedEOF
					}
				} else {
					if req.Method != "GET" || req.URL.Path != "/hello" || req.Header.Get("Authorization") != "" {
						t.Error("unexpected probe")
					}
					if !d.fromDirectory {
						return nil, errTestRefused
					}
					hellos.Add(1)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: make(http.Header)}, nil
			})
		}
		api := NewBringYourApi(WithSinglePostAttempt(t.Context()), strategy, "https://192.0.2.1")
		api.SetByJwt("test")
		_, err := api.AuthNetworkClientSync(&AuthNetworkClientArgs{})
		if (err != nil) != lost || writes.Load() != 1 {
			t.Fatalf("lost=%t err=%v writes=%d", lost, err, writes.Load())
		}
	}
}

func TestRegionRelayRequestCounts(t *testing.T) {
	f := NewExtenderFallback(nil)
	f.SetEnabled(true)
	strategy := &ClientStrategy{settings: &ClientStrategySettings{ExtenderFallback: f}}
	race := strategy.relayRequest()
	d := &clientDialer{fromDirectory: true, relaySession: f.currentSession()}
	for range 3 {
		race.attempted(d)
	}
	if f.ConsecutiveFailures() != 0 {
		t.Fatal("in-flight carriers counted")
	}
	race.finish(nil)
	if f.ConsecutiveFailures() != 1 {
		t.Fatal("one failed request expected")
	}
	next := strategy.relayRequest()
	next.attempted(d)
	next.finish(&evalResult{})
	if f.ConsecutiveFailures() != 0 {
		t.Fatal("success did not reset")
	}
	stale := strategy.relayRequest()
	stale.attempted(d)
	f.SetEnabled(false)
	f.SetEnabled(true)
	stale.finish(nil)
	if f.ConsecutiveFailures() != 0 {
		t.Fatal("old permission contributed")
	}
}
