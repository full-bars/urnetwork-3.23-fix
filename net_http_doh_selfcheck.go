package connect

import (
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// The domains of the platform's public deployment. Every name under them is
// served from public addresses. A self-hosted or local deployment uses other
// names and is not checked.
var dohPublicPlatformDomains = []string{"bringyour.com", "ur.network"}

func publicPlatformName(name string) bool {
	name = normalizeInternalDohName(name)
	for _, domain := range dohPublicPlatformDomains {
		if name == domain || strings.HasSuffix(name, "."+domain) {
			return true
		}
	}
	return false
}

// impossiblePublicAddr reports an address no host can be reached at from
// here. NAT64 (64:ff9b::/96) and the IPv4 fake-ip range (198.18.0.0/15) are not
// among them.
func impossiblePublicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.IsUnspecified() || addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() || addr.IsMulticast() ||
		addr.Is4() && addr.As4() == [4]byte{255, 255, 255, 255}
}

// How long a lookup that holds a private answer for a public platform name
// still waits for a public one.
const dohLastResortWait = time.Second

// checkDohAnswer sorts the addresses of a DoH answer for a public platform
// name. Impossible ones are dropped. Private and ULA ones are a last resort
// unless they came from a server the owner named (NamedRemoteDohUrls), which
// is trusted for split DNS or an internal relay. A server left with no usable
// address counts as not having given a usable response, so the other servers
// and the backups are asked and no miss is cached, while AnyResponded keeps
// the server from being marked down. It does not check a name carried for
// others.
func checkDohAnswer(settings *DohSettings, serverUrl string, name string, result *dohQueryResult) *dohQueryResult {
	if settings.carriedNames || len(result.AddrTtls) == 0 || !publicPlatformName(name) {
		return result
	}
	// a region's preset is no server the owner runs, so it gets no such trust
	trustPrivate := slices.Contains(settings.NamedRemoteDohUrls, serverUrl) && !slices.Contains(settings.presetDohUrls, serverUrl)
	lastResort := map[netip.Addr]int{}
	removed := false
	for addr, ttl := range result.AddrTtls {
		private := !trustPrivate && addr.Unmap().IsPrivate()
		if private {
			lastResort[addr] = ttl
		}
		if private || impossiblePublicAddr(addr) {
			delete(result.AddrTtls, addr)
			removed = true
		}
	}
	if !removed || 0 < len(result.AddrTtls) {
		return result
	}
	checked := newDohQueryResult()
	checked.AnyResponded = result.Responded || result.AnyResponded
	if 0 < len(lastResort) {
		checked.LastResortTtls = lastResort
	}
	return checked
}

// checkPlainPlatformIps sorts plain DNS answers for a public platform name in
// the same way as checkDohAnswer: impossible addresses are dropped, and
// private addresses are returned as a last resort unless trustPrivate is set
// for a server the owner named.
func checkPlainPlatformIps(settings *DohSettings, name string, ips []net.IP, trustPrivate bool) (public []netip.Addr, private []netip.Addr) {
	check := !settings.carriedNames && publicPlatformName(name)
	for _, ip := range ips {
		addr, ok := netIPAddr(ip)
		if !ok {
			continue
		}
		if !check {
			public = append(public, addr)
			continue
		}
		if impossiblePublicAddr(addr) {
			continue
		}
		if !trustPrivate && addr.Unmap().IsPrivate() {
			private = append(private, addr)
			continue
		}
		public = append(public, addr)
	}
	return public, private
}
