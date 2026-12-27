package connect

import (
	"context"
	"net"
	"net/netip"
	"net/url"
)

// SetPlatformNames makes a strategy of these settings resolve the platform's
// names over DoH while a connection region is picked (SetIngressCountryCode).
// The names are the network domain of each url (api.example.com gives
// example.com, so the connect, extender and family names are included).
// Without a region nothing changes, and a proxied strategy never takes the
// internal resolver.
func (self *ClientStrategySettings) SetPlatformNames(platformUrls ...string) {
	for _, platformUrl := range platformUrls {
		u, err := url.Parse(platformUrl)
		if err != nil || u.Hostname() == "" || net.ParseIP(u.Hostname()) != nil {
			continue
		}
		self.InternalDohDomains = append(self.InternalDohDomains, ExtenderNetworkHostName(u.Hostname()))
	}
	self.InternalDohOnlyWithIngressCountry = true
}

// LookupPlatformIpv4 resolves a platform name for a caller that dials an
// address itself. With no connection region it is the host resolver. With one
// it is DoH, the region's servers first, and never the host resolver.
func LookupPlatformIpv4(ctx context.Context, host string) ([]netip.Addr, error) {
	if IngressCountryCode() == "" {
		return dialResolver(nil).LookupNetIP(ctx, "ip4", host)
	}
	settings := DefaultDohSettings()
	settings.FollowIngressCountry = true
	addrs := []netip.Addr{}
	for addr := range DohQuery(ctx, 4, "A", settings, host) {
		addrs = append(addrs, addr)
	}
	if len(addrs) == 0 {
		return nil, &net.DNSError{Err: "no DoH answer", Name: host}
	}
	return addrs, nil
}
