package connect

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// net_http_platform_names.go -- the platform's own names while a connection
// region is picked (SetIngressCountryCode).
//
// With a region these names are looked up over encrypted DNS only. There is no
// plain fallback and no switch for one. The rule holds for the process: every
// shared name lookup of this package asks platformNameEncryptedOnly first, so a
// dial path that was built without SetPlatformNames cannot leak a name either.
// Without a region nothing here changes a lookup.

// Register before reading policy. A change cancels outstanding lookups
// synchronously, including callers waiting on a shared cache.
var ingressWork = struct {
	sync.Mutex
	active map[context.Context]context.CancelFunc
}{active: make(map[context.Context]context.CancelFunc)}

func ingressLookup(ctx context.Context) (context.Context, func()) {
	child, cancel := context.WithCancel(ctx)
	ingressWork.Lock()
	ingressWork.active[child] = cancel
	ingressWork.Unlock()
	return child, func() {
		cancel()
		ingressWork.Lock()
		delete(ingressWork.active, child)
		ingressWork.Unlock()
	}
}

// The registered platform domains. The public platform is always included.
var platformDomains atomic.Pointer[[]string]
var platformDomainsLock sync.Mutex

// ProtectPlatformNames registers the network domain of each url as a platform
// domain of this process. SetPlatformNames calls it. A caller with a connect
// url on another domain than its api url registers that one too.
func ProtectPlatformNames(platformUrls ...string) {
	platformDomainsLock.Lock()
	defer platformDomainsLock.Unlock()
	domains := slices.Clone(protectedPlatformDomains())
	for _, domain := range normalizeInternalDohDomains(platformUrlDomains(platformUrls)) {
		if !slices.Contains(domains, domain) {
			domains = append(domains, domain)
		}
	}
	platformDomains.Store(&domains)
}

func protectedPlatformDomains() []string {
	if domains := platformDomains.Load(); domains != nil {
		return *domains
	}
	return dohPublicPlatformDomains
}

func platformUrlDomains(platformUrls []string) []string {
	domains := []string{}
	for _, platformUrl := range platformUrls {
		u, err := url.Parse(platformUrl)
		if err != nil || u.Hostname() == "" || net.ParseIP(u.Hostname()) != nil {
			continue
		}
		domains = append(domains, ExtenderNetworkHostName(u.Hostname()))
	}
	return domains
}

// platformNameEncryptedOnly reports whether host is a platform name that must
// not be asked in plain DNS now.
func platformNameEncryptedOnly(host string) bool {
	return isPlatformName(host) && IngressCountryCode() != ""
}

// IsPlatformName reports whether host is under a registered platform domain.
func IsPlatformName(host string) bool { return isPlatformName(host) }

