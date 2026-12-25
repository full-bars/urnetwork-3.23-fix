package connect

import (
	"net/netip"
	"strings"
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

// impossiblePublicAddr reports an address no public host can have. NAT64
// (64:ff9b::/96) and the IPv4 fake-ip range (198.18.0.0/15) are not among them.
func impossiblePublicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.IsUnspecified() || addr.IsLoopback() || addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() || addr.IsMulticast()
}

// checkDohAnswer drops the impossible addresses of a DoH answer for a public
// platform name. A server left with no address counts as not having responded:
// the other servers and the backups are asked, and no miss is cached. It does
// not check a name carried for others.
func checkDohAnswer(settings *DohSettings, name string, result *dohQueryResult) *dohQueryResult {
	if settings.carriedNames || len(result.AddrTtls) == 0 || !publicPlatformName(name) {
		return result
	}
	dropped := false
	for addr := range result.AddrTtls {
		if impossiblePublicAddr(addr) {
			delete(result.AddrTtls, addr)
			dropped = true
		}
	}
	if dropped && len(result.AddrTtls) == 0 {
		return newDohQueryResult()
	}
	return result
}
