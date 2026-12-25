package connect

import (
	"net/netip"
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
		addr.IsLinkLocalUnicast() || addr.IsMulticast()
}

// How long a lookup that holds a private answer for a public platform name
// still waits for a public one.
const dohLastResortWait = time.Second

// checkDohAnswer sorts the addresses of a DoH answer for a public platform
// name. Impossible ones are dropped. Private and ULA ones are a last resort: a
// private or fake-ip deployment answers them, and so does a sinkhole. A server
// left with no public address counts as not having responded, so the other
// servers and the backups are asked and no miss is cached. It does not check a
// name carried for others.
func checkDohAnswer(settings *DohSettings, name string, result *dohQueryResult) *dohQueryResult {
	if settings.carriedNames || len(result.AddrTtls) == 0 || !publicPlatformName(name) {
		return result
	}
	lastResort := map[netip.Addr]int{}
	removed := false
	for addr, ttl := range result.AddrTtls {
		private := addr.Unmap().IsPrivate()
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
	if 0 < len(lastResort) {
		checked.LastResortTtls = lastResort
	}
	return checked
}
