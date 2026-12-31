package connect

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"
)

// testDnsRecorder stands in for every way out of the process: the host
// resolver, the DoH dialer and the sockets of the plain steps. All are refused.
type testDnsRecorder struct {
	lock  sync.Mutex
	plain []string
	doh   []string
	// onDoh runs on every DoH dial
	onDoh func()
}

var errTestRefused = errors.New("refused by the test")

func (self *testDnsRecorder) dialPlain(_ context.Context, network string, address string) (net.Conn, error) {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.plain = append(self.plain, network+" "+address)
	return nil, errTestRefused
}

func (self *testDnsRecorder) dialDoh(ctx context.Context, network string, address string) (net.Conn, error) {
	if _, port, _ := net.SplitHostPort(address); port == "53" {
		return self.dialPlain(ctx, network, address)
	}
	self.lock.Lock()
	self.doh = append(self.doh, address)
	onDoh := self.onDoh
	self.lock.Unlock()
	if onDoh != nil {
		onDoh()
	}
	return nil, errTestRefused
}

func (self *testDnsRecorder) counts() (plain []string, doh []string) {
	self.lock.Lock()
	defer self.lock.Unlock()
	return slices.Clone(self.plain), slices.Clone(self.doh)
}

func (self *testDnsRecorder) dohSettings() *DohSettings {
	settings := DefaultDohSettings()
	settings.RequestTimeout = 300 * time.Millisecond
	settings.DialContextSettings = &DialContextSettings{DialContext: self.dialDoh}
	settings.DialControl = func(network string, address string, _ syscall.RawConn) error {
		self.dialPlain(nil, network, address)
		return errTestRefused
	}
	return settings
}

func newTestDnsRecorder(t *testing.T) *testDnsRecorder {
	t.Helper()
	recorder := &testDnsRecorder{}
	previousResolver := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: recorder.dialPlain}
	// the resolver of control dials on Linux and Windows is not the default one
	if bound := egressResolver(); bound != nil {
		previousDial := bound.Dial
		bound.Dial = recorder.dialPlain
		t.Cleanup(func() { bound.Dial = previousDial })
	}
	platformNameCache.lock.Lock()
	previousCache, previousSettings := platformNameCache.cache, platformNameCache.settings
	platformNameCache.cache, platformNameCache.settings = nil, recorder.dohSettings
	platformNameCache.lock.Unlock()
	previousDomains := platformDomains.Load()
	previousServers := userDnsServers.Load()
	t.Cleanup(func() {
		net.DefaultResolver = previousResolver
		platformNameCache.lock.Lock()
		platformNameCache.cache, platformNameCache.settings = previousCache, previousSettings
		platformNameCache.lock.Unlock()
		platformDomains.Store(previousDomains)
		SetUserDnsServers(DnsServers{})
		userDnsServers.Store(previousServers)
	})
	return recorder
}

// With a region and no DoH server that answers, no path asks a platform name in
// plain DNS, with or without the operator's own plain servers.
func TestEncryptedOnlyOnEveryLookupPath(t *testing.T) {
	const host = "connect.other.example"
	unused := func(context.Context, string, string) (net.Conn, error) {
		t.Error("the name reached the dialer")
		return nil, errTestRefused
	}
	paths := map[string]func(ctx context.Context, recorder *testDnsRecorder) error{
		"strategy": func(ctx context.Context, recorder *testDnsRecorder) error {
			settings := DefaultClientStrategySettings()
			settings.DohSettings = recorder.dohSettings()
			settings.SetPlatformNames("https://api.other.example")
			strategy := NewClientStrategy(ctx, settings)
			defer strategy.Close()
			_, err := strategy.settings.ConnectSettings.DialContext(ctx, "tcp", host+":443")
			return err
		},
		// built with no SetPlatformNames
		"plain settings": func(ctx context.Context, _ *testDnsRecorder) error {
			_, err := DefaultConnectSettings().DialContext(ctx, "tcp", host+":443")
			return err
		},
		"family pinned": func(ctx context.Context, _ *testDnsRecorder) error {
			strategy := NewDirectClientStrategy(ctx, DefaultClientStrategySettings(), 6)
			defer strategy.Close()
			_, err := strategy.settings.ConnectSettings.DialContext(ctx, "tcp", host+":443")
			return err
		},
		"plain websocket": func(ctx context.Context, _ *testDnsRecorder) error {
			strategy := NewClientStrategy(ctx, DefaultClientStrategySettings())
			defer strategy.Close()
			_, _, err := strategy.WsDialContext(ctx, "ws://"+host, nil)
			return err
		},
		"dial race": func(ctx context.Context, _ *testDnsRecorder) error {
			_, err := resolveDialAddrs(ctx, dialResolver(nil), "tcp6", host)
			return err
		},
		"udp": func(ctx context.Context, _ *testDnsRecorder) error {
			_, err := resolveUDPAddrWithResolver(ctx, host+":443", net.DefaultResolver, true)
			return err
		},
		"probe": func(ctx context.Context, _ *testDnsRecorder) error {
			_, err := LookupPlatformNetIP(ctx, "ip4", host)
			return err
		},
		"extender forward": func(ctx context.Context, _ *testDnsRecorder) error {
			_, err := PlatformDialContext(unused)(ctx, "tcp4", host+":443")
			return err
		},
		"seed mirror": func(ctx context.Context, _ *testDnsRecorder) error {
			_, err := EncryptedDialContext(unused)(ctx, "tcp", "mirror.example:443")
			return err
		},
		"proxy target": func(ctx context.Context, _ *testDnsRecorder) error {
			// the proxy then gets the name
			if _, ok := lookupProxyTarget(ctx, host); ok {
				return nil
			}
			return errTestRefused
		},
	}
	for name, lookup := range paths {
		t.Run(name, func(t *testing.T) {
			recorder := newTestDnsRecorder(t)
			setTestIngressCountry(t, "ir")
			ProtectPlatformNames("wss://connect.other.example")
			SetUserDnsServers(DnsServers{PlainIpv4: []string{"192.0.2.53"}})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if err := lookup(ctx, recorder); err == nil {
				t.Fatal("the lookup worked with every server refused")
			}
			plain, doh := recorder.counts()
			if len(plain) != 0 {
				t.Fatalf("plain DNS was asked: %v", plain)
			}
			if len(doh) == 0 {
				t.Fatal("no DoH server was asked")
			}
		})
	}
}

