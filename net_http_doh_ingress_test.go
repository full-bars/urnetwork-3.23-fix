package connect

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func setTestIngressCountry(t *testing.T, countryCode string) {
	t.Helper()
	previous := IngressCountryCode()
	if err := SetIngressCountryCode(countryCode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { SetIngressCountryCode(previous) })
}

func TestIngressCountryCodesAndLists(t *testing.T) {
	if codes := IngressCountryCodes(); !slices.Equal(codes, []string{"cn", "ir", "kz", "ru"}) {
		t.Fatalf("codes %v", codes)
	}
	for code, want := range map[string][]string{
		"ir": {"178.22.122.100", "78.157.42.100"},
		"kz": {"1.1.1.1", "9.9.9.10"},
		"ru": {"77.88.8.8", "195.208.4.1", "195.208.5.1"},
		"tr": nil,
		"tm": nil,
	} {
		if ips := RegionalDnsServerIps(code); !slices.Equal(ips, want) {
			t.Errorf("%s: %v, want %v", code, ips, want)
		}
	}
	for value, want := range map[string]string{"": "", "off": "", " CN ": "cn", "none": ""} {
		if code, err := ParseIngressCountryCode(value); err != nil || code != want {
			t.Errorf("%q: %q %v", value, code, err)
		}
	}
	if _, err := ParseIngressCountryCode("us"); err == nil {
		t.Error("a country with no recommendation was accepted")
	}
}

// The country's DoH presets lead only the settings that follow the country,
// and the defaults stay behind them.
func TestIngressCountryAppliesOnlyToFollowingSettings(t *testing.T) {
	setTestIngressCountry(t, "cn")
	defaults := DefaultDohSettings()

	following := DefaultDohSettings()
	following.FollowIngressCountry = true
	effective := effectiveDohSettings(following)
	urls := dohServerUrls(effective.DnsResolverSettings.RemoteDohServersIpv4)
	presets, _ := RegionalControlDohUrls("cn")
	want := slices.Concat(presets, dohServerUrls(defaults.DnsResolverSettings.RemoteDohServersIpv4))
	if !slices.Equal(urls, want) {
		t.Fatalf("servers %v, want %v", urls, want)
	}
	if !slices.Equal(effective.NamedRemoteDohUrls, presets) {
		t.Fatalf("lead servers %v", effective.NamedRemoteDohUrls)
	}
	if len(following.DnsResolverSettings.RemoteDohServersIpv4) != len(defaults.DnsResolverSettings.RemoteDohServersIpv4) {
		t.Fatal("the caller's settings were changed")
	}
	if plain := bootstrapPlainDnsServers(effective, "udp4"); len(plain) != 0 {
		t.Fatalf("plain servers with a region: %v", plain)
	}

	// the extender's forwarder, carried traffic and the tunnel
	for name, settings := range map[string]*DohSettings{"default": DefaultDohSettings(), "carried": CarriedDohSettings()} {
		other := effectiveDohSettings(settings)
		if other.IngressCountryCode != "" || len(other.NamedRemoteDohUrls) != 0 {
			t.Errorf("%s settings follow the country", name)
		}
	}
}

