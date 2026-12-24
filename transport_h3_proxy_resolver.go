package connect

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sync"
)

func (self *PlatformTransport) usesProxyH3() bool {
	return self.clientStrategy != nil && self.clientStrategy.settings != nil &&
		self.clientStrategy.ConnectSettings().ProxySettings != nil &&
		self.clientStrategy.H3ExtenderConfig() == nil
}

func (self *PlatformTransport) configureProxyH3() {
	if self.targetMode == TransportModeH1 ||
		(self.targetMode == TransportModeAuto &&
			self.modePreference(TransportModeH3) == modePreferenceNone &&
			self.modePreference(TransportModeH3Dns) == modePreferenceNone &&
			self.modePreference(TransportModeH3DnsPump) == modePreferenceNone) {
		return
	}
	if self.settings.H3PacketConnFactory == nil || self.settings.H3ProxyUDPAllowed == nil {
		self.refuseProxyH3(proxyH3NoFactory)
		return
	}
	settings := proxyH3DohSettings(self.clientStrategy)
	if settings == nil {
		self.refuseProxyH3(proxyH3ResolverFailed)
		return
	}
	self.proxyH3Resolver = &proxyH3Resolver{settings: settings}
}

// The provider wakes parked fallback runners as soon as the slot has a usable
// verdict. Rechecking at endpoint creation protects the intervening work.
func (self *PlatformTransport) waitProxyH3UDP(ctx context.Context) (<-chan struct{}, bool) {
	if self.proxyH3Resolver == nil || self.settings.H3ProxyUDPChanged == nil {
		return nil, true
	}
	for {
		changed := self.settings.H3ProxyUDPChanged()
		if self.settings.H3ProxyUDPAllowed() {
			return changed, ctx.Err() == nil
		}
		self.refuseProxyH3(proxyH3NotOK)
		select {
		case <-ctx.Done():
			return nil, false
		case <-changed:
		}
	}
}

// checkProxyH3Admission is repeated before resolution and before each packet
// endpoint is opened. Direct transports keep their existing behavior.
func (self *PlatformTransport) checkProxyH3Admission() error {
	if !self.usesProxyH3() {
		return nil
	}
	if self.settings.H3PacketConnFactory == nil || self.settings.H3ProxyUDPAllowed == nil {
		return self.refuseProxyH3(proxyH3NoFactory)
	}
	if self.proxyH3Resolver == nil {
		return self.refuseProxyH3(proxyH3ResolverFailed)
	}
	if !self.settings.H3ProxyUDPAllowed() {
		return self.refuseProxyH3(proxyH3NotOK)
	}
	return nil
}

// proxyH3DohSettings creates an isolated resolver configuration whose only
// name lookup path is remote DoH over the strategy's proxy stream dialer.
// The returned settings are not enough to enable H3: the caller must also
// enforce the slot's UDP verdict and own the packet endpoint.
func proxyH3DohSettings(strategy *ClientStrategy) *DohSettings {
	if strategy == nil || strategy.settings == nil {
		return nil
	}
	connect := *strategy.ConnectSettings()
	// ConnectSettings puts any override ahead of SOCKS, including an override
	// with a nil function. Only the built-in SOCKS dialer proves the route.
	if connect.ProxySettings == nil || connect.DialContextSettings != nil {
		return nil
	}
	settings := internalDohSettings(strategy.DohSettings(), nil)
	// named servers may be host names, or out of the proxy's reach
	settings.fixedServers = true
	servers := remoteDohServers(settings, settings.IpVersion)
	if len(servers) == 0 {
		return nil
	}
	for _, server := range slices.Concat(servers, settings.DnsResolverSettings.BackupDohServersIpv4, settings.DnsResolverSettings.BackupDohServersIpv6) {
		endpoint, err := url.Parse(server.Url)
		if err != nil || endpoint.Scheme != "https" {
			return nil
		}
		// The SOCKS stream receives bootstrap IPs. A name would enter the
		// regular proxy dialer's optional local target resolution path.
		if ip, err := netip.ParseAddr(endpoint.Hostname()); err != nil || ip.Zone() != "" {
			return nil
		}
	}
	settings.DnsResolverSettings.EnableRemoteDoh = true
	settings.DnsResolverSettings.EnableLocalDoh = false
	settings.DnsResolverSettings.EnableRemoteDns = false
	settings.DnsResolverSettings.EnableLocalDns = false
	settings.BootstrapPlainDnsDomains = nil
	settings.disableStaleAnswers = true
	settings.DialContextSettings = &DialContextSettings{
		DialContext: connect.DialContext,
	}
	return settings
}

// proxyH3Resolver owns one bounded TTL cache and its HTTP connections. A
// transport that stays on H1 never allocates the cache.
type proxyH3Resolver struct {
	settings *DohSettings
	mu       sync.Mutex
	cache    *DohCache
	closed   bool
}

func (self *proxyH3Resolver) dohCache() (*DohCache, error) {
	self.mu.Lock()
	defer self.mu.Unlock()
	if self.closed {
		return nil, net.ErrClosed
	}
	if self.cache == nil {
		self.cache = NewDohCache(self.settings)
		self.cache.httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	return self.cache, nil
}

func (self *proxyH3Resolver) close() {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.closed = true
	if self.cache != nil {
		self.cache.Close()
		self.cache = nil
	}
}

func (self *proxyH3Resolver) closeIdleConnections() {
	self.mu.Lock()
	defer self.mu.Unlock()
	if self.cache != nil {
		self.cache.CloseIdleConnections()
	}
}

// resolve uses only proxy DoH for a name. IP literals do not
// need a lookup, but still obey the pin and control-family policy.
func (self *proxyH3Resolver) resolve(ctx context.Context, address string, ipFamily int) (*net.UDPAddr, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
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
		if ip.Zone() != "" {
			return nil, fmt.Errorf("proxy H3 cannot relay a scoped UDP address")
		}
		if ipFamily != 0 && ipLiteralFamily(host) != ipFamily {
			return nil, fmt.Errorf("proxy H3 address is not ipv%d", ipFamily)
		}
		self.mu.Lock()
		closed := self.closed
		self.mu.Unlock()
		if closed {
			return nil, net.ErrClosed
		}
		return &net.UDPAddr{IP: net.IP(ip.AsSlice()), Port: port}, nil
	}
	cache, err := self.dohCache()
	if err != nil {
		return nil, err
	}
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