func isPlatformName(host string) bool {
	host = normalizeInternalDohName(host)
	if host == "" {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	for _, domain := range protectedPlatformDomains() {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

// SetPlatformNames makes a strategy of these settings resolve the platform's
// names over DoH while a connection region is picked (SetIngressCountryCode).
// The names are the network domain of each url (api.example.com gives
// example.com, so the connect, extender and family names are included).
// Without a region nothing changes, and a proxied strategy never takes the
// internal resolver.
func (self *ClientStrategySettings) SetPlatformNames(platformUrls ...string) {
	self.InternalDohDomains = append(self.InternalDohDomains, platformUrlDomains(platformUrls)...)
	self.InternalDohOnlyWithIngressCountry = true
	ProtectPlatformNames(platformUrls...)
}

// The cache behind lookups that have no strategy of their own. It is built on
// first use and only while a region is picked.
var platformNameCache struct {
	lock     sync.Mutex
	cache    *DohCache
	settings func() *DohSettings
}

func platformNameDohCache() *DohCache {
	platformNameCache.lock.Lock()
	defer platformNameCache.lock.Unlock()
	if platformNameCache.cache == nil {
		settings := DefaultDohSettings()
		if platformNameCache.settings != nil {
			settings = platformNameCache.settings()
		}
		settings.FollowIngressCountry = true
		platformNameCache.cache = NewDohCache(settings)
	}
	return platformNameCache.cache
}

// lookupPlatformNameEncrypted resolves over DoH for the families the network
// permits ("tcp", "udp4", "ip6" and so on).
func lookupPlatformNameEncrypted(ctx context.Context, network string, host string) ([]netip.Addr, error) {
	return resolveDohDialAddrs(ctx, platformNameDohCache(), network, host)
}

// lookupIPAddrGuarded is resolver.LookupIPAddr with the platform name rule.
func lookupIPAddrGuarded(ctx context.Context, resolver *net.Resolver, host string) ([]net.IPAddr, error) {
	ctx, done := ingressLookup(ctx)
	defer done()
	if !platformNameEncryptedOnly(host) {
		return resolver.LookupIPAddr(ctx, host)
	}
	resolved, err := lookupPlatformNameEncrypted(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	addrs := make([]net.IPAddr, 0, len(resolved))
	for _, addr := range resolved {
		addrs = append(addrs, net.IPAddr{IP: net.IP(addr.AsSlice()), Zone: addr.Zone()})
	}
	return addrs, nil
}

// LookupPlatformNetIP resolves a name for a caller that dials an address
// itself. network is "ip", "ip4" or "ip6". It is the host resolver, except for a
// platform name while a connection region is picked: that name goes to DoH and
// never to the host resolver.
func LookupPlatformNetIP(ctx context.Context, network string, host string) ([]netip.Addr, error) {
	ctx, done := ingressLookup(ctx)
	defer done()
	if platformNameEncryptedOnly(host) {
		return lookupPlatformNameEncrypted(ctx, network, host)
	}
	return dialResolver(nil).LookupNetIP(ctx, network, host)
}

// PlatformDialContext is dialContext with the same rule: a platform name is
// resolved over DoH and dialed by address while a region is picked. Every other
// dial is passed on as it is.
func PlatformDialContext(dialContext DialContextFunction) DialContextFunction {
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || !isPlatformName(host) {
			return dialContext(ctx, network, address)
		}
		ctx, done := ingressLookup(ctx)
		defer done()
		if IngressCountryCode() == "" {
			return dialContext(ctx, network, address)
		}
		addrs, err := lookupPlatformNameEncrypted(ctx, network, host)
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(network, "udp") {
			// a udp dial sends nothing, so there is no failure to race on
			return dialContext(ctx, network, net.JoinHostPort(addrs[0].String(), port))
		}
		return dialInternalDohAddrs(ctx, network, port, addrs, dialContext)
	}
}

// EncryptedDialContext is PlatformDialContext for every name, for a caller that
// must not send any name in plain DNS while a region is picked (a seed mirror).
func EncryptedDialContext(dialContext DialContextFunction) DialContextFunction {
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || net.ParseIP(host) != nil {
			return dialContext(ctx, network, address)
		}
		ctx, done := ingressLookup(ctx)
		defer done()
		if IngressCountryCode() == "" {
			return dialContext(ctx, network, address)
		}
		addrs, err := lookupPlatformNameEncrypted(ctx, network, host)
		if err != nil {
			return nil, err
		}
		return dialInternalDohAddrs(ctx, network, port, addrs, dialContext)
	}
}

var errPlainDnsRefused = errors.New("plain DNS is not used while a connection region is set")

type lookupReportKey struct{}
type lookupReport struct{ asked, usable atomic.Bool }

// WithPlatformLookupReport scopes DNS evidence to one sign-in. Any usable
// family wins, regardless of reply order or unrelated mirror lookups.
func WithPlatformLookupReport(ctx context.Context) (context.Context, func() bool) {
	r := new(lookupReport)
	return context.WithValue(ctx, lookupReportKey{}, r), func() bool { return r.asked.Load() && !r.usable.Load() && IngressCountryCode() != "" }
}

func noteLookupResult(ctx context.Context, host string, usable bool) {
	if r, ok := ctx.Value(lookupReportKey{}).(*lookupReport); ok && platformNameEncryptedOnly(host) {
		if usable {
			r.usable.Store(true)
		}
		r.asked.Store(true)
	}
}

// IgnoredRegionDnsServers counts the named servers that a connection region
// does not use: plain DNS servers, and DoH servers named by a host name, whose
// own address would need a plain lookup.
func IgnoredRegionDnsServers(servers DnsServers) (plain int, namedDoh int) {
	plain = len(servers.PlainIpv4) + len(servers.PlainIpv6)
	for _, dohUrl := range servers.DohUrls {
		if !literalDohUrl(dohUrl) {
			namedDoh += 1
		}
	}
	return
}

func literalDohUrl(dohUrl string) bool {
	u, err := url.Parse(dohUrl)
	if err != nil {
		return false
	}
	_, err = netip.ParseAddr(u.Hostname())
	return err == nil
}

// encryptedOnlyDohSettings drops every server that needs or is plain DNS. It
// never writes to the caller's values.
func encryptedOnlyDohSettings(settings *DohSettings) *DohSettings {
	copied := *settings
	resolver := *settings.DnsResolverSettings
	literal := func(servers []DohServer) []DohServer {
		kept := []DohServer{}
		for _, server := range servers {
			if literalDohUrl(server.Url) {
				kept = append(kept, server)
			}
		}
		return kept
	}
	literalUrls := func(urls []string) []string {
		kept := []string{}
		for _, dohUrl := range urls {
			if literalDohUrl(dohUrl) {
				kept = append(kept, dohUrl)
			}
		}
		return kept
	}
	resolver.RemoteDohServersIpv4 = literal(resolver.RemoteDohServersIpv4)
	resolver.RemoteDohServersIpv6 = literal(resolver.RemoteDohServersIpv6)
	resolver.LocalDohServersIpv4 = literal(resolver.LocalDohServersIpv4)
	resolver.LocalDohServersIpv6 = literal(resolver.LocalDohServersIpv6)
	resolver.BackupDohServersIpv4 = literal(resolver.BackupDohServersIpv4)
	resolver.BackupDohServersIpv6 = literal(resolver.BackupDohServersIpv6)
	resolver.RemoteDohUrlsIpv4 = literalUrls(resolver.RemoteDohUrlsIpv4)
	resolver.RemoteDohUrlsIpv6 = literalUrls(resolver.RemoteDohUrlsIpv6)
	resolver.LocalDohUrlsIpv4 = literalUrls(resolver.LocalDohUrlsIpv4)
	resolver.LocalDohUrlsIpv6 = literalUrls(resolver.LocalDohUrlsIpv6)
	copied.NamedRemoteDohUrls = literalUrls(copied.NamedRemoteDohUrls)
	resolver.EnableRemoteDns, resolver.EnableLocalDns = false, false
	resolver.RemoteDnsIpv4, resolver.RemoteDnsIpv6 = nil, nil
	resolver.LocalDnsIpv4, resolver.LocalDnsIpv6 = nil, nil
	copied.DnsResolverSettings = &resolver
	return &copied
}