// With no region a platform name goes to the dialer as a name, as before. With
// one it is looked up over DoH, the region's server first, and the name never
// reaches the dialer. Every socket is refused before it connects.
func TestPlatformNamesUseDohOnlyWithARegion(t *testing.T) {
	for _, countryCode := range []string{"", "cn"} {
		t.Run("region="+countryCode, func(t *testing.T) {
			setTestIngressCountry(t, countryCode)
			var lock sync.Mutex
			dialed := []string{}
			// the first dial decides the test, so it ends the lookup there
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			record := func(_ context.Context, network string, address string) (net.Conn, error) {
				lock.Lock()
				defer lock.Unlock()
				dialed = append(dialed, address)
				cancel()
				return nil, errors.New("refused by the test")
			}
			settings := DefaultClientStrategySettings()
			settings.DialContextSettings = &DialContextSettings{DialContext: record}
			settings.DohSettings.DialContextSettings = &DialContextSettings{DialContext: record}
			// the plain last resort opens its own sockets
			settings.DohSettings.DialControl = func(network string, address string, conn syscall.RawConn) error {
				return errors.New("refused by the test")
			}
			settings.SetPlatformNames("https://api.example.com")
			strategy := NewClientStrategy(t.Context(), settings)
			defer strategy.Close()

			_, err := strategy.settings.ConnectSettings.DialContext(ctx, "tcp", "api.example.com:443")
			if err == nil {
				t.Fatal("dial succeeded")
			}
			lock.Lock()
			defer lock.Unlock()
			byName := slices.Contains(dialed, "api.example.com:443")
			if countryCode == "" {
				if !byName || len(dialed) != 1 {
					t.Fatalf("dialed %v", dialed)
				}
				return
			}
			if byName || len(dialed) == 0 {
				t.Fatalf("dialed %v", dialed)
			}
			presets, _ := RegionalControlDohUrls("cn")
			if !slices.ContainsFunc(presets, func(preset string) bool {
				host, _, _ := net.SplitHostPort(dialed[0])
				return strings.HasPrefix(preset, "https://"+host+"/")
			}) {
				t.Fatalf("first DoH server %s is not the region's", dialed[0])
			}
		})
	}
}

// A proxied strategy keeps its path: it never takes the internal resolver.
func TestPlatformNamesLeaveProxiedStrategiesAlone(t *testing.T) {
	setTestIngressCountry(t, "ir")
	settings := DefaultClientStrategySettings()
	settings.ProxySettings = &ProxySettings{Address: "127.0.0.1:1", Network: "tcp"}
	settings.SetPlatformNames("https://api.example.com")
	strategy := NewClientStrategy(t.Context(), settings)
	defer strategy.Close()
	if strategy.internalDohResolver != nil {
		t.Fatal("a proxied strategy resolves platform names itself")
	}
}

// The user's plain servers and DoH servers named by a host name are not used
// with a region. The user's DoH server at an address leads.
func TestNamedServersWithARegionAreEncryptedOnly(t *testing.T) {
	setTestIngressCountry(t, "cn")
	previous := userDnsServers.Load()
	t.Cleanup(func() { userDnsServers.Store(previous) })
	servers := DnsServers{
		DohUrls:   []string{"https://dns.example/dns-query", "https://192.0.2.54/dns-query"},
		PlainIpv4: []string{"192.0.2.53"},
		PlainIpv6: []string{"2001:db8::53"},
	}
	userDnsServers.Store(&servers)
	if plain, named := IgnoredRegionDnsServers(servers); plain != 2 || named != 1 {
		t.Fatalf("ignored plain=%d named=%d", plain, named)
	}

	settings := DefaultDohSettings()
	settings.FollowIngressCountry = true
	effective := effectiveDohSettings(settings)
	resolver := effective.DnsResolverSettings
	if resolver.EnableLocalDns || resolver.EnableRemoteDns ||
		0 < len(resolver.LocalDnsIpv4)+len(resolver.LocalDnsIpv6)+len(resolver.RemoteDnsIpv4)+len(resolver.RemoteDnsIpv6) ||
		0 < len(bootstrapPlainDnsServers(effective, "udp4"))+len(bootstrapPlainDnsServers(effective, "udp6")) {
		t.Fatalf("plain DNS is left: %+v", resolver)
	}
	urls := dohServerUrls(resolver.RemoteDohServersIpv4)
	if urls[0] != "https://192.0.2.54/dns-query" || slices.Contains(urls, "https://dns.example/dns-query") {
		t.Fatalf("servers %v", urls)
	}

	// with no region they are used as before
	SetIngressCountryCode("")
	if plain := bootstrapPlainDnsServers(effectiveDohSettings(settings), "udp4"); !slices.Equal(plain, []string{"192.0.2.53"}) {
		t.Fatalf("plain servers with no region: %v", plain)
	}
}

func TestInternalDohSettingsKeepAnExplicitIngressFollow(t *testing.T) {
	settings := DefaultDohSettings()
	settings.FollowIngressCountry = true
	resolver := &internalDohResolver{domains: []string{"example.com"}}
	if !resolver.dohSettings(settings).FollowIngressCountry {
		t.Fatal("the flag was cleared")
	}
}
