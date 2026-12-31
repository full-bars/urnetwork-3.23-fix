package connect

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// net_http_doh_regional.go -- the regional dns resolver recommendations.
//
// Ported from connect v0.0.0-20261017075543-c8d8cdf536a8
// (net_http_doh_regional.go), adapted to this tree:
//   - The remote plain-dns lists carry each operator's v6 address beside its
//     v4 one, so a regional recommendation is walked by operator across both
//     families (knownDnsServerPairs, dualStackList) instead of being v4-only.
//     A region that publishes no v6 resolver keeps a v4-only recommendation,
//     and the resolver then walks the v4 list.
//   - This tree's RegionalDnsResolverSettings() keeps its existing shape,
//     including DnsUpgradeMaskAddress and the v4 remote list; the v6 remote
//     list is added on top of it.
//   - The bootstrap control-DoH presets (RegionalControlDohServer and
//     RegionalControlDohUrls) stay as this tree already has them.
//
// a well known regional dns server, associated to a country code. Ipv6 is
// empty where the operator publishes no v6 resolver (or none is known).
type RegionalDnsServer struct {
	CountryCode string
	Name        string
	Ipv4        string
	Ipv6        string
}

// the well known regional dns servers, associated to country codes.
// these are suggestions that clients can surface when connected to the region
var regionalDnsServers = []*RegionalDnsServer{
	{CountryCode: "cn", Name: "Alidns", Ipv4: "223.5.5.5", Ipv6: "2400:3200::1"},
	{CountryCode: "cn", Name: "DNSPod/Tencent", Ipv4: "119.29.29.29", Ipv6: "2402:4e00::"},
	{CountryCode: "ru", Name: "Yandex.DNS", Ipv4: "77.88.8.8", Ipv6: "2a02:6b8::feed:0ff"},
	// ru's National DNS (NSDI) entries are its public recursive resolvers,
	// a.res-nsdi.ru and b.res-nsdi.ru, not its authoritative root server
	// a.auth-nsdi.ru (195.208.6.1), which offers no recursion.
	{CountryCode: "ru", Name: "National DNS (NSDI)", Ipv4: "195.208.4.1"},
	{CountryCode: "ru", Name: "National DNS (NSDI)", Ipv4: "195.208.5.1"},
	{CountryCode: "ir", Name: "Shecan", Ipv4: "178.22.122.100"},
	{CountryCode: "ir", Name: "Electro", Ipv4: "78.157.42.100"},
	{CountryCode: "kz", Name: "Cloudflare", Ipv4: "1.1.1.1", Ipv6: "2606:4700:4700::1111"},
	{CountryCode: "kz", Name: "Quad9", Ipv4: "9.9.9.10", Ipv6: "2620:fe::10"},
}

// Why the lists are what they are (upstream connect net_http_doh_regional.go,
// 2026-11-11): each server must be a public address that answers recursive
// queries from any network in its country. ir has Shecan and Electro (403.online
// was a private address). tr has no list because DoH works in Turkey. tm has no
// list because no resolver there could be verified. kz has Cloudflare and Quad9
// (it named only Google, which upstream removed). ru's NSDI entries are its
// recursive resolvers (the old 195.208.6.1 is an authoritative server).

// RegionalDnsServers enumerates the well known regional dns servers
func RegionalDnsServers() []*RegionalDnsServer {
	return regionalDnsServers
}

// a well known regional DoH server a user can take as a bootstrap DoH server
// for the control names (net_http_doh_control.go), associated to a country
// code. DohUrlIpv6 is empty where the operator serves no v6 DoH endpoint whose
// certificate names its v6 address.
type RegionalControlDohServer struct {
	CountryCode string
	Name        string
	DohUrlIpv4  string
	DohUrlIpv6  string
	Format      DohFormat
}

// the presets of the bootstrap DoH setting. Each was checked to answer RFC
// 8484 wire format (an application/dns-message GET and POST) with a
// certificate whose SAN carries the url's ip, which is what the DoH client
// verifies (2026-10-04), and again under its operator's DoH name, which the DoH
// client sends and verifies the certificate against (dohOperatorTlsNames).
// Alidns's v6 endpoints present a certificate without their v6 addresses and
// DNSPod serves no v6 DoH, so the cn presets are v4.
//
// ru's are Yandex.DNS's unfiltered service, the operator of ru's first plain
// resolver, at both of its v4 addresses (answering RFC 8484 GET and POST with
// the name and without it). Until now ru had plain resolvers only, which a
// control-name lookup reaches last (BootstrapPlainDnsReserve), so a Russian
// network that black-holes the default DoH servers left it nothing encrypted
// to ask first. Its v6 endpoints answer under the name, but the certificate
// names none of its v6 addresses, so as with Alidns the ru presets are v4. A
// domestic resolver sees the control names it is asked, and only a user who
// declares Russia as the connection region asks it.
var regionalControlDohServers = []*RegionalControlDohServer{
	{CountryCode: "cn", Name: "Alidns", DohUrlIpv4: "https://223.5.5.5/dns-query", Format: DohFormatWire},
	{CountryCode: "cn", Name: "Alidns", DohUrlIpv4: "https://223.6.6.6/dns-query", Format: DohFormatWire},
	{CountryCode: "cn", Name: "DNSPod/Tencent", DohUrlIpv4: "https://1.12.12.12/dns-query", Format: DohFormatWire},
	{CountryCode: "cn", Name: "DNSPod/Tencent", DohUrlIpv4: "https://120.53.53.53/dns-query", Format: DohFormatWire},
	{CountryCode: "ru", Name: "Yandex.DNS", DohUrlIpv4: "https://77.88.8.8/dns-query", Format: DohFormatWire},
	{CountryCode: "ru", Name: "Yandex.DNS", DohUrlIpv4: "https://77.88.8.1/dns-query", Format: DohFormatWire},
}

