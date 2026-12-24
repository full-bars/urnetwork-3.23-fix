package connect

import (
	"slices"
	"testing"
	"time"
)

func TestParseDnsServers(t *testing.T) {
	servers, err := ParseDnsServers(" https://dns.example/dns-query, 192.0.2.53,2001:db8::53 ,https://192.0.2.1/dns-query")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(servers.DohUrls, []string{"https://dns.example/dns-query", "https://192.0.2.1/dns-query"}) {
		t.Errorf("doh: %v", servers.DohUrls)
	}
	if !slices.Equal(servers.PlainIpv4, []string{"192.0.2.53"}) || !slices.Equal(servers.PlainIpv6, []string{"2001:db8::53"}) {
		t.Errorf("plain: %v %v", servers.PlainIpv4, servers.PlainIpv6)
	}
	for _, value := range []string{"", "off"} {
		if servers, err := ParseDnsServers(value); err != nil || !servers.Empty() {
			t.Errorf("%q: %v %v", value, servers, err)
		}
	}
	for _, value := range []string{"dns.example", "http://dns.example/dns-query", "https://", "192.0.2.53:5353", "https://user:secret@dns.example/dns-query", "https://dns.example/dns-query?x=1"} {
		if _, err := ParseDnsServers(value); err == nil {
			t.Errorf("%q: accepted", value)
		}
	}
}

// Named servers apply to a running cache: a DoH url is asked before the
// defaults, and an ip replaces the built-in plain DNS servers.
func TestUserDnsServersApplyToARunningCache(t *testing.T) {
	primary := newTestDohServer(t, testDohAnswer)
	own := newTestDohServer(t, testDohAnswer)
	settings := testBackupSettings(primary, own)
	settings.DnsResolverSettings.BackupDohServersIpv4 = nil
	settings.DohServerStagger = 5 * time.Second
	settings.DnsResolverSettings.LocalDnsIpv4 = []string{"9.9.9.9"}
	cache := NewDohCache(settings)
	defer cache.Close()

	servers, err := ParseDnsServers(own.url + ",192.0.2.53")
	if err != nil {
		t.Fatal(err)
	}
	SetUserDnsServers(servers)
	defer SetUserDnsServers(DnsServers{})

	if addrs := testBackupQuery(t, cache, "probe.example", 10*time.Second); addrs != 1 {
		t.Fatalf("%d addresses", addrs)
	}
	if own.hits.Load() != 1 || primary.hits.Load() != 0 {
		t.Errorf("own server asked %d times, default %d times", own.hits.Load(), primary.hits.Load())
	}
	_, lists := cache.view()
	if !slices.Equal(lists.localPlain, []string{"192.0.2.53"}) || !slices.Equal(lists.bootstrapPlain, []string{"192.0.2.53"}) {
		t.Errorf("plain: %v bootstrap: %v", lists.localPlain, lists.bootstrapPlain)
	}
	// settings the caller holds are not written to
	if !slices.Equal(settings.DnsResolverSettings.LocalDnsIpv4, []string{"9.9.9.9"}) || len(settings.NamedRemoteDohUrls) != 0 {
		t.Error("the caller's settings changed")
	}

	SetUserDnsServers(DnsServers{})
	_, lists = cache.view()
	if !slices.Equal(lists.localPlain, []string{"9.9.9.9"}) {
		t.Errorf("after clear: %v", lists.localPlain)
	}
}

// The DoH carrier over a SOCKS5 proxy takes ip addressed servers only, so a
// named server of the owner must not reach it.
func TestUserDnsServersStayOffTheProxyResolver(t *testing.T) {
	servers, err := ParseDnsServers("https://dns.example/dns-query")
	if err != nil {
		t.Fatal(err)
	}
	SetUserDnsServers(servers)
	defer SetUserDnsServers(DnsServers{})
	settings := DefaultDohSettings()
	settings.fixedServers = true
	if effective := effectiveDohSettings(settings); slices.Contains(dohServerUrls(remoteDohServers(effective, 4)), "https://dns.example/dns-query") {
		t.Fatal("a fixed-server resolver took the named server")
	}
}
