package connect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func proxyH3TestStrategy() *ClientStrategySettings {
	settings := DefaultClientStrategySettings()
	settings.ProxySettings = &ProxySettings{Network: "tcp", Address: "127.0.0.1:1"}
	settings.DohSettings.IpVersion = 4
	return settings
}

func TestProxyH3DohSettingsFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*ClientStrategySettings)
	}{
		{"no proxy", func(s *ClientStrategySettings) { s.ProxySettings = nil }},
		{"nil override", func(s *ClientStrategySettings) { s.ConnectSettings.DialContextSettings = &DialContextSettings{} }},
		{"direct override", func(s *ClientStrategySettings) {
			s.ConnectSettings.DialContextSettings = &DialContextSettings{DialContext: (&net.Dialer{}).DialContext}
		}},
		{"DoH address requires DNS", func(s *ClientStrategySettings) {
			s.DohSettings.DnsResolverSettings.RemoteDohUrlsIpv4 = []string{"https://doh.example.test/dns-query"}
		}},
		{"unencrypted resolver", func(s *ClientStrategySettings) {
			s.DohSettings.DnsResolverSettings.RemoteDohUrlsIpv4 = []string{"http://192.0.2.53/dns-query"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := proxyH3TestStrategy()
			tc.change(settings)
			strategy := NewClientStrategy(t.Context(), settings)
			defer strategy.Close()
			if proxyH3DohSettings(strategy) != nil {
				t.Fatal("unsafe resolver configuration admitted")
			}
		})
	}
	settings := proxyH3TestStrategy()
	strategy := NewClientStrategy(t.Context(), settings)
	defer strategy.Close()
	doh := proxyH3DohSettings(strategy)
	if doh == nil || !doh.DnsResolverSettings.EnableRemoteDoh || doh.DnsResolverSettings.EnableLocalDoh ||
		doh.DnsResolverSettings.EnableRemoteDns || doh.DnsResolverSettings.EnableLocalDns ||
		len(doh.BootstrapPlainDnsDomains) != 0 || doh.DialContextSettings.DialContext == nil {
		t.Fatalf("invalid proxy DoH policy: %+v", doh)
	}
}

type proxyH3DoHRoundTripper func(*http.Request) (*http.Response, error)

func (fn proxyH3DoHRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestProxyH3CarriersResolveThroughProxyDoh(t *testing.T) {
	settings := proxyH3TestStrategy()
	settings.DohSettings.DnsResolverSettings.RemoteDohServersIpv4 = nil
	settings.DohSettings.DnsResolverSettings.RemoteDohUrlsIpv4 = []string{"https://192.0.2.53/dns-query"}
	settings.ConnectSettings.Resolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		t.Error("host resolver was touched")
		return nil, errors.New("unexpected host resolver")
	}}
	strategy := NewClientStrategy(t.Context(), settings)
	defer strategy.Close()
	resolver := &proxyH3Resolver{settings: proxyH3DohSettings(strategy)}
	cache, err := resolver.dohCache()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(resolver.close)
	var fail atomic.Bool
	var calls atomic.Int32
	queries := make(chan string, 8)
	cache.httpClient.Transport = proxyH3DoHRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		name := req.URL.Query().Get("name")
		queries <- name
		if fail.Load() {
			return nil, errors.New("resolver unreachable")
		}
		body := fmt.Sprintf(`{"Status":0,"Answer":[{"name":%q,"type":1,"TTL":60,"data":"192.0.2.44"}]}`, name)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": {"application/dns-json"}}}, nil
	})

	ptSettings := DefaultPlatformTransportSettings()
	ptSettings.DnsPumpHost = "pump.example.test"
	ptSettings.H3ProxyUDPAllowed = func() bool { return true }
	ptSettings.H3PacketConnFactory = func(context.Context) (net.PacketConn, error) {
		t.Error("resolution opened a packet endpoint")
		return nil, errors.New("unexpected endpoint")
	}
	ptSettings.resolveH3AddrsForTest = func(context.Context, string, int) ([]*net.UDPAddr, error) {
		t.Error("resolution used the direct name path")
		return nil, errors.New("unexpected name resolution")
	}
	transport := &PlatformTransport{clientStrategy: strategy, settings: ptSettings, ipFamily: 4, proxyH3Resolver: resolver}

	for _, tc := range []struct {
		mode TransportMode
		alt  string
		name string
	}{
		{TransportModeH3, "", "platform.example.test"},
		{TransportModeH3, "https://alt.example.test", "alt.example.test"},
		{TransportModeH3Dns, "", ""},
		{TransportModeH3Dns, "https://alt.example.test", ""},
		{TransportModeH3DnsPump, "https://alt.example.test", "pump.example.test"},
	} {
		ptSettings.AltUrl = tc.alt
		before := calls.Load()
		addrs, _, _, err := transport.h3DialCandidatesProgressive(t.Context(), tc.mode, "platform.example.test")
		if err != nil || len(addrs) == 0 || !addrs[0].IP.Equal(net.ParseIP("192.0.2.44")) {
			t.Fatalf("mode %s: addresses=%v error=%v", tc.mode, addrs, err)
		}
		if tc.name == "" {
			if calls.Load() != before {
				t.Fatalf("%s repeated a cached query", tc.mode)
			}
		} else {
			select {
			case got := <-queries:
				if got != tc.name {
					t.Fatalf("%s queried %q, want %q", tc.mode, got, tc.name)
				}
			default:
				t.Fatalf("%s skipped %q", tc.mode, tc.name)
			}
		}
	}

	key := NewDohKey("A", "platform.example.test")
	cache.stateLock.Lock()
	cache.queryResultExpiration[key].AddrExpirations[netip.MustParseAddr("192.0.2.44")] = time.Now().Add(-time.Second)
	cache.stateLock.Unlock()
	fail.Store(true)
	ptSettings.AltUrl = ""
	if _, _, _, err := transport.h3DialCandidatesProgressive(t.Context(), TransportModeH3Dns, "platform.example.test"); err == nil {
		t.Fatal("resolver outage served an expired answer")
	}

	resolver.close()
	if cache.lifecycleCtx.Err() == nil {
		t.Fatal("closing the resolver kept the cache alive")
	}
	if _, err := resolver.dohCache(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("closed resolver recreated its cache: %v", err)
	}
}

