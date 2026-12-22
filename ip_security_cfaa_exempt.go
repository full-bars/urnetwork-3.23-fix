package connect

import (
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

// CfaaReputationExemptAddrs returns published call endpoints and known DNS
// resolvers that the reputation table generator must exclude from feeds.
func CfaaReputationExemptAddrs() []netip.Addr {
	addrs := map[netip.Addr]bool{}
	addIpv4 := func(v uint32) {
		addrs[netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})] = true
	}
	for _, addressRange := range telegramCallReflectorIpv4Ranges {
		for endpoint := uint64(addressRange.lo); endpoint <= uint64(addressRange.hi); endpoint += 1 {
			addIpv4(uint32(endpoint))
		}
	}
	addIpv4(telegramCallV12TcpFallbackIpv4)
	for _, addr := range cfaaWellKnownResolverAddrs() {
		addrs[addr.Unmap()] = true
	}
	for _, operator := range dohOperatorTlsNames {
		for _, value := range operator.addrs {
			addrs[netip.MustParseAddr(value).Unmap()] = true
		}
	}
	exemptAddrs := make([]netip.Addr, 0, len(addrs))
	for addr := range addrs {
		exemptAddrs = append(exemptAddrs, addr)
	}
	slices.SortFunc(exemptAddrs, func(a netip.Addr, b netip.Addr) int {
		return a.Compare(b)
	})
	return exemptAddrs
}

func cfaaWellKnownResolverAddrs() []netip.Addr {
	addrs := map[netip.Addr]bool{}
	addHost := func(host string) {
		if addr, err := netip.ParseAddr(strings.TrimSpace(host)); err == nil {
			addrs[addr.Unmap()] = true
		}
	}
	addURL := func(value string) {
		if u, err := url.Parse(strings.TrimSpace(value)); err == nil {
			addHost(u.Hostname())
		}
	}
	for _, pair := range knownDohUrlPairs {
		addURL(pair[0])
		addURL(pair[1])
	}
	for _, pair := range knownDnsServerPairs {
		addHost(pair[0])
		addHost(pair[1])
	}
	r := DefaultDnsResolverSettings()
	for _, value := range slices.Concat(r.RemoteDohUrlsIpv4, r.RemoteDohUrlsIpv6, r.LocalDohUrlsIpv4, r.LocalDohUrlsIpv6) {
		addURL(value)
	}
	for _, value := range slices.Concat(r.RemoteDnsIpv4, r.RemoteDnsIpv6, r.LocalDnsIpv4, r.LocalDnsIpv6) {
		addHost(value)
	}
	out := make([]netip.Addr, 0, len(addrs))
	for addr := range addrs {
		out = append(out, addr)
	}
	return out
}
