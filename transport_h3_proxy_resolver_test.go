package connect

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestProxyH3DohSettingsFailsClosed(t *testing.T) {
	settings := DefaultClientStrategySettings()
	settings.ConnectSettings.ProxySettings = &ProxySettings{}
	var calls atomic.Int32
	settings.ConnectSettings.DialContextSettings = &DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) {
		calls.Add(1)
		return nil, errors.New("proxy unavailable")
	}}
	settings.DohSettings.BootstrapPlainDnsDomains = []string{"example.test"}
	settings.DohSettings.DnsResolverSettings.EnableLocalDoh = true
	settings.DohSettings.DnsResolverSettings.EnableLocalDns = true
	settings.DohSettings.DnsResolverSettings.EnableRemoteDns = true
	strategy := &ClientStrategy{settings: settings, dohSettings: settings.DohSettings}
	proxied := proxyH3DohSettings(strategy)
	if proxied == nil || !proxied.DnsResolverSettings.EnableRemoteDoh || proxied.DnsResolverSettings.EnableLocalDoh || proxied.DnsResolverSettings.EnableLocalDns || proxied.DnsResolverSettings.EnableRemoteDns || len(proxied.BootstrapPlainDnsDomains) != 0 {
		t.Fatal("proxy resolver left a non-DoH fallback enabled")
	}
	if !settings.DohSettings.DnsResolverSettings.EnableLocalDoh || len(settings.DohSettings.BootstrapPlainDnsDomains) == 0 {
		t.Fatal("proxy settings modified the strategy's original settings")
	}
	cache := NewDohCache(proxied)
	defer cache.Close()
	cache.bootstrapLookupIP = func(context.Context, string, string) ([]net.IP, error) {
		t.Error("host bootstrap resolver was touched")
		return nil, errors.New("host bootstrap resolver touched")
	}
	cache.localResolver.Dial = func(context.Context, string, string) (net.Conn, error) {
		t.Error("host DNS resolver was touched")
		return nil, errors.New("host DNS resolver touched")
	}
	if addrs := cache.Query(context.Background(), "A", "example.test"); len(addrs) != 0 {
		t.Fatalf("proxy failure returned addresses: %v", addrs)
	}
	if calls.Load() == 0 {
		t.Fatal("DoH did not use the proxy stream dialer")
	}
	if proxyH3DohSettings(nil) != nil {
		t.Fatal("nil strategy unexpectedly enabled proxy DoH")
	}
}

// The proxy stream is a pipe, so this test cannot reach a host network socket.
func TestProxyH3CarriersResolveThroughProxyDoh(t *testing.T) {
	settings := DefaultClientStrategySettings()
	settings.ConnectSettings.ProxySettings = &ProxySettings{}
	settings.ConnectSettings.Resolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		t.Error("host resolver was touched")
		return nil, errors.New("host resolver touched")
	}}
	var calls atomic.Int32
	queries := make(chan string, 10)
	settings.ConnectSettings.DialContextSettings = &DialContextSettings{DialContext: func(_ context.Context, network, address string) (net.Conn, error) {
		calls.Add(1)
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			req, err := http.ReadRequest(bufio.NewReader(server))
			if err != nil {
				return
			}
			queries <- req.URL.Query().Get("name")
			body := fmt.Sprintf(`{"Status":0,"Answer":[{"name":%q,"type":1,"TTL":60,"data":"192.0.2.44"}]}`, req.URL.Query().Get("name"))
			fmt.Fprintf(server, "HTTP/1.1 200 OK\r\nContent-Type: application/dns-json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
			io.Copy(io.Discard, req.Body)
		}()
		return client, nil
	}}
	doh := settings.DohSettings
	doh.IpVersion = 4
	doh.DnsResolverSettings.RemoteDohServersIpv4 = nil
	doh.DnsResolverSettings.RemoteDohServersIpv6 = nil
	doh.DnsResolverSettings.RemoteDohUrlsIpv4 = []string{"http://192.0.2.53/dns-query"}
	doh.DnsResolverSettings.RemoteDohUrlsIpv6 = nil
	strategy := &ClientStrategy{settings: settings, dohSettings: doh}
	transportSettings := DefaultPlatformTransportSettings()
	transportSettings.AltUrl = "https://alt.example.test"
	transportSettings.DnsPumpHost = "pump.example.test"
	transportSettings.H3PacketConnFactory = func(context.Context) (net.PacketConn, error) {
		t.Fatal("resolution unexpectedly opened a packet socket")
		return nil, errors.New("unexpected packet socket")
	}
	transport := &PlatformTransport{clientStrategy: strategy, settings: transportSettings, ipFamily: 4}
	for _, tc := range []struct {
		mode TransportMode
		alt  string
		want string
	}{
		{TransportModeH3, "", "platform.example.test"},
		{TransportModeH3, "https://alt.example.test", "alt.example.test"},
		{TransportModeH3Dns, "", "platform.example.test"},
		{TransportModeH3Dns, "https://alt.example.test", "alt.example.test"},
		{TransportModeH3DnsPump, "https://alt.example.test", "pump.example.test"},
	} {
		transportSettings.AltUrl = tc.alt
		before := calls.Load()
		addrs, _, err := transport.h3DialCandidates(context.Background(), tc.mode, "platform.example.test")
		if err != nil || len(addrs) == 0 || !addrs[0].IP.Equal(net.ParseIP("192.0.2.44")) {
			t.Fatalf("mode %v: addresses=%v error=%v", tc.mode, addrs, err)
		}
		if calls.Load() <= before {
			t.Fatalf("mode %v did not use the proxy stream", tc.mode)
		}
		if got := <-queries; got != tc.want {
			t.Fatalf("mode %v queried %q, want %q", tc.mode, got, tc.want)
		}
	}
}

