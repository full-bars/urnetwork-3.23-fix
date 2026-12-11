package connect

import (
	"context"
	"fmt"
	"net"
	"net/netip"
)

// checkProxyH3Admission is repeated before resolution and before each packet
// endpoint is opened. Direct transports keep their existing behavior.
func (self *PlatformTransport) checkProxyH3Admission() error {
	if self.clientStrategy == nil || self.clientStrategy.settings == nil || self.clientStrategy.ConnectSettings().ProxySettings == nil {
		return nil
	}
	if self.settings.H3PacketConnFactory == nil || self.settings.H3ProxyUDPAllowed == nil || !self.settings.H3ProxyUDPAllowed() {
		return fmt.Errorf("proxy H3 is unavailable")
	}
	return nil
}

// proxyH3DohSettings creates an isolated resolver configuration whose only
// name lookup path is remote DoH over the strategy's proxy stream dialer.
// The returned settings are not enough to enable H3: the caller must also
// enforce the slot's UDP verdict and own the packet endpoint.
func proxyH3DohSettings(strategy *ClientStrategy) *DohSettings {
	if strategy == nil || strategy.settings == nil || strategy.ConnectSettings().ProxySettings == nil {
		return nil
	}
	settings := internalDohSettings(strategy.DohSettings(), nil)
	settings.DnsResolverSettings.EnableRemoteDoh = true
	settings.DnsResolverSettings.EnableLocalDoh = false
	settings.DnsResolverSettings.EnableRemoteDns = false
	settings.DnsResolverSettings.EnableLocalDns = false
	settings.BootstrapPlainDnsDomains = nil
	settings.DialContextSettings = &DialContextSettings{
		DialContext: strategy.ConnectSettings().DialContext,
	}
	return settings
}

// resolveProxyH3UDPAddr uses only proxy DoH for a name. IP literals do not
// need a lookup, but still obey the pin and control-family policy.
func resolveProxyH3UDPAddr(ctx context.Context, strategy *ClientStrategy, address string, ipFamily int) (*net.UDPAddr, error) {
	settings := proxyH3DohSettings(strategy)
	if settings == nil {
		return nil, fmt.Errorf("proxy H3 resolver unavailable")
	}
	host, portString, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if host == "" {
		return nil, fmt.Errorf("proxy H3 destination has no host")
	}
	port, err := parseControlUDPPort(address, portString)
	if err != nil {
		return nil, err
	}
	ipFamily = normalizeIpFamily(ipFamily)
	network, err := pinnedDialNetwork("udp", ipFamily)
	if err != nil {
		return nil, err
	}
	network, err = controlDialNetwork(network, address)
	if err != nil {
		return nil, err
	}
	if ipFamily != 0 && pinnedFamilyPolicyConflict(ipFamily) {
		return nil, fmt.Errorf("ipv%d is disabled by the control family policy", ipFamily)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ipFamily != 0 && ipLiteralFamily(host) != ipFamily {
			return nil, fmt.Errorf("proxy H3 address is not ipv%d", ipFamily)
		}
		return &net.UDPAddr{IP: net.IP(ip.AsSlice()), Port: port, Zone: ip.Zone()}, nil
	}
	cache := NewDohCache(settings)
	defer cache.Close()
	addrs, err := resolveFirstDohDialAddrs(ctx, cache, network, host)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("proxy H3 DoH returned no usable address")
	}
	ip := addrs[0]
	return &net.UDPAddr{IP: net.IP(ip.AsSlice()), Port: port, Zone: ip.Zone()}, nil
}