// With no region the same names take the host resolver, as before.
func TestNoRegionKeepsTheHostResolver(t *testing.T) {
	recorder := newTestDnsRecorder(t)
	setTestIngressCountry(t, "")
	ProtectPlatformNames("https://api.other.example")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	ctx, failing := WithPlatformLookupReport(ctx)
	LookupPlatformNetIP(ctx, "ip4", "api.other.example")
	if plain, doh := recorder.counts(); len(plain) == 0 || len(doh) != 0 {
		t.Fatalf("plain=%v doh=%v", plain, doh)
	}
	if failing() {
		t.Error("a lookup failure is reported with no region")
	}
}

// A region picked while a lookup runs stops its plain steps.
func TestRegionPickedDuringALookup(t *testing.T) {
	for _, region := range []string{"", "ru"} {
		t.Run("region="+region, func(t *testing.T) {
			recorder := newTestDnsRecorder(t)
			setTestIngressCountry(t, "")
			recorder.onDoh = func() { SetIngressCountryCode(region) }
			settings := recorder.dohSettings()
			settings.RequestTimeout = 2 * time.Second
			settings.FollowIngressCountry = true
			settings.BootstrapPlainDnsDomains = []string{"other.example"}
			settings.BootstrapPlainDnsReserve = 500 * time.Millisecond
			cache := NewDohCache(settings)
			cache.Query(t.Context(), "A", "api.other.example")
			plain, _ := recorder.counts()
			if (region == "") != (0 < len(plain)) {
				t.Fatalf("plain DNS: %v", plain)
			}
		})
	}
}

func TestPlatformLookupReport(t *testing.T) {
	newTestDnsRecorder(t)
	setTestIngressCountry(t, "kz")
	ctx, failing := WithPlatformLookupReport(t.Context())
	LookupPlatformNetIP(ctx, "ip", "api.bringyour.com")
	if !failing() {
		t.Fatal("missing failure")
	}
	noteLookupResult(ctx, "mirror.invalid", true)
	if !failing() {
		t.Fatal("mirror masked failure")
	}
	noteLookupResult(ctx, "api.bringyour.com", true)
	noteLookupResult(ctx, "api.bringyour.com", false)
	if failing() {
		t.Fatal("one usable family suffices")
	}
}

// An IPv6-only host keeps encrypted servers it can reach in every region, each
// at an address, so none needs a lookup of its own.
func TestEveryRegionHasEncryptedIpv6Servers(t *testing.T) {
	newTestDnsRecorder(t)
	for _, countryCode := range IngressCountryCodes() {
		setTestIngressCountry(t, countryCode)
		settings := DefaultDohSettings()
		settings.FollowIngressCountry = true
		servers := effectiveDohSettings(settings).DnsResolverSettings.RemoteDohServersIpv6
		if len(servers) == 0 {
			t.Errorf("%s: no IPv6 server", countryCode)
		}
		for _, server := range servers {
			if !literalDohUrl(server.Url) {
				t.Errorf("%s: %s has a name", countryCode, server.Url)
			}
		}
	}
}