func TestProxyH3ResolverLiteralAndCancellation(t *testing.T) {
	strategy := NewClientStrategy(t.Context(), proxyH3TestStrategy())
	defer strategy.Close()
	resolver := &proxyH3Resolver{settings: proxyH3DohSettings(strategy)}
	defer resolver.close()
	ip, err := resolver.resolve(t.Context(), "192.0.2.44:443", 4)
	if err != nil || ip.String() != "192.0.2.44:443" || resolver.cache != nil {
		t.Fatalf("literal = %v, %v; cache = %v", ip, err, resolver.cache)
	}
	if _, err := resolver.resolve(t.Context(), "192.0.2.44:443", 6); err == nil {
		t.Fatal("an IPv4 literal bypassed its IPv6 pin")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := resolver.resolve(ctx, "platform.example.test:443", 4); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled lookup: %v", err)
	}
	resolver.close()
	if _, err := resolver.resolve(t.Context(), "192.0.2.44:443", 4); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("closed resolver accepted an IP literal: %v", err)
	}
}

func TestProxyH3ChecksAdmissionBeforeResolution(t *testing.T) {
	strategy := NewClientStrategy(t.Context(), proxyH3TestStrategy())
	defer strategy.Close()
	ptSettings := DefaultPlatformTransportSettings()
	ptSettings.listenH3UDPForTest = func(string, *net.UDPAddr) (*net.UDPConn, error) {
		t.Fatal("proxy H3 touched the direct host UDP socket")
		return nil, errors.New("unexpected host socket")
	}
	transport := &PlatformTransport{clientStrategy: strategy, settings: ptSettings}
	if _, _, _, err := transport.h3DialCandidatesProgressive(t.Context(), TransportModeH3, "platform.example.test"); err == nil {
		t.Fatal("missing packet factory and verdict admitted H3")
	}
	if _, err := transport.dialH3(t.Context(), TransportModeH3, "platform.example.test", nil, nil, nil, nil, 1, false); err == nil {
		t.Fatal("proxied settings without a slot attempted an H3 dial")
	}
	if _, _, _, err := transport.openH3PacketConn(t.Context(), TransportModeH3, "platform.example.test", &net.UDPAddr{}); err == nil {
		t.Fatal("a proxy without a slot opened a packet socket")
	}
	ptSettings.H3PacketConnFactory = func(context.Context) (net.PacketConn, error) {
		t.Fatal("refused H3 opened a packet endpoint")
		return nil, errors.New("unexpected endpoint")
	}
	var allowed atomic.Bool
	ptSettings.H3ProxyUDPAllowed = allowed.Load
	transport.proxyH3Resolver = &proxyH3Resolver{settings: proxyH3DohSettings(strategy)}
	if _, _, _, err := transport.h3DialCandidatesProgressive(t.Context(), TransportModeH3, "platform.example.test"); err == nil {
		t.Fatal("non-ok verdict admitted H3")
	}
	allowed.Store(true)
	if err := transport.checkProxyH3Admission(); err != nil {
		t.Fatalf("ok verdict was refused: %v", err)
	}
	allowed.Store(false)
	if _, err := transport.dialH3(t.Context(), TransportModeH3, "platform.example.test", nil, nil, nil, nil, 1, false); err == nil {
		t.Fatal("verdict change between resolution and dial admitted H3")
	}
}
