package connect

import (
	"context"
	"errors"
	"net"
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