// The bootstrap DoH server urls recommended for a country, v4 and v6, or none
// when there is no recommendation. This is the single source of the presets the
// apps offer (through the sdk).
func RegionalControlDohUrls(countryCode string) (dohUrlsIpv4 []string, dohUrlsIpv6 []string) {
	countryCode = strings.ToLower(strings.TrimSpace(countryCode))
	for _, server := range regionalControlDohServers {
		if server.CountryCode != countryCode {
			continue
		}
		if server.DohUrlIpv4 != "" {
			dohUrlsIpv4 = append(dohUrlsIpv4, server.DohUrlIpv4)
		}
		if server.DohUrlIpv6 != "" {
			dohUrlsIpv6 = append(dohUrlsIpv6, server.DohUrlIpv6)
		}
	}
	return
}

// RegionalDnsResolverSettings is the recommended dns resolver settings for a
// region where the strong-privacy defaults (DoH / cert-pinned) are known not to
// work: unencrypted remote dns only, using the region's known-working servers
// in both families. nil when there is no regional recommendation and the
// universal resolver should be used. this is the single source of truth for
// the recommendation, used by both the apps (via the sdk) and the server proxy
// config
func RegionalDnsResolverSettings(countryCode string) *DnsResolverSettings {
	remoteDnsIpv4 := RegionalDnsServerIps(countryCode)
	if len(remoteDnsIpv4) == 0 {
		return nil
	}
	return &DnsResolverSettings{
		EnableRemoteDns:       true,
		DnsUpgradeMaskAddress: DefaultDnsUpgradeMaskAddress,
		RemoteDnsIpv4:         remoteDnsIpv4,
		RemoteDnsIpv6:         RegionalDnsServerIpv6s(countryCode),
	}
}

// RegionalDnsServerIps returns the recommended dns server ipv4 addresses for a
// country, or nil when there is no recommendation
func RegionalDnsServerIps(countryCode string) []string {
	countryCode = strings.ToLower(countryCode)
	var ips []string
	for _, server := range regionalDnsServers {
		if server.CountryCode == countryCode {
			ips = append(ips, server.Ipv4)
		}
	}
	return ips
}

// RegionalDnsServerIpv6s returns the recommended dns server ipv6 addresses for
// a country, or nil when none of its servers publishes one. A region can have
// a v4 recommendation and no v6 one; the resolver then walks the v4 list.
func RegionalDnsServerIpv6s(countryCode string) []string {
	countryCode = strings.ToLower(countryCode)
	var ips []string
	for _, server := range regionalDnsServers {
		if server.CountryCode == countryCode && server.Ipv6 != "" {
			ips = append(ips, server.Ipv6)
		}
	}
	return ips
}

// Ingress dns is the resolution of the names a provider needs to reach the
// platform itself. The ingress country is the country the operator declared the
// machine connects from. It is stored only on the machine and is never sent.
// It never applies to the extender's DNS forwarder or to traffic carried for
// others (those settings do not set DohSettings.FollowIngressCountry).

// NormalizeIngressCountryCode is the stored form: lower case and trimmed.
func NormalizeIngressCountryCode(countryCode string) string {
	return strings.ToLower(strings.TrimSpace(countryCode))
}

// IngressDnsStrategy is the DoH presets asked ahead of the default DoH servers
// for one country. It has no plain resolvers: a picked region is encrypted only.
type IngressDnsStrategy struct {
	CountryCode string
	DohUrlsIpv4 []string
	DohUrlsIpv6 []string
}

// IngressDnsStrategyForCountry reads the per-country tables. No country and a
// country with no recommendation take the defaults.
func IngressDnsStrategyForCountry(countryCode string) *IngressDnsStrategy {
	countryCode = NormalizeIngressCountryCode(countryCode)
	dohUrlsIpv4, dohUrlsIpv6 := RegionalControlDohUrls(countryCode)
	return &IngressDnsStrategy{
		CountryCode: countryCode,
		DohUrlsIpv4: dohUrlsIpv4,
		DohUrlsIpv6: dohUrlsIpv6,
	}
}

