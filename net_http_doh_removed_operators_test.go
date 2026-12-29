package connect

import (
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// The removed operator a resolver list entry names, or "" for none: Google
// Public DNS or OpenDNS by anycast address, DoH url, or host name.
func testRemovedResolverOperator(entry string) string {
	host := strings.TrimSpace(entry)
	if u, err := url.Parse(host); err == nil && u.Host != "" {
		host = u.Hostname()
	} else if addrPort, err := netip.ParseAddrPort(host); err == nil {
		host = addrPort.Addr().String()
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		switch {
		case addr == netip.MustParseAddr("8.8.8.8"),
			addr == netip.MustParseAddr("8.8.4.4"),
			netip.MustParsePrefix("2001:4860:4860::/48").Contains(addr):
			return "Google Public DNS"
		case netip.MustParsePrefix("208.67.216.0/21").Contains(addr),
			netip.MustParsePrefix("2620:119::/32").Contains(addr),
			netip.MustParsePrefix("2620:0:ccc::/48").Contains(addr),
			netip.MustParsePrefix("2620:0:ccd::/48").Contains(addr):
			return "OpenDNS"
		}
		return ""
	}
	switch {
	case host == "dns.google", strings.HasSuffix(host, ".dns.google"),
		host == "dns.google.com", strings.HasPrefix(host, "google-public-dns-"):
		return "Google Public DNS"
	case host == "opendns.com", strings.HasSuffix(host, ".opendns.com"):
		return "OpenDNS"
	}
	return ""
}

func TestRemovedOperatorDetectorDetectsEveryForm(t *testing.T) {
	removed := map[string]string{
		"8.8.8.8":                           "Google Public DNS",
		"8.8.4.4":                           "Google Public DNS",
		"2001:4860:4860::8888":              "Google Public DNS",
		"https://8.8.8.8/resolve":           "Google Public DNS",
		"https://8.8.8.8/dns-query":         "Google Public DNS",
		"https://dns.google/dns-query":      "Google Public DNS",
		"208.67.222.222":                    "OpenDNS",
		"2620:119:35::35":                   "OpenDNS",
		"https://208.67.222.222/dns-query":  "OpenDNS",
		"https://doh.opendns.com/dns-query": "OpenDNS",
	}
	for entry, operator := range removed {
		if got := testRemovedResolverOperator(entry); got != operator {
			t.Errorf("%q is detected as %q, want %q", entry, got, operator)
		}
	}
	kept := []string{
		"1.1.1.1",
		"1.0.0.1",
		"9.9.9.10",
		"185.222.222.222",
		"45.11.45.11",
		"2606:4700:4700::1111",
		"2606:4700:4700::1001",
		"2620:fe::10",
		"2a09::",
		"2a11::",
		"https://9.9.9.10/dns-query",
		"https://185.222.222.222/dns-query",
	}
	for _, entry := range kept {
		if got := testRemovedResolverOperator(entry); got != "" {
			t.Errorf("%q is detected as %q, want kept", entry, got)
		}
	}
}

func TestDefaultAndRegionalResolverListsExcludeRemovedOperators(t *testing.T) {
	rs := DefaultDnsResolverSettings()
	lists := map[string][]string{
		"RemoteDohServersIpv4": dohServerUrls(rs.RemoteDohServersIpv4),
		"RemoteDohServersIpv6": dohServerUrls(rs.RemoteDohServersIpv6),
		"BackupDohServersIpv4": dohServerUrls(rs.BackupDohServersIpv4),
		"BackupDohServersIpv6": dohServerUrls(rs.BackupDohServersIpv6),
		"RemoteDohUrlsIpv4":    rs.RemoteDohUrlsIpv4,
		"RemoteDohUrlsIpv6":    rs.RemoteDohUrlsIpv6,
		"RemoteDnsIpv4":        rs.RemoteDnsIpv4,
		"RemoteDnsIpv6":        rs.RemoteDnsIpv6,
		"LocalDnsIpv4":         rs.LocalDnsIpv4,
		"LocalDnsIpv6":         rs.LocalDnsIpv6,
	}
	for name, entries := range lists {
		for _, entry := range entries {
			if op := testRemovedResolverOperator(entry); op != "" {
				t.Errorf("DefaultDnsResolverSettings.%s contains %s (%s)", name, entry, op)
			}
		}
	}
	for _, server := range slices.Concat(rs.RemoteDohServersIpv4, rs.RemoteDohServersIpv6) {
		if server.Format != DohFormatWire {
			t.Errorf("default DoH server %s format = %s, want %s", server.Url, server.Format, DohFormatWire)
		}
	}
	wantV4 := []string{
		"https://1.1.1.1/dns-query",
		"https://9.9.9.10/dns-query",
		"https://1.0.0.1/dns-query",
		"https://185.222.222.222/dns-query",
		"https://45.11.45.11/dns-query",
	}
	if got := dohServerUrls(rs.RemoteDohServersIpv4); !slices.Equal(got, wantV4) {
		t.Errorf("RemoteDohServersIpv4 = %v, want %v", got, wantV4)
	}
	wantV6 := []string{
		"https://[2606:4700:4700::1111]/dns-query",
		"https://[2620:fe::10]/dns-query",
		"https://[2606:4700:4700::1001]/dns-query",
		"https://[2a09::]/dns-query",
		"https://[2a11::]/dns-query",
	}
	if got := dohServerUrls(rs.RemoteDohServersIpv6); !slices.Equal(got, wantV6) {
		t.Errorf("RemoteDohServersIpv6 = %v, want %v", got, wantV6)
	}

	for _, server := range RegionalDnsServers() {
		for _, addr := range []string{server.Ipv4, server.Ipv6} {
			if addr == "" {
				continue
			}
			if op := testRemovedResolverOperator(addr); op != "" {
				t.Errorf("RegionalDnsServers[%s] contains %s (%s)", server.CountryCode, addr, op)
			}
		}
	}
	for _, cc := range []string{"cn", "ru", "ir", "kz", "tr", "tm"} {
		v4, v6 := RegionalControlDohUrls(cc)
		for _, entry := range slices.Concat(v4, v6) {
			if op := testRemovedResolverOperator(entry); op != "" {
				t.Errorf("RegionalControlDohUrls(%q) contains %s (%s)", cc, entry, op)
			}
		}
	}
}

// ru's recommendation is Yandex.DNS and the National DNS (NSDI) public
// resolvers a.res-nsdi.ru and b.res-nsdi.ru, never NSDI's authoritative root
// server a.auth-nsdi.ru (195.208.6.1), which offers no recursion.
func TestRuRecommendationNamesNsdiResolvers(t *testing.T) {
	if got, want := RegionalDnsServerIps("ru"), []string{"77.88.8.8", "195.208.4.1", "195.208.5.1"}; !slices.Equal(got, want) {
		t.Errorf("ru v4 recommendation = %v, want %v", got, want)
	}
	if got, want := RegionalDnsServerIpv6s("ru"), []string{"2a02:6b8::feed:0ff"}; !slices.Equal(got, want) {
		t.Errorf("ru v6 recommendation = %v, want %v", got, want)
	}
	nsdiAuthoritative := []string{"195.208.6.1", "2a0c:a9c7:a::1"}
	for _, server := range RegionalDnsServers() {
		if slices.Contains(nsdiAuthoritative, server.Ipv4) || slices.Contains(nsdiAuthoritative, server.Ipv6) {
			t.Errorf("%s %s names NSDI's authoritative root server: %s %s", server.CountryCode, server.Name, server.Ipv4, server.Ipv6)
		}
	}
}