func TestProxyH3ResolverLiteralAndFailure(t *testing.T) {
	settings := DefaultClientStrategySettings()
	settings.ConnectSettings.ProxySettings = &ProxySettings{}
	var calls atomic.Int32
	settings.ConnectSettings.DialContextSettings = &DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) {
		calls.Add(1)
		return nil, errors.New("proxy unavailable")
	}}
	strategy := &ClientStrategy{settings: settings, dohSettings: settings.DohSettings}
	addr, err := resolveProxyH3UDPAddr(context.Background(), strategy, "192.0.2.1:443", 4)
	if err != nil || addr.String() != "192.0.2.1:443" || calls.Load() != 0 {
		t.Fatalf("literal: addr=%v err=%v proxy dials=%d", addr, err, calls.Load())
	}
	if _, err := resolveProxyH3UDPAddr(context.Background(), strategy, "192.0.2.1:443", 6); err == nil {
		t.Fatal("literal conflicting with pin was accepted")
	}
	if _, err := resolveProxyH3UDPAddr(context.Background(), strategy, "example.test:443", 4); err == nil {
		t.Fatal("proxy DNS failure was accepted")
	}
	if calls.Load() == 0 {
		t.Fatal("name resolution did not attempt proxy DoH")
	}
	if _, err := resolveProxyH3UDPAddr(context.Background(), nil, "192.0.2.1:443", 4); err == nil {
		t.Fatal("literal bypassed missing proxy resolver")
	}
}

func TestProxyH3ChecksAdmissionBeforeResolution(t *testing.T) {
	settings := DefaultClientStrategySettings()
	settings.ConnectSettings.ProxySettings = &ProxySettings{}
	settings.ConnectSettings.DialContextSettings = &DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("refused H3 attempted a proxy DNS lookup")
		return nil, errors.New("unexpected lookup")
	}}
	strategy := &ClientStrategy{settings: settings, dohSettings: settings.DohSettings}
	ptSettings := DefaultPlatformTransportSettings()
	transport := &PlatformTransport{clientStrategy: strategy, settings: ptSettings}
	if _, _, _, err := transport.h3DialCandidatesProgressive(context.Background(), TransportModeH3, "platform.example.test"); err == nil {
		t.Fatal("missing packet factory and verdict admitted H3")
	}
	ptSettings.H3PacketConnFactory = func(context.Context) (net.PacketConn, error) {
		t.Fatal("refused H3 opened a packet endpoint")
		return nil, errors.New("unexpected endpoint")
	}
	var allowed atomic.Bool
	ptSettings.H3ProxyUDPAllowed = allowed.Load
	if _, _, _, err := transport.h3DialCandidatesProgressive(context.Background(), TransportModeH3, "platform.example.test"); err == nil {
		t.Fatal("non-ok verdict admitted H3")
	}
	allowed.Store(true)
	if err := transport.checkProxyH3Admission(); err != nil {
		t.Fatalf("ok verdict was refused: %v", err)
	}
	allowed.Store(false)
	if _, err := transport.dialH3(context.Background(), TransportModeH3, "platform.example.test", nil, nil, nil, nil, 1, false); err == nil {
		t.Fatal("verdict change between resolution and dial admitted H3")
	}
}