// IngressCountryCodes is the countries a user can pick, sorted: those with a
// recommendation.
func IngressCountryCodes() []string {
	seen := map[string]bool{}
	for _, server := range regionalControlDohServers {
		seen[server.CountryCode] = true
	}
	for _, server := range regionalDnsServers {
		seen[server.CountryCode] = true
	}
	countryCodes := make([]string, 0, len(seen))
	for countryCode := range seen {
		countryCodes = append(countryCodes, countryCode)
	}
	slices.Sort(countryCodes)
	return countryCodes
}

var (
	processIngressCountry    atomic.Pointer[string]
	ingressCountryGeneration atomic.Uint64
)

// ParseIngressCountryCode reads a setting value. "", "off" and "none" are no
// country. Any other value must be in IngressCountryCodes.
func ParseIngressCountryCode(value string) (string, error) {
	countryCode := NormalizeIngressCountryCode(value)
	switch countryCode {
	case "", "off", "none":
		return "", nil
	}
	if !slices.Contains(IngressCountryCodes(), countryCode) {
		return "", fmt.Errorf("connection region must be off or one of %s", strings.Join(IngressCountryCodes(), ", "))
	}
	return countryCode, nil
}

// SetIngressCountryCode sets the country of the process. Running caches whose
// settings follow it (DohSettings.FollowIngressCountry) use it on their next
// lookup.
func SetIngressCountryCode(value string) error {
	countryCode, err := ParseIngressCountryCode(value)
	if err != nil {
		return err
	}
	setIngressPolicy(countryCode)
	return nil
}

// RequireEncryptedPlatformDNS uses only encrypted defaults when the
// operator's selection is unknown. It is not a user-selectable country.
func RequireEncryptedPlatformDNS() { setIngressPolicy("unknown") }

func setIngressPolicy(countryCode string) {
	ingressWork.Lock()
	defer ingressWork.Unlock()
	previous := processIngressCountry.Load()
	if previous != nil && *previous == countryCode {
		return
	}
	processIngressCountry.Store(&countryCode)
	for _, cancel := range ingressWork.active {
		cancel()
	}

	ingressCountryGeneration.Add(1)
}

// A process whose setting is owned by another one (a standalone daemon, an
// operator child, either side of a takeover) re-reads the policy at use.
var ingressSource atomic.Pointer[func() string]
var ingressRead sync.Mutex

// The lock makes a removed source final: a read that is already running cannot
// store its old value after SetIngressSource returns. read must not call back
// into the ingress settings.
func SetIngressSource(read func() string) {
	ingressRead.Lock()
	defer ingressRead.Unlock()
	if read == nil {
		ingressSource.Store(nil)
	} else {
		ingressSource.Store(&read)
	}
}

// IngressCountryCode is the country of the process, "" when none is picked.
func IngressCountryCode() string {
	if ingressSource.Load() != nil {
		func() {
			ingressRead.Lock()
			defer ingressRead.Unlock()
			if read := ingressSource.Load(); read != nil {
				setIngressPolicy((*read)())
			}
		}()
	}
	if countryCode := processIngressCountry.Load(); countryCode != nil {
		return *countryCode
	}
	return ""
}

// ingressDohSettings is settings with the country's DoH presets ahead of the
// default servers. The defaults stay. The plain steps go, see
// effectiveDohSettings. It never writes to the caller's values.
func ingressDohSettings(settings *DohSettings, countryCode string) *DohSettings {
	strategy := IngressDnsStrategyForCountry(countryCode)
	if strategy.CountryCode == "" || settings.DnsResolverSettings == nil {
		return settings
	}
	copied := *settings
	copied.IngressCountryCode = strategy.CountryCode
	copied.BootstrapPlainDnsDomains = nil
	copied.BootstrapPlainDnsReserve = 0
	resolver := *settings.DnsResolverSettings
	named := []string{}
	lead := func(urls []string, servers []DohServer) []DohServer {
		if len(urls) == 0 || !resolver.EnableRemoteDoh {
			return servers
		}
		ordered := []DohServer{}
		for _, u := range urls {
			ordered = append(ordered, DohServer{Url: u, Format: DohFormatWire})
			named = append(named, u)
		}
		for _, server := range servers {
			if !slices.Contains(urls, server.Url) {
				ordered = append(ordered, server)
			}
		}
		return ordered
	}
	resolver.RemoteDohServersIpv4 = lead(strategy.DohUrlsIpv4, resolver.RemoteDohServersIpv4)
	resolver.RemoteDohServersIpv6 = lead(strategy.DohUrlsIpv6, resolver.RemoteDohServersIpv6)
	copied.NamedRemoteDohUrls = slices.Concat(settings.NamedRemoteDohUrls, named)
	copied.presetDohUrls = named
	copied.DnsResolverSettings = &resolver
	return &copied
}
