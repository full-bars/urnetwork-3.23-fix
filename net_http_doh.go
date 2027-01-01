package connect

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	mathrand "math/rand"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/exp/maps"
	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/idna"

	"golang.org/x/net/http2"
)

// dohFailureCount is the interval counter the health heartbeat consumes: it
// reads as failures since the previous read. It is a delta by design and must
// not be persisted.
var dohFailureCount atomic.Int64

// dohFailureTotal is the cumulative counterpart exported as
// urnet_doh_failures_total. The interval counter above cannot feed a
// "_total" series: reading it with Swap(0) made the exported value reset to
// zero on every scrape, so neither rate() nor a cross-restart delta could use
// it. It is persisted with the other cumulative counters
// (metrics_persist.go).
var dohFailureTotal atomic.Int64

func GetDohFailureCount() uint64 {
	return uint64(dohFailureCount.Swap(0))
}

// GetDohFailureTotal returns the cumulative DoH failure count.
func GetDohFailureTotal() uint64 {
	return uint64(max(dohFailureTotal.Load(), 0))
}

var dohErrThrottle = newLogThrottle(5 * time.Minute)

func shouldLogDohErr() (bool, int64) { return dohErrThrottle.Allow(time.Now()) }

func DefaultDohSettings() *DohSettings {
	return &DohSettings{
		ConnectSettings: *DefaultConnectSettings(),
		// both families when the host has global IPv6, else 4 (see defaultDohIpVersion)
		IpVersion:                   defaultDohIpVersion(),
		MissExpiration:              300 * time.Second,
		LocalExpiration:             300 * time.Second,
		MinCacheTtl:                 30 * time.Second,
		BootstrapPlainDnsReserve:    2 * time.Second,
		BootstrapPlainDnsExpiration: 60 * time.Second,
		CacheMaxEntries:             4096,
		MaxConcurrentResolutions:    64,
		// staggered hedge: a slow/dead primary fires one redundant server per
		// 750ms wave instead of all at once; a winning answer stops the rest.
		DohServerStagger: 750 * time.Millisecond,
		// a named handshake through a working path has the server's hello in
		// well under a second, so one that has not after 4s is a dropped
		// name, and the nameless retry still has as long
		NamedTlsTimeout:     4 * time.Second,
		DnsResolverSettings: DefaultDnsResolverSettings(),
	}
}

// the resolver tries the following sequence until there is a found record:
// 1. if enable remote doh, remote doh
// 2. if enable local doh, local doh (host-dialed, e.g. a sidecar resolver)
// 3. if enable remote dns, remote dns
// 4. if enable local dns, local dns
//
// the remote doh servers are queried in parallel and the first server to return records wins
// (see dohQueryWithClientResult). each server carries its format: the defaults below use the
// RFC 8484 wire format on :443, and a server named with the JSON format is asked with
// application/dns-json (dohQueryJson). a server addressed by ip is dialed under the name its
// operator serves DoH under, and its certificate is verified against that name (DohTlsServerName).
// https://developers.cloudflare.com/1.1.1.1/encryption/dns-over-https/
//
// The defaults are Cloudflare (1.1.1.1 and 1.0.0.1), Quad9 unfiltered (9.9.9.10), and DNS.SB
// (185.222.222.222 and 45.11.45.11) over RFC 8484 wire format. Neither the defaults nor the
// regional lists name Google Public DNS or OpenDNS; a user can still name any of them in their
// own settings.
func DefaultDnsResolverSettings() *DnsResolverSettings {
	return &DnsResolverSettings{
		EnableRemoteDoh: true,
		EnableLocalDns:  true,
		RemoteDohServersIpv4: []DohServer{
			{Url: "https://1.1.1.1/dns-query", Format: DohFormatWire},         // Cloudflare
			{Url: "https://9.9.9.10/dns-query", Format: DohFormatWire},        // Quad9, unfiltered
			{Url: "https://1.0.0.1/dns-query", Format: DohFormatWire},         // Cloudflare
			{Url: "https://185.222.222.222/dns-query", Format: DohFormatWire}, // DNS.SB
			{Url: "https://45.11.45.11/dns-query", Format: DohFormatWire},     // DNS.SB
		},
		// the same operators over IPv6. Used only when the host has global IPv6
		// (IpVersion 0, see defaultDohIpVersion); each is dialed under its operator's name.
		RemoteDohServersIpv6: []DohServer{
			{Url: "https://[2606:4700:4700::1111]/dns-query", Format: DohFormatWire}, // Cloudflare
			{Url: "https://[2620:fe::10]/dns-query", Format: DohFormatWire},          // Quad9, unfiltered
			{Url: "https://[2606:4700:4700::1001]/dns-query", Format: DohFormatWire}, // Cloudflare
			{Url: "https://[2a09::]/dns-query", Format: DohFormatWire},               // DNS.SB
			{Url: "https://[2a11::]/dns-query", Format: DohFormatWire},               // DNS.SB
		},
		// asked only when none of the servers above responded. Each one asked
		// learns the name, so these lists are for names the provider itself
		// needs. Names it resolves for others use CarriedDohSettings.
		BackupDohServersIpv4: []DohServer{
			{Url: "https://223.5.5.5/dns-query", Format: DohFormatWire},     // AliDNS
			{Url: "https://1.12.12.12/dns-query", Format: DohFormatWire},    // DNSPod
			{Url: "https://77.88.8.8/dns-query", Format: DohFormatWire},     // Yandex, unfiltered
			{Url: "https://86.54.11.100/dns-query", Format: DohFormatWire},  // DNS4EU, unfiltered
			{Url: "https://94.140.14.140/dns-query", Format: DohFormatWire}, // AdGuard, unfiltered
		},
		// the same backups over IPv6, used when the host consults IPv6. DNSPod
		// publishes no IPv6 DoH address: doh.pub has no AAAA record and its
		// public DNS IPv6 address does not answer DoH.
		BackupDohServersIpv6: []DohServer{
			{Url: "https://[2400:3200::1]/dns-query", Format: DohFormatWire},            // AliDNS
			{Url: "https://[2a02:6b8::feed:0ff]/dns-query", Format: DohFormatWire},      // Yandex, unfiltered
			{Url: "https://[2a13:1001::86:54:11:100]/dns-query", Format: DohFormatWire}, // DNS4EU, unfiltered
			{Url: "https://[2a10:50c0::1:ff]/dns-query", Format: DohFormatWire},         // AdGuard, unfiltered
		},
		// local plain-dns servers: host-side resolution, and the tunnel resolver
		// when the local-dns toggle is enabled. Quad9 (9.9.9.10) leads so the OS does
		// not auto-upgrade the tunnel resolver to encrypted DNS (which would bypass
		// the UpgradeMux); see the sdk's defaultTunnelDnsServersIpv4
		LocalDnsIpv4: []string{
			"9.9.9.10",        // Quad9, unfiltered
			"1.1.1.1",         // Cloudflare
			"1.0.0.1",         // Cloudflare
			"185.222.222.222", // DNS.SB
			"45.11.45.11",     // DNS.SB
		},
		LocalDnsIpv6: []string{
			"2620:fe::10",          // Quad9, unfiltered
			"2606:4700:4700::1111", // Cloudflare
			"2606:4700:4700::1001", // Cloudflare
			"2a09::",               // DNS.SB
			"2a11::",               // DNS.SB
		},
	}
}

type DohSettings struct {
	// The servers the owner named. A lookup asks them before the default servers,
	// so a network that drops the defaults does not delay them. MaxConnsPerHost
	// bounds each server on its own, so stalled defaults hold none of their
	// capacity.
	NamedRemoteDohUrls []string
	ConnectSettings
	// presetDohUrls are the NamedRemoteDohUrls that a connection region added.
	presetDohUrls []string
	// IngressCountryCode is the country the operator declared the machine
	// connects from, "" when none. With one, these settings ask no plain DNS.
	IngressCountryCode string
	// FollowIngressCountry applies the process country
	// (SetIngressCountryCode) to these settings. Set it only for the names the
	// provider needs to reach the platform.
	FollowIngressCountry bool
	// BootstrapPlainDnsDomains limits plain DNS fallback to these control domains.
	BootstrapPlainDnsDomains []string
	// BootstrapPlainDnsReserve bounds the fallback share while reserving at least
	// the same duration for the preceding resolvers.

	BootstrapPlainDnsReserve time.Duration
	// BootstrapPlainDnsExpiration caps the lifetime of fallback answers.
	BootstrapPlainDnsExpiration time.Duration
	IpVersion                   int
	MissExpiration              time.Duration
	LocalExpiration             time.Duration
	// MinCacheTtl floors the cache lifetime of a resolved record so very-low / zero-TTL records
	// don't re-resolve (a full fan-out) on nearly every query. 0 disables the floor.
	MinCacheTtl     time.Duration
	CacheMaxEntries int
	// The last part of a cached address answer's lifetime, as a fraction of
	// it, in which a lookup the answer serves also has the name resolved again
	// in the background (see net_http_doh_refresh.go). 0, the default, never
	// does, and the first lookup after the lifetime waits for the resolution.
	RefreshAheadFraction float64
	// Proxy H3 requires a fresh answer or a still-valid cached answer.
	disableStaleAnswers bool
	// fixedServers keeps the owner's named servers out of these settings.
	fixedServers bool
	// carriedNames marks settings for names resolved for others, whose answers
	// are passed on as given (checkDohAnswer).
	carriedNames bool
	// namedPlainDns is set while the plain DNS servers of these settings are the
	// owner's named ones (effectiveDohSettings).
	namedPlainDns bool
	// MaxConcurrentResolutions bounds in-flight resolutions (DohCache.resolveSem) so a burst
	// or flood of distinct names cannot fan out unbounded. 0 uses a sane default.
	MaxConcurrentResolutions int
	// MaxConcurrentHttpRequests hard-caps concurrent in-flight DoH HTTP requests (used by
	// the ported internal-DoH leaf). 0 uses the library default.
	MaxConcurrentHttpRequests int
	// DohServerStagger delays launching each additional DoH server within a fan-out: the first
	// server is queried immediately and each next one only if no answer has arrived within this
	// interval, so a healthy primary answers before the redundant servers fire (saving tunnel
	// bandwidth and parallel streams on the shared h2 connection). 0 fans out to all servers at
	// once (the old behavior). A winning server's answer stops further launches regardless.
	DohServerStagger time.Duration
	// How long, of TlsTimeout, the handshake under an operator's name may run
	// before the dial of that server's address retries without a name
	// (DohTlsServerName): a named handshake that has not had the server's
	// hello by then ends, and the nameless retry handshake gets what is left
	// of TlsTimeout. TCP dialing occurs outside the handshake budget. A
	// censor that drops a named handshake, rather than resetting it, is met
	// this way. Zero or negative, or not below TlsTimeout, gives the named
	// handshake all of TlsTimeout, and only a reset, an end of stream or a
	// refusal before the server's hello leads to the retry.
	NamedTlsTimeout time.Duration
	// ServerStatsSeed, when set, pre-loads the per-server success scores (url -> score, clamped
	// to dohSeedMaxScore) at construction so the weighted fan-out order starts from the last
	// session's experience instead of uniform-random. The cache's scores() exports the live
	// view for the owner to persist and pass back here on restart.
	ServerStatsSeed map[string]float64
	// ServerSpeedSeed, when set, pre-loads each server's smoothed successful response time in
	// milliseconds (url -> ms) at construction, so the fan-out also starts from the last
	// session's measured speeds. The cache's speeds() exports the live view for persistence.
	ServerSpeedSeed map[string]float64
	// MemoryTarget, when set, bounds resolution memory under load: each in-flight
	// DoH query reserves dohQueryReserveByteCount from it and releases on return.
	// nil = unbounded (the default; safe for typical provider memory).
	MemoryTarget        MemoryTarget
	DnsResolverSettings *DnsResolverSettings
}

// ResolverIp returns the network family string to pass to
// net.Resolver.LookupIP: "ip4" for IpVersion 4, "ip6" for IpVersion 6, and
// "ip" (both families) for any other value.
func (self *DohSettings) ResolverIp() string {
	switch self.IpVersion {
	case 4:
		return "ip4"
	case 6:
		return "ip6"
	default:
		return "ip"
	}
}

// DohFormat is the query encoding a DoH server speaks; the client picks the request format per
// server (see dohQueryWithClientResult).
type DohFormat string

const (
	// DohFormatJson is the Google-style JSON API (GET ?name=&type=, Accept application/dns-json).
	// Cloudflare and Google support it; it is the default for an empty format and for the legacy
	// RemoteDohUrls/LocalDohUrls fields.
	DohFormatJson DohFormat = "json"
	// DohFormatWire is RFC 8484 (GET ?dns=<base64url DNS message>, Accept application/dns-message).
	// Universally supported (Cloudflare, Google, Quad9, OpenDNS, ...).
	DohFormatWire DohFormat = "wire"
)

// DohServer is a DoH endpoint tagged with the query format it speaks.
type DohServer struct {
	Url    string    `json:"url"`
	Format DohFormat `json:"format,omitempty"` // empty == DohFormatJson
}

type DnsResolverSettings struct {
	EnableRemoteDoh bool `json:"enable_remote_doh,omitempty"`
	EnableLocalDoh  bool `json:"enable_local_doh,omitempty"`
	EnableRemoteDns bool `json:"enable_remote_dns,omitempty"`
	EnableLocalDns  bool `json:"enable_local_dns,omitempty"`
	// DnsUpgradeMaskAddress is the plain-DNS destination advertised under the
	// tunnel mask (ported from upstream net_http_doh.go at 20b29f79).
	DnsUpgradeMaskAddress string   `json:"dns_upgrade_mask_address,omitempty"`
	RemoteDohUrlsIpv4     []string `json:"remote_doh_urls_ipv4,omitempty"`
	RemoteDohUrlsIpv6     []string `json:"remote_doh_urls_ipv6,omitempty"`
	LocalDohUrlsIpv4      []string `json:"local_doh_urls_ipv4,omitempty"`
	LocalDohUrlsIpv6      []string `json:"local_doh_urls_ipv6,omitempty"`
	// the *DohServers fields carry a per-server format tag (json or RFC 8484 wire). the legacy
	// *DohUrls []string fields above are still honored and treated as json; prefer these for new
	// config and for any wire-only server (e.g. Quad9, OpenDNS).
	RemoteDohServersIpv4 []DohServer `json:"remote_doh_servers_ipv4,omitempty"`
	RemoteDohServersIpv6 []DohServer `json:"remote_doh_servers_ipv6,omitempty"`
	LocalDohServersIpv4  []DohServer `json:"local_doh_servers_ipv4,omitempty"`
	LocalDohServersIpv6  []DohServer `json:"local_doh_servers_ipv6,omitempty"`
	RemoteDnsIpv4        []string    `json:"remote_dns_ipv4,omitempty"`
	RemoteDnsIpv6        []string    `json:"remote_dns_ipv6,omitempty"`
	LocalDnsIpv4         []string    `json:"local_dns_ipv4,omitempty"`
	LocalDnsIpv6         []string    `json:"local_dns_ipv6,omitempty"`

	// BackupDohServersIpv4 and BackupDohServersIpv6 are asked only when no
	// server of the remote lists responded.
	BackupDohServersIpv4 []DohServer `json:"backup_doh_servers_ipv4,omitempty"`
	BackupDohServersIpv6 []DohServer `json:"backup_doh_servers_ipv6,omitempty"`

	// TlsConfig, if set, is used by the DoH HTTP clients in place of the system
	// roots: cert pinning, or trusting a local server's cert in tests. Not
	// serialized.
	TlsConfig *tls.Config `json:"-"`
}

func httpClientWithSettings(settings *DohSettings) *http.Client {
	return httpClientWithDialer(settings, settings.DialContext)
}

// httpClientWithDialer builds a DoH HTTP client over the given dialer, with
// counts of its own for the named handshakes of its dials.
func httpClientWithDialer(settings *DohSettings, dialContext DialContextFunction) *http.Client {
	return httpClientWithDialerCounts(settings, dialContext, &dohTlsNameCounts{})
}

// defaultMaxConcurrentHttpRequests bounds a resolver transport's connections per
// origin when DohSettings.MaxConcurrentHttpRequests is 0 (upstream's floor).
const defaultMaxConcurrentHttpRequests = 16

// dohTlsSessionCacheCapacity bounds one DoH client's tls session tickets
// (upstream's DohSettings.TlsSessionCacheCapacity default).
const dohTlsSessionCacheCapacity = 16

func maxConcurrentHttpRequests(settings *DohSettings) int {
	if 0 < settings.MaxConcurrentHttpRequests {
		return settings.MaxConcurrentHttpRequests
	}
	return defaultMaxConcurrentHttpRequests
}

// httpClientWithDialer builds a DoH HTTP client over the given dialer. Remote DoH
// uses the tun dialer (settings.DialContext); local DoH uses the host dialer.
// Every https dial makes its own tls handshake, under the name the server's
// operator serves DoH under (DohTlsServerName): net/http would hand an ip
// addressed server no name at all, and verify it against the address. Where the
// DoH verified-chain cache serves the client's tls configuration, each
// handshake verifies the server's chain through it, for the name that handshake
// carries (net_http_doh_tls.go).
func httpClientWithDialerCounts(settings *DohSettings, dialContext DialContextFunction, tlsNameCounts *dohTlsNameCounts) *http.Client {
	// few of the dials that ended requests leave go on (net_http_doh_left_dials.go)
	leftDials := &dohLeftDials{}
	tr := &http.Transport{
		// plain http urls only: every https dial is DialTLSContext's, below
		DialContext: leftDials.dialContext(dialContext),
		// keep the (typically single) DoH connection pooled across bursts so lookups don't
		// re-pay a TCP+TLS handshake over the tunnel
		IdleConnTimeout: 5 * time.Minute,
		// Request cancellation releases the in-flight semaphore, but net/http may keep
		// the reusable dial alive. Bound dialing, handshaking and pooled sockets per
		// resolver origin in this transport, including those detached dials (upstream
		// 358cefae).
		MaxConnsPerHost: maxConcurrentHttpRequests(settings),
	}
	if settings.DnsResolverSettings != nil {
		tr.TLSClientConfig = settings.DnsResolverSettings.TlsConfig
	}
	if tr.TLSClientConfig == nil {
		// The system roots: the public resolvers chain to ordinary web
		// authorities, none of them to the platform's pinned roots
		// (DefaultTlsConfig), which refused every default server. A host with
		// no certificate store gets the built-in public roots (dohRootCAs).
		tr.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    dohRootCAs(),
		}
	}
	// per-path TLS session resumption: a separate client session cache per
	// remote/local path lets the h2 connection reuse tickets without cross-path
	// linkage. A caller's config that already has a cache keeps it, and Go's own
	// verification.
	var chainVerifier *dohTlsChainVerifier
	if tr.TLSClientConfig.ClientSessionCache == nil {
		c := tr.TLSClientConfig.Clone()
		chainVerifier = newDohTlsChainVerifier(processDohTlsVerifiedChainCache, c, dohTlsSessionCacheCapacity, runtime.GOOS)
		if chainVerifier != nil {
			c.ClientSessionCache = chainVerifier.sessions
		} else {
			c.ClientSessionCache = tls.NewLRUClientSessionCache(dohTlsSessionCacheCapacity)
		}
		tr.TLSClientConfig = c
	}
	// most doh providers discontinued http1.1 late 2025; force h2 instead of the default
	// h1->h2 autonegotiate, since that no longer works.
	// see https://quad9.net/news/blog/doh-http-1-1-retirement/
	// ConfigureTransports (plural) returns the h2 transport so we can keep the connection
	// warm: ReadIdleTimeout sends keepalive PINGs while idle, which both holds the pooled
	// connection open across bursts and detects a dead tunnel so the next query re-dials
	// rather than stalling on a half-open connection.
	h2tr, err := http2.ConfigureTransports(tr)
	if err != nil {
		panic(err)
	}
	h2tr.ReadIdleTimeout = 30 * time.Second
	h2tr.PingTimeout = 15 * time.Second
	// The tcp dial, then the tls handshake under the server's name
	// (DohTlsServerName), unless the caller's tls config names one itself.
	// The config is cloned at each dial, after ConfigureTransports put h2 in
	// its offer, and the transport takes h2 from the negotiated protocol of
	// the *tls.Conn returned. The handshake is bounded by TlsTimeout, as the
	// transport bounds its own (TLSHandshakeTimeout, which a DialTLSContext
	// replaces). Zero or negative leaves it to the dial's context.
	//
	// An address that a known operator serves is dialed under the operator's
	// name first, for NamedTlsTimeout of TlsTimeout. When that handshake ends
	// before the server's hello, with no certificate seen, the same address is
	// dialed once more without a name, its certificate verified against the
	// address, inside what is left of TlsTimeout (net_http_doh_tls_name.go).
	log := loggerOrDefault(settings.Log)
	// The dial reads its timeouts from these and never settings, which reach
	// the cache's owner: net/http keeps the transport, and this dial with it,
	// after its connections end (dohHeldDial).
	tlsTimeout := settings.TlsTimeout
	namedTlsTimeout := settings.NamedTlsTimeout
	tr.DialTLSContext = leftDials.dialContext(func(ctx context.Context, network string, address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			host = address
		}
		// the handshake timers start after the tcp dial, so a slow dial does not
		// spend the time a handshake needs
		handshakeBound := func() (context.Context, context.CancelFunc) {
			if 0 < tlsTimeout {
				return context.WithTimeout(ctx, tlsTimeout)
			}
			return context.WithCancel(ctx)
		}
		// one handshake over conn under serverName, and whether the server's
		// first record was a ServerHello
		handshake := func(attemptCtx context.Context, conn net.Conn, serverName string) (*tls.Conn, bool, error) {
			config := tr.TLSClientConfig.Clone()
			config.ServerName = serverName
			if chainVerifier != nil {
				chainVerifier.configureDial(config)
			}
			watch := &dohServerHelloWatch{Conn: conn}
			tlsConn := tls.Client(watch, config)
			if err := tlsConn.HandshakeContext(attemptCtx); err != nil {
				conn.Close()
				return nil, watch.serverHello(), err
			}
			return tlsConn, true, nil
		}

		tlsServerName, operatorServed := DohTlsServerName(host)
		callerServerName := tr.TLSClientConfig.ServerName
		if callerServerName != "" || !operatorServed || tlsServerName == host {
			// one handshake: under the caller's name, the url's host name, or
			// by an address no known operator serves
			serverName := callerServerName
			if serverName == "" {
				serverName = tlsServerName
			}
			conn, err := dialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			handshakeCtx, handshakeCancel := handshakeBound()
			defer handshakeCancel()
			tlsConn, _, err := handshake(handshakeCtx, conn, serverName)
			if err != nil {
				return nil, err
			}
			return tlsConn, nil
		}

		conn, err := dialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		handshakeCtx, handshakeCancel := handshakeBound()
		defer handshakeCancel()
		namedCtx := handshakeCtx
		if 0 < namedTlsTimeout && (tlsTimeout <= 0 || namedTlsTimeout < tlsTimeout) {
			var namedCancel context.CancelFunc
			namedCtx, namedCancel = context.WithTimeout(handshakeCtx, namedTlsTimeout)
			defer namedCancel()
		}
		namedStart := time.Now()
		tlsConn, serverHello, namedErr := handshake(namedCtx, conn, tlsServerName)
		namedSpent := time.Since(namedStart)
		if namedErr == nil {
			tlsNameCounts.named.Add(1)
			return tlsConn, nil
		}
		// the server answered under the name (a certificate that does not
		// verify for the name above all), or no time is left: no retry
		var certificateErr *tls.CertificateVerificationError
		if serverHello || errors.As(namedErr, &certificateErr) || handshakeCtx.Err() != nil {
			return nil, namedErr
		}
		tlsNameCounts.namelessRetries.Add(1)
		retryErr := func() error {
			retryConn, err := dialContext(ctx, network, address)
			if err != nil {
				return err
			}
			// both handshakes share TlsTimeout, and neither counts its dial.
			// An address as the server name sends none, and verifies the
			// certificate against the address
			retryCtx, retryCancel := handshakeBound()
			if 0 < tlsTimeout {
				retryCancel()
				retryCtx, retryCancel = context.WithTimeout(ctx, max(tlsTimeout-namedSpent, time.Millisecond))
			}
			defer retryCancel()
			tlsConn, _, err = handshake(retryCtx, retryConn, host)
			return err
		}()
		if retryErr != nil {
			log.Infof("[doh]tls %s: the handshake under %s ended before the server's hello (%v), and the retry without a name failed (%v)", host, tlsServerName, namedErr, retryErr)
			return nil, fmt.Errorf("without a server name, after the handshake under %s ended before the server's hello (%v): %w", tlsServerName, namedErr, retryErr)
		}
		tlsNameCounts.nameless.Add(1)
		log.Infof("[doh]tls %s: the handshake under %s ended before the server's hello (%v); answered without a name", host, tlsServerName, namedErr)
		return tlsConn, nil
	})
	httpClient := &http.Client{
		Timeout:       settings.RequestTimeout,
		Transport:     tr,
		CheckRedirect: dohCheckRedirect,
	}
	return httpClient
}

// sharedDohCacheMu guards access to sharedDohCacheVal, a persistent DohCache
// set by the provider at startup. When non-nil, lookupProxyTarget in net.go
// resolves proxy target hostnames through it, gaining serve-stale, server
// scoring, and lifecycle integration.
var (
	sharedDohCacheMu  sync.Mutex
	sharedDohCacheVal *DohCache
)

// SetSharedDohCache registers a persistent DohCache for proxy target
// resolution. Safe to call at startup before any proxy dials.
func SetSharedDohCache(c *DohCache) {
	sharedDohCacheMu.Lock()
	sharedDohCacheVal = c
	sharedDohCacheMu.Unlock()
}

type DohCache struct {
	httpClient        *http.Client
	localHttpClient   *http.Client
	remoteResolver    *net.Resolver
	localResolver     *net.Resolver
	bootstrapLookupIP func(context.Context, string, string) ([]net.IP, error)
	settings          *DohSettings
	log               Logger

	// the named handshakes of both paths' dials, and their nameless retries
	// (net_http_doh_tls_name.go)
	tlsNameCounts *dohTlsNameCounts

	// remoteDnsNext and localDnsNext rotate the plain-dns server pick for a
	// dial that carries no per-lookup attempt counter (see dnsResolverAddrPick).
	// A lookup seeds its own counter from these, once per lookup.
	remoteDnsNext *atomic.Uint64
	localDnsNext  *atomic.Uint64

	stateLock             sync.Mutex
	queryResultExpiration map[DohKey]*DohResult
	// in-flight resolutions keyed by query: concurrent identical queries (retry storms, the
	// A/AAAA split, multi-client dups) coalesce onto one resolution (single-flight). guarded
	// by stateLock.
	inflight map[DohKey]*dohFlight
	// drops expired answers while nothing is stored, and the moment it is
	// armed for, zero when it is not (net_http_doh_cache_prune.go). Guarded by
	// stateLock.
	pruneTimer     *releasableTimer
	pruneTimerTime time.Time
	// set while a resolution ahead of an answer's end runs, one at a time
	// (net_http_doh_refresh.go). Guarded by stateLock.
	refreshing bool

	// stats ranks DoH servers by recent success so the fan-out order favors fast/recently
	// healthy servers; shared by the remote + local clients (one DohCache view).
	stats *serverStats

	// staleServeCount counts how many lookups were answered from a recently-expired
	// cache entry (RFC 8767 serve-stale) because the live resolution failed; a
	// provider can watch this to see resolver health degrading.
	staleServeCount atomic.Uint64

	// bounds concurrent resolutions so a flood of distinct names can't fan out unbounded
	resolveSem chan struct{}

	// memoryTarget is an optional global memory budget drawn per in-flight DoH
	// query (see dohQueryReserveByteCount). nil = unbounded.
	memoryTarget MemoryTarget

	// the server lists of the settings, built once for the cache's life
	servers *dohServerLists
	// the settings and lists under the named servers (view)
	currentView atomic.Pointer[dohView]
	// whether the primaries last gave no response
	primaryState dohPrimaryState

	// the dial paths held until Close lets go of them (dohHeldDial)
	heldDials []*dohHeldDial

	// lifecycleCtx is cancelled by Close(); in-flight DoH queries are derived
	// from it so a Close aborts them (and the merged h2 connection) promptly
	// instead of leaving goroutines parked until their own timeout.
	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc
	closeOnce       sync.Once
}

// A dial path a cache's dials go through until Close. net/http keeps an
// HTTP/2 connection's transport, and the transport's dial functions with it,
// until the connection's health check timer fires, so Close lets go of the
// path and a closed cache's dial functions keep none of its owner live.
// Every admitted dial derives its context from the cache's lifecycle context
// and is joined on Close, so a detached http.Transport dial is canceled and
// finished before Close returns.
type dohHeldDial struct {
	mu           sync.Mutex
	closed       bool
	dialContext  DialContextFunction
	lifecycleCtx context.Context
	wg           sync.WaitGroup
}

func newDohHeldDial(dialContext DialContextFunction) (*dohHeldDial, DialContextFunction) {
	return newDohHeldDialWithLifecycle(nil, dialContext)
}

func newDohHeldDialWithLifecycle(lifecycleCtx context.Context, dialContext DialContextFunction) (*dohHeldDial, DialContextFunction) {
	held := &dohHeldDial{
		dialContext:  dialContext,
		lifecycleCtx: lifecycleCtx,
	}
	return held, func(ctx context.Context, network string, address string) (net.Conn, error) {
		held.mu.Lock()
		if held.closed || held.dialContext == nil {
			held.mu.Unlock()
			return nil, context.Canceled
		}
		dc := held.dialContext
		lctx := held.lifecycleCtx
		held.wg.Add(1)
		held.mu.Unlock()
		defer held.wg.Done()

		if lctx != nil {
			dialCtx, dialCancel := context.WithCancel(ctx)
			stop := context.AfterFunc(lctx, dialCancel)
			defer func() {
				stop()
				dialCancel()
			}()
			return dc(dialCtx, network, address)
		}
		return dc(ctx, network, address)
	}
}

func (self *dohHeldDial) release() {
	self.mu.Lock()
	self.closed = true
	self.dialContext = nil
	self.lifecycleCtx = nil
	self.mu.Unlock()
	self.wg.Wait()
}

// dohServerLists caches the DoH and plain-DNS server lists built from
// DohSettings so queries and resolver dials do not rebuild them each time.
type dohServerLists struct {
	remoteDoh      []DohServer
	localDoh       []DohServer
	backupDoh      []DohServer
	remotePlain    []string
	localPlain     []string
	bootstrapPlain []string
}

func newDohServerLists(settings *DohSettings) *dohServerLists {
	remoteDoh := remoteDohServers(settings, settings.IpVersion)
	return &dohServerLists{
		remoteDoh:      remoteDoh,
		localDoh:       localDohServers(settings, settings.IpVersion),
		backupDoh:      backupDohServersFor(settings, remoteDoh, settings.IpVersion),
		remotePlain:    dnsResolverAddrs(settings, true, ""),
		localPlain:     dnsResolverAddrs(settings, false, ""),
		bootstrapPlain: bootstrapPlainDnsServers(settings, ""),
	}
}

func (self *dohServerLists) dnsResolverAddrs(settings *DohSettings, remote bool, network string) []string {
	if strings.HasSuffix(network, "6") || settings.IpVersion == 6 ||
		strings.HasSuffix(network, "4") || settings.IpVersion == 4 {
		return dnsResolverAddrs(settings, remote, network)
	}
	if remote {
		return self.remotePlain
	}
	return self.localPlain
}

func (self *dohServerLists) bootstrapPlainDnsServers(settings *DohSettings, network string) []string {
	if strings.HasSuffix(network, "6") || settings.IpVersion == 6 ||
		strings.HasSuffix(network, "4") || settings.IpVersion == 4 {
		return bootstrapPlainDnsServers(settings, network)
	}
	return self.bootstrapPlain
}

// dohFlight is one in-flight resolution shared by every caller waiting on the same query. the
// leader resolves, sets addrs/authoritative, then closes done to release the waiters.
type dohFlight struct {
	done  chan struct{}
	addrs []netip.Addr
	// the ones of addrs a dial tries first (DohResult.firstAddrs)
	kept          []netip.Addr
	authoritative bool
	// set by a resolution ahead of an answer's end that brought no address: a
	// lookup that joined it resolves for itself
	retry bool
}

func dnsResolverAddrs(settings *DohSettings, remote bool, network string) []string {
	var ipv4 []string
	var ipv6 []string
	if remote {
		ipv4 = settings.DnsResolverSettings.RemoteDnsIpv4
		ipv6 = settings.DnsResolverSettings.RemoteDnsIpv6
	} else {
		ipv4 = settings.DnsResolverSettings.LocalDnsIpv4
		ipv6 = settings.DnsResolverSettings.LocalDnsIpv6
	}

	switch {
	case strings.HasSuffix(network, "6") || settings.IpVersion == 6:
		if 0 < len(ipv6) {
			return ipv6
		}
		return ipv4
	case strings.HasSuffix(network, "4") || settings.IpVersion == 4:
		if 0 < len(ipv4) {
			return ipv4
		}
		return ipv6
	default:
		// both families, operator-paired and so interleaved v4 first: the
		// plain-dns dial hook walks this list one entry per resolver attempt
		// (see dnsResolverAddrPick), and one lookup's attempts walk
		// consecutive entries from its own start point, so the first two
		// attempts of a lookup cover both families whichever one the path
		// lacks, even while other lookups run.
		//
		// This replaces the older `if !hostHasGlobalIpv6() { ipv6 = nil }`
		// filter. That probe answered a question about the HOST from a
		// one-shot dial that does not re-run across a wifi/cellular switch,
		// and it could only ever suppress the v6 list -- never the v4 one --
		// so on a host whose v6 came up after the probe ran, v6 resolvers
		// stayed unreachable for the life of the process. The family a
		// lookup needs is decided per query by the record type instead (see
		// dnsLookupNetwork), and a family the path lacks now costs one
		// attempt rather than suppressing the other family for everyone.
		return dualStackList(ipv4, ipv6, knownDnsServerPairs)
	}
}

// dnsLookupNetwork is the net.Resolver network for a plain-dns lookup of one
// record type: an A query must look up ip4 and an AAAA query ip6, whatever the
// cache-wide IpVersion says, or the answer of one family would be cached under
// the other's key. The second result is false when IpVersion excludes the
// record type's family, in which case the lookup is skipped.
func dnsLookupNetwork(recordType string, ipVersion int) (string, bool) {
	switch recordType {
	case "A":
		return "ip4", ipVersion != 6
	case "AAAA":
		return "ip6", ipVersion != 4
	default:
		return "", false
	}
}

// dnsLookupNextKey is the context key carrying a lookup's own resolver attempt
// counter. It is a private type, so no other context value can collide with it
// and nothing outside this package can set one.
type dnsLookupNextKey struct{}

// dnsLookupCtx returns ctx carrying a per-lookup resolver attempt counter,
// seeded from shared's next value so this lookup's first attempt continues the
// shared rotation instead of every lookup starting on the same entry. The
// shared counter advances ONCE per lookup, not once per attempt: the attempts
// of one lookup walk consecutive entries, so no other lookup can move the
// rotation between a lookup's two attempts.
func dnsLookupCtx(ctx context.Context, shared *atomic.Uint64) context.Context {
	// one Add per lookup, not per attempt: the lookup claims the shared
	// counter's next slot, then rotates its own attempts from there.
	next := new(atomic.Uint64)
	next.Store(shared.Add(1) - 1)
	return context.WithValue(ctx, dnsLookupNextKey{}, next)
}

// dnsResolverAddrPick is the server ONE resolver attempt dials: the next entry
// in the family-filtered list, rotated per attempt. Round robin rather than a
// random pick, so a family the path lacks costs one attempt each time instead
// of a fresh coin flip -- over an operator-paired list a random choice can
// land on the same unreachable family on every retry of the same name, and
// each miss costs the caller a full resolver timeout.
//
// When ctx carries a per-lookup counter (DohCache.resolve sets one before each
// plain-dns lookup), that counter rotates the pick, so the attempts of one
// lookup stay consecutive however many other lookups run at the same time. A
// dial with no such counter in its ctx falls back to fallbackNext, the counter
// shared by the whole cache and resolver, so it still spreads across the
// configured servers instead of pinning the first.
func dnsResolverAddrPick(ctx context.Context, addrs []string, fallbackNext *atomic.Uint64) string {
	next := fallbackNext
	if perLookup, ok := ctx.Value(dnsLookupNextKey{}).(*atomic.Uint64); ok {
		next = perLookup
	}
	return addrs[int((next.Add(1)-1)%uint64(len(addrs)))]
}

func netIPAddr(ip net.IP) (netip.Addr, bool) {
	if ip4 := ip.To4(); ip4 != nil {
		addr, ok := netip.AddrFromSlice(ip4)
		return addr, ok
	}
	if ip16 := ip.To16(); ip16 != nil {
		addr, ok := netip.AddrFromSlice(ip16)
		return addr, ok
	}
	return netip.Addr{}, false
}

func authoritativeDnsMiss(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}

func NewDohCache(settings *DohSettings) *DohCache {
	// each resolver attempt takes the next server in the interleaved list
	// (dnsResolverAddrs), so a family the path lacks costs ONE attempt instead
	// of a coin flip per attempt: a random pick over an operator-paired list
	// can land on the same unreachable family every time a name is retried,
	// and the caller pays a full resolver timeout for each miss. A lookup's
	// attempts rotate its own counter (dnsLookupCtx), seeded from these.
	servers := newDohServerLists(settings)
	lifecycleCtx, lifecycleCancel := context.WithCancel(context.Background())
	remoteResolverHeld, remoteResolverDial := newDohHeldDialWithLifecycle(lifecycleCtx, settings.DialContext)
	remoteHttpHeld, remoteHttpDial := newDohHeldDialWithLifecycle(lifecycleCtx, wrapDohDial(settings.Log, dohRemoteDialPath(settings), settings.DialContext))
	netDialer := settings.NetDialer()
	localHttpHeld, localHttpDial := newDohHeldDialWithLifecycle(lifecycleCtx, wrapDohDial(settings.Log, dohPathHost, netDialer.DialContext))
	heldDials := []*dohHeldDial{remoteResolverHeld, remoteHttpHeld, localHttpHeld}

	remoteDnsNext := new(atomic.Uint64)
	localDnsNext := new(atomic.Uint64)
	// set below: the dials read the cache's current server lists
	var cache *DohCache
	remoteResolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			current, lists := cache.view()
			if current.IngressCountryCode != "" {
				return nil, errPlainDnsRefused
			}
			localAddrs := lists.dnsResolverAddrs(current, true, network)
			if len(localAddrs) == 0 {
				return nil, fmt.Errorf("no remote DNS resolvers configured")
			}
			localAddr := dnsResolverAddrPick(ctx, localAddrs, remoteDnsNext)
			addr = net.JoinHostPort(localAddr, port)
			return remoteResolverDial(ctx, network, addr)
		},
	}

	localResolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			current, lists := cache.view()
			if current.IngressCountryCode != "" {
				return nil, errPlainDnsRefused
			}
			localAddrs := lists.dnsResolverAddrs(current, false, network)
			if len(localAddrs) == 0 {
				return nil, fmt.Errorf("no local DNS resolvers configured")
			}
			localAddr := dnsResolverAddrPick(ctx, localAddrs, localDnsNext)
			addr = net.JoinHostPort(localAddr, port)
			return netDialer.DialContext(ctx, network, addr)
		},
	}

	maxResolutions := settings.MaxConcurrentResolutions
	if maxResolutions <= 0 {
		maxResolutions = 64
	}

	stats := newServerStats()
	stats.seed(settings.ServerStatsSeed)
	stats.seedSpeeds(settings.ServerSpeedSeed)

	// one count of the named handshakes and their nameless retries for both
	// paths (net_http_doh_tls_name.go)
	tlsNameCounts := &dohTlsNameCounts{}
	cache = &DohCache{
		httpClient:            httpClientWithDialerCounts(settings, remoteHttpDial, tlsNameCounts),
		localHttpClient:       httpClientWithDialerCounts(settings, localHttpDial, tlsNameCounts),
		tlsNameCounts:         tlsNameCounts,
		remoteResolver:        remoteResolver,
		localResolver:         localResolver,
		remoteDnsNext:         remoteDnsNext,
		localDnsNext:          localDnsNext,
		settings:              settings,
		log:                   loggerOrDefault(settings.Log),
		servers:               servers,
		heldDials:             heldDials,
		queryResultExpiration: map[DohKey]*DohResult{},
		inflight:              map[DohKey]*dohFlight{},
		stats:                 stats,
		resolveSem:            make(chan struct{}, maxResolutions),
		memoryTarget:          settings.MemoryTarget,
		lifecycleCtx:          lifecycleCtx,
		lifecycleCancel:       lifecycleCancel,
	}
	cache.bootstrapLookupIP = newBootstrapPlainDnsLookupWithView(cache.view, netDialer)
	return cache
}

// ServerScores returns the per-server success scores driving the fan-out order,
// for the owner to persist and pass back as ServerStatsSeed on the next
// construction (the remote and local clients share one stats table, so this is
// the cache's full view).
func (self *DohCache) ServerScores() map[string]float64 {
	return self.stats.scores()
}

// ServerSpeeds returns the per-server smoothed successful response times in
// milliseconds, for the owner to persist and pass back as ServerSpeedSeed on
// the next construction.
func (self *DohCache) ServerSpeeds() map[string]float64 {
	return self.stats.speeds()
}

// Warm performs a best-effort startup probe against the configured DoH servers
// for a synthetic domain so the server scorer (P2-2) has signal before real
// traffic arrives (upstream DohPathWarm). It runs in the background and never
// blocks startup or fails it; results only influence fan-out ordering. Safe to
// call once after construction.
func (self *DohCache) Warm() {
	warmCtx, warmCancel := context.WithCancel(self.lifecycleCtx)
	go func() {
		defer warmCancel()
		timer := time.NewTimer(0)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-warmCtx.Done():
			return
		}
		// probe the top servers (already ranked by any seed) rather than every
		// configured server to keep the warm-up cheap.
		settings, lists := self.view()
		servers := lists.remoteDoh
		if len(servers) == 0 {
			return
		}
		orderedUrls := urlsForServers(servers)
		if self.stats != nil {
			orderedUrls = self.stats.order(orderedUrls)
		}
		// cap the warm set
		const dohWarmMax = 4
		if len(orderedUrls) > dohWarmMax {
			orderedUrls = orderedUrls[:dohWarmMax]
		}
		serversByUrl := make(map[string]DohServer, len(servers))
		for _, s := range servers {
			serversByUrl[s.Url] = s
		}
		for _, url := range orderedUrls {
			select {
			case <-warmCtx.Done():
				return
			default:
			}
			server := serversByUrl[url]
			// the side effect of feeding the server stats is what we want; the
			// result itself is discarded.
			_ = dohQueryWithClientResult(warmCtx, self.httpClient, self.stats,
				[]DohServer{server}, settings.IpVersion,
				"A", settings, dohWarmDomain)
		}
	}()
}

// Forward resolves qType for domain and returns the raw RFC 8484 response
// wire, for a caller that speaks the dns protocol itself rather than asking
// for parsed addresses -- the extender's udp 53 forwarder (extender_dns.go).
// It follows the cache's configured path order (remote/tunnel DoH, then local
// DoH), races the servers of one path best recent performers first, and is not
// cached: the caller's stub caches by record TTL. usable is false when no
// server answered with a usable answer (NOERROR or NXDOMAIN).
func (self *DohCache) Forward(ctx context.Context, qType dnsmessage.Type, domain string) ([]byte, bool) {
	if self.settings == nil || self.lifecycleCtx.Err() != nil {
		return nil, false
	}
	name, err := Punycode(domain)
	if err != nil {
		return nil, false
	}
	forwardCtx, forwardCancel := context.WithTimeout(ctx, self.settings.RequestTimeout)
	defer forwardCancel()

	rs := self.settings.DnsResolverSettings
	if rs.EnableRemoteDoh {
		// self.servers, not the view: the forwarder answers strangers, who
		// must not reach the owner's named servers
		if response, ok := self.forwardTiered(forwardCtx, qType, name); ok {
			return response, true
		}
	}
	if rs.EnableLocalDoh {
		servers := self.servers.localDoh
		response, ok, _, _ := self.forwardRaw(forwardCtx, self.localHttpClient, self.settings, servers, qType, name)
		return response, ok
	}
	return nil, false
}

// forwardTiered is dohQueryTiered for a raw response.
func (self *DohCache) forwardTiered(ctx context.Context, qType dnsmessage.Type, name string) ([]byte, bool) {
	primaries := self.servers.remoteDoh
	backups := backupDohServers(self.servers)
	if 0 < len(backups) && self.primaryState.down() {
		reply := askWhileDown(ctx, self.lifecycleCtx, &self.primaryState, nil, self.settings, primaries, backups, func(ctx context.Context, settings *DohSettings, servers []DohServer) dohStageReply[[]byte] {
			response, ok, responded, exhausted := self.forwardRaw(ctx, self.httpClient, settings, servers, qType, name)
			answered := ok && dohWireHasAnswer(response, qType)
			return dohStageReply[[]byte]{value: response, answered: answered, miss: ok && !answered, final: ok, responded: responded, anyResponded: responded, exhausted: exhausted}
		}, nil)
		// only a usable response has a value
		if reply.capped {
			// the caller's stub must not keep it for the zone's negative ttl
			return clampDohNegativeTtl(reply.value, self.settings.MinCacheTtl), true
		}
		return reply.value, reply.value != nil
	}
	startTime := time.Now()
	response, ok, responded, exhausted := self.forwardRaw(ctx, self.httpClient, self.settings, primaries, qType, name)
	self.primaryState.observe(startTime, responded, exhausted)
	// the switch is read again: it may have been turned off since the lookup began
	if ok || len(backups) == 0 || !exhausted || ctx.Err() != nil || dohBackupDisabled.Load() {
		return response, ok
	}
	response, ok, _, _ = self.forwardRaw(ctx, self.httpClient, self.settings, backups, qType, name)
	return response, ok
}

// dohWireHasAnswer reports a usable response that holds a record of the type
// asked for, which NXDOMAIN and an empty answer do not.
func dohWireHasAnswer(response []byte, qType dnsmessage.Type) bool {
	var parser dnsmessage.Parser
	header, err := parser.Start(response)
	if err != nil || header.RCode != dnsmessage.RCodeSuccess || parser.SkipAllQuestions() != nil {
		return false
	}
	for {
		answer, err := parser.AnswerHeader()
		if err != nil {
			return false
		}
		if answer.Type == qType || qType == dnsmessage.TypeALL {
			return true
		}
		if parser.SkipAnswer() != nil {
			return false
		}
	}
}

// dohWireHasCompleteAnswer reports a response that holds a complete record of
// qType in its answer section.
func dohWireHasCompleteAnswer(response []byte, qType dnsmessage.Type) bool {
	var parser dnsmessage.Parser
	if _, err := parser.Start(response); err != nil {
		return false
	}
	if err := parser.SkipAllQuestions(); err != nil {
		return false
	}
	for {
		answer, err := parser.AnswerHeader()
		if err != nil {
			return false
		}
		complete := parser.SkipAnswer() == nil
		if answer.Type == qType || qType == dnsmessage.TypeALL {
			return complete
		}
		if !complete {
			return false
		}
	}
}

// forwardRaw races one path's servers for a raw response. The first usable
// answer wins and cancels the losers, so a dead server does not burn the whole
// request timeout after a winner is known. exhausted reports that every server
// was asked and none responded.
func (self *DohCache) forwardRaw(
	ctx context.Context,
	httpClient *http.Client,
	settings *DohSettings,
	servers []DohServer,
	qType dnsmessage.Type,
	name string,
) (response []byte, usable bool, responded bool, exhausted bool) {
	if len(servers) == 0 || settings.RequestTimeout <= 0 {
		return nil, false, false, false
	}
	// reserve memory from the optional budget; blocks until available (or ctx
	// ends). released on return. no-op when MemoryTarget is nil.
	if settings.MemoryTarget != nil {
		if !settings.MemoryTarget.Acquire(ctx, dohQueryReserveByteCount) {
			return nil, false, false, false
		}
		defer settings.MemoryTarget.Release(dohQueryReserveByteCount)
	}

	orderedServers := servers
	if len(servers) > 1 {
		orderedServers = serversByUrl(servers, self.stats.order(urlsForServers(servers)))
	}
	orderedServers = namedDohServersFirst(settings, orderedServers)
	queryCtx, queryCancel := context.WithCancel(ctx)
	defer queryCancel()

	type rawResult struct {
		data      []byte
		ok        bool
		responded bool
	}
	results := make(chan rawResult, len(orderedServers))
	stagger := settings.DohServerStagger
	var launched atomic.Int64
	// signaled when every launched server has failed, so the next server
	// launches at once instead of waiting out the full stagger after a refusal
	nextWave := make(chan struct{}, 1)
	go HandleError(func() {
		for i := range orderedServers {
			if 0 < i && 0 < stagger {
				timer := time.NewTimer(stagger)
				select {
				case <-timer.C:
				case <-nextWave:
					timer.Stop()
				case <-queryCtx.Done():
					timer.Stop()
					return
				}
			}
			server := orderedServers[i]
			launched.Add(1)
			go HandleError(func() {
				var generation uint64
				if self.stats != nil {
					generation = self.stats.timingGeneration()
				}
				start := time.Now()
				data, ok, responded := dohQueryWireRaw(queryCtx, httpClient, server.Url, qType, name)
				if self.stats != nil {
					self.stats.recordTimed(server.Url, ok, time.Since(start), generation)
				}
				select {
				case results <- rawResult{data: data, ok: ok, responded: responded}:
				case <-queryCtx.Done():
				}
			})
		}
	})

	completed := 0
	for range orderedServers {
		select {
		case <-ctx.Done():
			return nil, false, responded, dohExhausted(ctx, int(launched.Load()), len(orderedServers), responded)
		case result := <-results:
			completed++
			if result.ok {
				return result.data, true, true, false
			}
			responded = responded || result.responded
			if completed >= int(launched.Load()) {
				select {
				case nextWave <- struct{}{}:
				default:
				}
			}
		}
	}
	return nil, false, responded, dohExhausted(ctx, int(launched.Load()), len(orderedServers), responded)
}

// Close shuts the cache down: it cancels any in-flight DoH queries (derived from
// lifecycleCtx) and closes the idle HTTP connections so a provider restart /
// reconfig doesn't leave goroutines parked on half-open tunnels or late h2
// connections installing after shutdown. Idempotent.
func (self *DohCache) Close() {
	self.closeOnce.Do(func() {
		self.lifecycleCancel()
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.closePruneLocked()
		}()
		self.httpClient.CloseIdleConnections()
		self.localHttpClient.CloseIdleConnections()
		for _, held := range self.heldDials {
			held.release()
		}
	})
}

// pruneCacheLocked prunes the result cache to its configured size bound and
// drops entries that are no longer reachable: expired AND no longer
// serve-stale (beyond dohStaleServeBound). A successful resolve on any other
// key calls this for the WHOLE cache, so the condition must match the hit
// check in QueryResult: only drop entries that aren't currently serving
// traffic (or eligible to) — otherwise an unrelated successful resolve
// silently defeats serve-stale (RFC 8767) for every other key. The caller
// must hold stateLock.
func (self *DohCache) pruneCacheLocked(now time.Time, reserve int) {
	// Phase 1: delete expired + stale entries (O(n))
	for key, result := range self.queryResultExpiration {
		if !result.Valid(now, self.settings.MissExpiration) && !result.staleUsable(now) {
			delete(self.queryResultExpiration, key)
		}
	}

	maxEntries := self.settings.CacheMaxEntries
	excess := len(self.queryResultExpiration) + reserve - maxEntries
	if excess <= 0 {
		return
	}

	// Phase 2: collect remaining entries, sort by time, evict oldest.
	// O(n log n) instead of the previous O(n²) repeated full-scan loop.
	type timedEntry struct {
		key  DohKey
		time time.Time
	}
	entries := make([]timedEntry, 0, len(self.queryResultExpiration))
	for key, result := range self.queryResultExpiration {
		entries = append(entries, timedEntry{key, result.Time})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].time.Before(entries[j].time)
	})
	for i := 0; i < excess && i < len(entries); i++ {
		delete(self.queryResultExpiration, entries[i].key)
	}
}

// Query resolves a record to addresses, returning an empty slice both on an authoritative
// no-record answer and on a resolution failure. Use QueryResult to tell the two apart.
func (self *DohCache) Query(ctx context.Context, recordType string, domain string) []netip.Addr {
	addrs, _ := self.QueryResult(ctx, recordType, domain)
	return addrs
}

// QueryResult resolves a record and reports whether the answer was authoritative. authoritative
// is true when the resolver returned records or an authoritative no-record answer (NXDOMAIN /
// NODATA), and false when the resolution failed (timeout, ctx canceled, all resolvers errored)
// — a caller can map false+empty to SERVFAIL so a client retries instead of treating it as an
// authoritative "no address". Concurrent identical queries are coalesced onto one resolution
// (single-flight), and concurrent resolutions are bounded (MaxConcurrentResolutions).
func (self *DohCache) QueryResult(ctx context.Context, recordType string, domain string) ([]netip.Addr, bool) {
	answer := self.lookup(ctx, recordType, domain)
	return answer.addrs, answer.authoritative
}

// One lookup's answer. kept are the addresses a dial tries before the others,
// none without a resolution ahead of an answer's end.
type dohLookupAnswer struct {
	addrs         []netip.Addr
	kept          []netip.Addr
	authoritative bool
}

// lookup is QueryResult for a caller that dials the answer.
func (self *DohCache) lookup(ctx context.Context, recordType string, domain string) dohLookupAnswer {
	q := NewDohKey(recordType, domain)
	now := time.Now()

	var fl *dohFlight
	var leader bool
	var hit bool
	var hitAnswer dohLookupAnswer
	var refresh *dohFlight
	var refreshEnd time.Time
	var refreshStalePublic bool
	// the expired answer this lookup read, kept so a later eviction cannot
	// change the fallback or whether a private last-resort answer wins
	var staleAddrs []netip.Addr
	stalePublic := false
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()

		if r := self.queryResultExpiration[q]; r != nil {
			if r.Valid(now, self.settings.MissExpiration) {
				hit = true
				hitAnswer = dohLookupAnswer{addrs: r.Addrs(), kept: r.firstAddrs(), authoritative: true}
				refresh = self.takeRefreshLocked(q, r, now)
				if refresh != nil {
					refreshEnd = r.addrEnd()
					// a private last resort takes no public address away
					refreshStalePublic = slices.ContainsFunc(hitAnswer.addrs, func(addr netip.Addr) bool {
						return !addr.Unmap().IsPrivate()
					})
				}
				return
			}
			// expired but still within the serve-stale window: keep it so a
			// failed live resolution can fall back to it (RFC 8767). only
			// prune it once it ages out of dohStaleServeBound.
			if !r.staleUsable(now) {
				delete(self.queryResultExpiration, q)
			} else if !self.settings.disableStaleAnswers {
				staleAddrs = r.Addrs()
				for _, addr := range staleAddrs {
					if !addr.Unmap().IsPrivate() {
						stalePublic = true
						break
					}
				}
			}
		}
		// single-flight: lead a new resolution for this key, or join the one already running
		if existing, ok := self.inflight[q]; ok {
			fl = existing
		} else {
			fl = &dohFlight{done: make(chan struct{})}
			self.inflight[q] = fl
			leader = true
		}
	}()
	if hit {
		if refresh != nil {
			self.refresh(q, refresh, refreshEnd, refreshStalePublic)
		}
		return hitAnswer
	}

	if !leader {
		select {
		case <-fl.done:
			if fl.retry && ctx.Err() == nil {
				return self.lookup(ctx, recordType, domain)
			}
			return dohLookupAnswer{addrs: fl.addrs, kept: fl.kept, authoritative: fl.authoritative}
		case <-ctx.Done():
			return dohLookupAnswer{}
		}
	}

	// leader: resolve once, publish to any waiters, and drop the in-flight entry
	defer func() {
		self.stateLock.Lock()
		delete(self.inflight, q)
		self.stateLock.Unlock()
		close(fl.done)
	}()
	// bound concurrent resolutions; shed (empty + non-authoritative -> SERVFAIL) if a slot is
	// not free before this caller's ctx expires
	select {
	case self.resolveSem <- struct{}{}:
		defer func() { <-self.resolveSem }()
	case <-ctx.Done():
		return dohLookupAnswer{}
	}
	fl.addrs, fl.kept, fl.authoritative = self.resolve(ctx, q, now, stalePublic)
	// serve-stale (RFC 8767): a live resolution that failed entirely (no
	// addresses and not authoritative) should still serve a recently-expired
	// cached record this lookup read, so client traffic keeps flowing through
	// a resolver outage / exit failover instead of returning SERVFAIL, even
	// when another lookup evicts the entry meanwhile. An authoritative miss
	// (NXDOMAIN/NODATA) is never served stale.
	if len(fl.addrs) == 0 && !fl.authoritative && 0 < len(staleAddrs) {
		fl.addrs = staleAddrs
		fl.authoritative = false
		self.staleServeCount.Add(1)
	}
	return dohLookupAnswer{addrs: fl.addrs, kept: fl.kept, authoritative: fl.authoritative}
}

// resolve runs the resolver chain (remote DoH -> local DoH -> remote DNS -> local DNS) for one
// query, caches an authoritative result, and returns the addresses plus whether the answer was
// authoritative. it is not single-flighted itself; QueryResult coalesces concurrent callers.
// stalePublic is whether this lookup retained a stale public answer.
func (self *DohCache) resolve(ctx context.Context, q DohKey, now time.Time, stalePublic bool) (addrs []netip.Addr, kept []netip.Addr, authoritative bool) {
	// derive the DoH query context from the caller ctx AND the cache lifecycle,
	// so a Close() aborts in-flight queries promptly (P3-3). context.AfterFunc
	// cancels the query when lifecycleCtx ends; the caller's ctx still bounds
	// each query normally.
	dohCtx, dohCancel := context.WithCancel(ctx)
	if self.lifecycleCtx != nil {
		// stopped on return, or the cache keeps every lookup's context
		stopLifecycleCancel := context.AfterFunc(self.lifecycleCtx, dohCancel)
		defer stopLifecycleCancel()
	}
	defer dohCancel()

	resolverCtx := dohCtx
	settings, lists := self.view()
	// Read again before each plain step: a region may be picked while this
	// lookup runs.
	encryptedOnly := func() bool {
		return settings.IngressCountryCode != "" ||
			self.settings.FollowIngressCountry && IngressCountryCode() != "" ||
			platformNameEncryptedOnly(q.Domain)
	}
	if reserve := self.settings.BootstrapPlainDnsReserve; reserve > 0 && bootstrapPlainDnsName(self.settings, q.Domain) && !encryptedOnly() {
		if deadline, ok := dohCtx.Deadline(); ok {
			if share := min(reserve, time.Until(deadline)-reserve); share > 0 {
				var cancel context.CancelFunc
				resolverCtx, cancel = context.WithDeadline(dohCtx, deadline.Add(-share))
				defer cancel()
			}
		}
	}

	addrExpirations := map[netip.Addr]time.Time{}
	cacheMiss := false
	// a miss that dohMissHoldCap or a deadline ended is kept for MinCacheTtl only
	briefMiss := false
	minCacheTtl := self.settings.MinCacheTtl
	// set for an answer that only a fallback gave: a backup DoH server, the
	// bootstrap plain dns, a brief miss, or a private last-resort answer
	var hardExpiration time.Time
	capHardExpiration := func(limit time.Time) {
		if hardExpiration.IsZero() || limit.Before(hardExpiration) {
			hardExpiration = limit
		}
	}

	dohAsked := false
	dohResponded := false
	// private addresses of a public platform name, see checkDohAnswer
	var lastResortTtls map[netip.Addr]int
	// boundPlain starts the last-resort budget on the plain dns contexts; set
	// once those contexts exist below
	var boundPlain func()
	addLastResort := func(addr netip.Addr, ttl int) {
		if lastResortTtls == nil {
			lastResortTtls = map[netip.Addr]int{}
			if boundPlain != nil {
				boundPlain()
			}
		}
		lastResortTtls[addr] = ttl
	}

	if self.settings.DnsResolverSettings.EnableRemoteDoh {
		queryResult := dohQueryTieredWithProbe(resolverCtx, self.lifecycleCtx, self.httpClient, self.stats, &self.primaryState, nil, lists.remoteDoh, backupDohServers(lists), settings.IpVersion, q.RecordType, settings, q.Domain)
		dohAsked = true
		dohResponded = queryResult.Responded || queryResult.AnyResponded
		if queryResult.lastResortOnly() {
			lastResortTtls = queryResult.LastResortTtls
		}

		for addr, ttlSeconds := range queryResult.AddrTtls {
			addrExpirations[addr] = now.Add(max(time.Duration(ttlSeconds)*time.Second, minCacheTtl))
		}
		if queryResult.FromBackup && (0 < len(addrExpirations) || queryResult.Miss) {
			// a network can forge the answers of some backups, so the default
			// servers are asked again soon whatever the ttl says
			capHardExpiration(now.Add(self.settings.fallbackExpiration()))
			for addr, expireTime := range addrExpirations {
				if hardExpiration.Before(expireTime) {
					addrExpirations[addr] = hardExpiration
				}
			}
		}
		if len(addrExpirations) == 0 && lastResortTtls == nil && queryResult.Miss {
			cacheMiss = true
			briefMiss = queryResult.BriefMiss
		}
	}

	if len(addrExpirations) == 0 && self.settings.DnsResolverSettings.EnableLocalDoh {
		queryResult := dohQueryWithClientResult(resolverCtx, self.localHttpClient, self.stats, lists.localDoh, settings.IpVersion, q.RecordType, settings, q.Domain)
		dohAsked = true
		dohResponded = dohResponded || queryResult.Responded || queryResult.AnyResponded
		if queryResult.lastResortOnly() && lastResortTtls == nil {
			lastResortTtls = queryResult.LastResortTtls
		}

		for addr, ttlSeconds := range queryResult.AddrTtls {
			addrExpirations[addr] = now.Add(max(time.Duration(ttlSeconds)*time.Second, minCacheTtl))
		}
		if len(addrExpirations) == 0 && lastResortTtls == nil && queryResult.Miss {
			cacheMiss = true
		}
	}

	if dohResponded {
		recordDohResponse()
	}
	dohAddrCount := len(addrExpirations)

	// the plain-dns fallback is the only step that carries a family of its own:
	// an A query must look up ip4 and an AAAA query ip6, whatever the
	// cache-wide IpVersion says, or one family's answer would be cached under
	// the other's key. A record type with no address lookup (and a family
	// IpVersion excludes) skips the fallback entirely rather than asking the
	// resolver for an address the caller never wanted.
	lookupNetwork, lookupFamilyEnabled := dnsLookupNetwork(q.RecordType, self.settings.IpVersion)

	// with a last resort in hand, the plain dns steps are not waited for long;
	// a last resort recorded by one of them starts the same bound when it lands
	plainCtx := dohCtx
	var plainCancel, resolverPlainCancel context.CancelFunc
	defer func() {
		if plainCancel != nil {
			plainCancel()
		}
		if resolverPlainCancel != nil {
			resolverPlainCancel()
		}
	}()
	boundPlain = func() {
		if plainCancel != nil {
			return
		}
		plainCtx, plainCancel = context.WithTimeout(dohCtx, dohLastResortWait)
		resolverCtx, resolverPlainCancel = context.WithTimeout(resolverCtx, dohLastResortWait)
	}
	if lastResortTtls != nil {
		boundPlain()
	}

	if len(addrExpirations) == 0 && lookupFamilyEnabled && self.settings.DnsResolverSettings.EnableRemoteDns && !encryptedOnly() {
		// try the remote resolver. the per-lookup counter keeps this lookup's
		// resolver attempts consecutive whichever other lookups run meanwhile.
		resolvedIps, err := self.remoteResolver.LookupIP(dnsLookupCtx(resolverCtx, self.remoteDnsNext), lookupNetwork, q.Domain)
		if err == nil {
			publicAddrs, privateAddrs := checkPlainPlatformIps(settings, q.Domain, resolvedIps, settings.namedPlainDns)
			for _, addr := range publicAddrs {
				addrExpirations[addr] = now.Add(self.settings.LocalExpiration)
			}
			for _, addr := range privateAddrs {
				addLastResort(addr, int(minCacheTtl/time.Second))
			}
			if len(publicAddrs) == 0 && len(privateAddrs) == 0 && len(resolvedIps) == 0 {
				cacheMiss = true
			}
		} else if authoritativeDnsMiss(err) {
			cacheMiss = true
		} else {
			dohFailureCount.Add(1)
			dohFailureTotal.Add(1)
			if ok, suppressed := shouldLogDohErr(); ok {
				if suppressed > 100 {
					self.log.Infof("🚨 [doh] %d failures in last window — last: remote (%s) err = %s\n", suppressed+1, q.Domain, err)
				} else if suppressed > 0 {
					self.log.Infof("🌐 [doh] remote (%s) err = %s (%d suppressed)\n", q.Domain, err, suppressed)
				} else {
					self.log.Infof("🌐 [doh] remote (%s) err = %s\n", q.Domain, err)
				}
			}
		}
	}

	if len(addrExpirations) == 0 && lookupFamilyEnabled && self.settings.DnsResolverSettings.EnableLocalDns && !encryptedOnly() {
		// try the local resolver, with its own per-lookup counter
		resolvedIps, err := self.localResolver.LookupIP(dnsLookupCtx(resolverCtx, self.localDnsNext), lookupNetwork, q.Domain)
		if err == nil {
			publicAddrs, privateAddrs := checkPlainPlatformIps(settings, q.Domain, resolvedIps, settings.namedPlainDns)
			for _, addr := range publicAddrs {
				addrExpirations[addr] = now.Add(self.settings.LocalExpiration)
			}
			for _, addr := range privateAddrs {
				addLastResort(addr, int(minCacheTtl/time.Second))
			}
			if len(publicAddrs) == 0 && len(privateAddrs) == 0 && len(resolvedIps) == 0 {
				cacheMiss = true
			}
		} else if authoritativeDnsMiss(err) {
			cacheMiss = true
		} else {
			dohFailureCount.Add(1)
			dohFailureTotal.Add(1)
			if ok, suppressed := shouldLogDohErr(); ok {
				if suppressed > 0 {
					self.log.Infof("🌐 [doh] local (%s) err = %s (%d suppressed)\n", q.Domain, err, suppressed)
				} else {
					self.log.Infof("🌐 [doh] local (%s) err = %s\n", q.Domain, err)
				}
			}
		}
	}

	if lastResortTtls != nil {
		// a server gave an address, so this is no miss and the system resolver
		// may still find a public address
		cacheMiss = false
	}

	if len(addrExpirations) == 0 && !cacheMiss && lookupFamilyEnabled && plainCtx.Err() == nil && bootstrapPlainDnsName(self.settings, q.Domain) && !encryptedOnly() {
		// The scope check above matches the ASCII form of the name, so the
		// fallback asks for the same form. The pure-Go resolver rejects a name
		// in Unicode form before it sends a query.
		ips, err := self.bootstrapLookupIP(plainCtx, lookupNetwork, normalizeInternalDohName(q.Domain))
		if err == nil {
			publicAddrs, privateAddrs := checkPlainPlatformIps(settings, q.Domain, ips, settings.namedPlainDns)
			expiration := self.settings.fallbackExpiration()
			for _, addr := range publicAddrs {
				addrExpirations[addr] = now.Add(expiration)
				// serve-stale must not extend a fallback answer past its cap
				capHardExpiration(now.Add(expiration))
			}
			for _, addr := range privateAddrs {
				addLastResort(addr, int(minCacheTtl/time.Second))
			}
		}
	}

	if dohAsked && !dohResponded && dohAddrCount == 0 && 0 < len(addrExpirations) {
		recordDohPlainFallback(self.log)
	}

	if len(addrExpirations) == 0 && lastResortTtls != nil {
		// a server gave an address, so this is no miss
		cacheMiss = false
		// a public address still held from before wins (serve-stale)
		if !stalePublic {
			// kept briefly: a sinkhole must not last for its own ttl or serve stale
			for addr := range lastResortTtls {
				addrExpirations[addr] = now.Add(minCacheTtl)
			}
			capHardExpiration(now.Add(minCacheTtl))
		}
	}

	authoritative = 0 < len(addrExpirations) || cacheMiss
	if ctx.Err() == nil && authoritative {
		r := &DohResult{
			Time:            now,
			AddrExpirations: addrExpirations,
			Miss:            cacheMiss && len(addrExpirations) == 0,
			HardExpiration:  hardExpiration,
		}
		if r.Miss && briefMiss {
			capHardExpiration(now.Add(minCacheTtl))
			r.HardExpiration = hardExpiration
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()

			if previous := self.queryResultExpiration[q]; previous != nil && previous.refreshTaken {
				if r.Miss && previous.Valid(time.Now(), self.settings.MissExpiration) {
					// a resolution ahead of the end (net_http_doh_refresh.go)
					// takes no address that is still good
					return
				}
				r.follow(previous)
				kept = r.firstAddrs()
			}
			self.storeLocked(q, r, now)
		}()
	}

	return (&DohResult{
		Time:            now,
		AddrExpirations: addrExpirations,
	}).Addrs(), kept, authoritative
}

func DohQueryWithDefaults(ctx context.Context, recordType string, domains ...string) map[netip.Addr]int {
	return DohQuery(ctx, 0, recordType, DefaultDohSettings(), domains...)
}

// DohQueryTxt is the one-shot TXT query: the value of every TXT record of the
// name, its character strings joined, over the settings' servers with the same
// fan-out and hedging as an address query (DohQuery). Nothing is cached: its
// one caller runs it once per bootstrap pass and the value is a signed record
// that carries its own expiry (the extender dns bootstrap, E3).
func DohQueryTxt(ctx context.Context, settings *DohSettings, name string) []string {
	return dohQueryTxtWithState(ctx, settings, nil, name)
}

// dohQueryTxtWithState is DohQueryTxt for a caller that remembers silent primary
// servers between its queries.
func dohQueryTxtWithState(ctx context.Context, settings *DohSettings, state *dohPrimaryState, name string) []string {
	httpClient := httpClientWithSettings(settings)
	defer httpClient.CloseIdleConnections()

	// both families' servers: a txt answer has no family of its own
	effective := effectiveDohSettings(settings)
	return dohQueryTiered(
		ctx,
		httpClient,
		nil,
		state,
		nil,
		remoteDohServers(effective, 0),
		backupDohServers(newDohServerLists(effective)),
		0,
		"TXT",
		effective,
		name,
	).Txts
}

// return ip -> ttl (seconds)
// use `ipVersion=0` to try all versions
func DohQuery(ctx context.Context, ipVersion int, recordType string, settings *DohSettings, domains ...string) map[netip.Addr]int {
	httpClient := httpClientWithSettings(settings)
	defer httpClient.CloseIdleConnections()

	return DohQueryWithClient(
		ctx,
		httpClient,
		ipVersion,
		recordType,
		settings,
		domains...,
	)
}

func DohQueryWithClient(
	ctx context.Context,
	httpClient *http.Client,
	ipVersion int,
	recordType string,
	settings *DohSettings,
	domains ...string,
) map[netip.Addr]int {
	return dohQueryAddrTtlsWithState(ctx, httpClient, nil, nil, ipVersion, recordType, settings, domains...)
}

func dohQueryAddrTtlsWithState(
	ctx context.Context,
	httpClient *http.Client,
	state *dohPrimaryState,
	family *dohFamilyStage,
	ipVersion int,
	recordType string,
	settings *DohSettings,
	domains ...string,
) map[netip.Addr]int {
	effective := effectiveDohSettings(settings)
	// backups follow the asked ip version, not the settings' own
	primaries := remoteDohServers(effective, ipVersion)
	backups := backupDohServers(&dohServerLists{backupDoh: backupDohServersFor(effective, primaries, ipVersion)})
	return dohQueryTiered(ctx, httpClient, nil, state, family, primaries, backups, ipVersion, recordType, effective, domains...).usableTtls()
}

// dohServerUrls is the url view of a server list, for the pairing helpers.
func dohServerUrls(servers []DohServer) []string {
	urls := make([]string, len(servers))
	for i, server := range servers {
		urls[i] = server.Url
	}
	return urls
}

func dohServersFor(ipv4 []DohServer, ipv6 []DohServer, ipVersion int) []DohServer {
	switch ipVersion {
	case 4:
		return ipv4
	case 6:
		return ipv6
	default:
		// both families, operator-paired (see dualStackList): each v4 endpoint
		// followed by its operator's v6 endpoint, so a fan-out that launches
		// one endpoint per operator still reaches both families in its first
		// passes instead of walking every v4 endpoint before any v6 one. A
		// server configured in both lists keeps its v4 entry, which is the
		// first appearance.
		byUrl := make(map[string]DohServer, len(ipv4)+len(ipv6))
		for _, server := range ipv6 {
			byUrl[server.Url] = server
		}
		for _, server := range ipv4 {
			byUrl[server.Url] = server
		}
		servers := make([]DohServer, 0, len(ipv4)+len(ipv6))
		for _, url := range dualStackList(dohServerUrls(ipv4), dohServerUrls(ipv6), knownDohUrlPairs) {
			if server, ok := byUrl[url]; ok {
				servers = append(servers, server)
			}
		}
		return servers
	}
}

// legacyDohServers adapts the format-less *DohUrls []string fields as json servers.
func legacyDohServers(urls []string) []DohServer {
	servers := make([]DohServer, len(urls))
	for i, u := range urls {
		servers[i] = DohServer{Url: u, Format: DohFormatJson}
	}
	return servers
}

// remoteDohServers/localDohServers return the tagged servers for the ip version, with the legacy
// *DohUrls fields appended as json servers.
func remoteDohServers(settings *DohSettings, ipVersion int) []DohServer {
	rs := settings.DnsResolverSettings
	servers := append([]DohServer{}, dohServersFor(rs.RemoteDohServersIpv4, rs.RemoteDohServersIpv6, ipVersion)...)
	return append(servers, dohServersFor(legacyDohServers(rs.RemoteDohUrlsIpv4), legacyDohServers(rs.RemoteDohUrlsIpv6), ipVersion)...)
}

func localDohServers(settings *DohSettings, ipVersion int) []DohServer {
	rs := settings.DnsResolverSettings
	servers := append([]DohServer{}, dohServersFor(rs.LocalDohServersIpv4, rs.LocalDohServersIpv6, ipVersion)...)
	return append(servers, dohServersFor(legacyDohServers(rs.LocalDohUrlsIpv4), legacyDohServers(rs.LocalDohUrlsIpv6), ipVersion)...)
}

// serverStats tracks each DoH server's recent success rate over trailing time
// windows and its smoothed successful response time, so the fan-out order
// favors servers that have resolved most recently, most often, and faster. A
// dead server sinks to the exploration floor; a recovered one climbs back as
// live successes accrue. P2-2 (ported from upstream).
type serverStats struct {
	lock  sync.Mutex
	byUrl map[string]*serverStat
	// draw stands in for the uniform draw of each server's key in orderAt, by
	// url, so a test can force an order. nil draws from math/rand.
	draw func(dohUrl string) float64
	// timingGen increments when timings reset (a network change), so a sample
	// from a query that began on the old network is ignored.
	timingGen uint64
}

func newServerStats() *serverStats {
	return &serverStats{byUrl: map[string]*serverStat{}}
}

// dohServerWindows are the trailing spans over which each server's successful
// resolutions are counted (parallel index into serverStat.windows).
var dohServerWindows = []time.Duration{
	5 * time.Minute,
	15 * time.Minute,
	60 * time.Minute,
}

// dohServerWeightFloor keeps every server a small chance of being tried first
// (exploration), so a server that recovers can climb back even after a streak
// of failures.
const dohServerWeightFloor = 0.05

// dohLatencyAlpha is the EWMA weight of the newest successful response time.
const dohLatencyAlpha = 0.25

// dohSpeedWeightFloor bounds how much a slower server's latency discounts its
// success weight: a server at this floor (10x or more slower than the fastest)
// keeps this fraction of its success score, plus dohServerWeightFloor.
const dohSpeedWeightFloor = 0.1

// dohSeedMaxScore clamps a persisted per-server score on seed: high enough to
// make the last session's fastest server the clear first pick, low enough that
// a few live successes on another server can overturn a stale ordering.
const dohSeedMaxScore = 8.0

// dohStaleServeBound is how long after a record's TTL a previously-resolved
// address may still be served when a live resolution fails (RFC 8767
// serve-stale). This keeps client traffic flowing through a tunnel during a
// resolver outage / exit failover instead of hard-failing every lookup. Only
// address records are served stale — an authoritative miss (NXDOMAIN/NODATA)
// is never served stale, because serving a stale "this name exists" would be
// wrong once the name is actually withdrawn.
const dohStaleServeBound = 5 * time.Minute

const dohWarmDomain = "example.com"

// dohQueryReserveByteCount is the memory reserved per in-flight DoH query so the
// resolver's memory use scales with concurrency instead of spiking unbounded
// during a retry storm. Mirrors upstream; released when the query returns.
const dohQueryReserveByteCount = 16 * 1024

// MemoryTarget is an optional global memory budget the DoH cache draws from so
// resolution memory stays bounded under load. Acquire blocks until the bytes are
// available (or ctx ends); Release returns them. A nil *DohCache.memoryTarget is
// a no-op (unbounded). The provider supplies a real implementation (e.g. a
// fraction of container/cgroup memory) if it wants a hard cap.
type MemoryTarget interface {
	Acquire(ctx context.Context, bytes int64) bool
	Release(bytes int64)
}

// ByteBudget is a simple channel-backed MemoryTarget: it admits acquisitions
// while at least `capacity` bytes are unconsumed, blocking (via ctx) once full.
// Acquire returns false if ctx ends before bytes free up, so a caller can shed
// instead of deadlocking under memory pressure.
type ByteBudget struct {
	used atomic.Int64
	cap  int64
	wait chan struct{}
}

func NewByteBudget(capacity int64) *ByteBudget {
	return &ByteBudget{cap: capacity, wait: make(chan struct{}, 1)}
}

func (self *ByteBudget) Acquire(ctx context.Context, bytes int64) bool {
	if bytes > self.cap {
		return false
	}
	for {
		cur := self.used.Load()
		if cur+bytes <= self.cap {
			if self.used.CompareAndSwap(cur, cur+bytes) {
				return true
			}
			continue
		}
		// full: wait for a release or ctx end
		select {
		case <-ctx.Done():
			return false
		case <-self.wait:
		}
	}
}

func (self *ByteBudget) Release(bytes int64) {
	self.used.Add(-bytes)
	// nudge one waiter (if any); non-blocking
	select {
	case self.wait <- struct{}{}:
	default:
	}
}

// serverStat holds one tokenBucket per dohServerWindows span (parallel index),
// counting the server's successful resolutions, and the smoothed response time
// of those successes.
type serverStat struct {
	windows []tokenBucket
	// latencyMs is the EWMA of the server's successful response times, in
	// milliseconds; 0 means no timed success yet.
	latencyMs float64
	// latencyAt is when latencyMs was last updated, for aging it out.
	latencyAt time.Time
}

// tokenBucket is a sliding-window-counter approximation over a fixed span:
// current counts events in the current interval; previous the interval before
// it. The trailing-window estimate prorates previous by how much of it still
// falls within the last span.
type tokenBucket struct {
	epoch    int64
	current  float64
	previous float64
}

// roll advances the bucket to the interval containing now: a single-interval
// step shifts current->previous; a longer gap clears both (events fell out).
func (self *tokenBucket) roll(span time.Duration, now time.Time) {
	epoch := now.UnixNano() / int64(span)
	switch {
	case epoch == self.epoch:
	case epoch == self.epoch+1:
		self.previous = self.current
		self.current = 0
	default:
		self.previous = 0
		self.current = 0
	}
	self.epoch = epoch
}

func (self *tokenBucket) add(span time.Duration, now time.Time, n float64) {
	self.roll(span, now)
	self.current += n
}

// estimate returns the prorated event count over the trailing span ending at now.
func (self *tokenBucket) estimate(span time.Duration, now time.Time) float64 {
	self.roll(span, now)
	elapsed := now.UnixNano() - self.epoch*int64(span)
	frac := float64(int64(span)-elapsed) / float64(span)
	return self.current + self.previous*frac
}

// record credits a server with a successful resolution (ok == it returned
// records or an authoritative no-record answer); failures earn nothing and
// simply let the buckets decay.
func (self *serverStats) record(url string, ok bool) {
	self.recordAt(url, ok, time.Now())
}

func (self *serverStats) recordAt(url string, ok bool, now time.Time) {
	self.recordTimedAt(url, ok, 0, self.timingGeneration(), now)
}

// recordTimed credits a successful resolution and, when latency is positive,
// its response time in the server's smoothed timing. generation is the
// timingGeneration the query began under; a sample from before a network
// change reset is ignored. Failures and cancelled queries record nothing.
func (self *serverStats) recordTimed(url string, ok bool, latency time.Duration, generation uint64) {
	self.recordTimedAt(url, ok, latency, generation, time.Now())
}

func (self *serverStats) recordTimedAt(url string, ok bool, latency time.Duration, generation uint64, now time.Time) {
	if self == nil || !ok {
		return
	}
	self.lock.Lock()
	defer self.lock.Unlock()

	st := self.byUrl[url]
	if st == nil {
		st = &serverStat{windows: make([]tokenBucket, len(dohServerWindows))}
		self.byUrl[url] = st
	}
	for k, span := range dohServerWindows {
		st.windows[k].add(span, now, 1)
	}
	if generation == self.timingGen && 0 < latency {
		sampleMs := float64(latency) / float64(time.Millisecond)
		if st.latencyMs <= 0 || dohServerWindows[len(dohServerWindows)-1] < now.Sub(st.latencyAt) {
			st.latencyMs = sampleMs
		} else {
			st.latencyMs += dohLatencyAlpha * (sampleMs - st.latencyMs)
		}
		st.latencyAt = now
	}
}

// timingGeneration returns the current timing generation, captured before a
// query so a sample from before resetTimings is ignored.
func (self *serverStats) timingGeneration() uint64 {
	if self == nil {
		return 0
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	return self.timingGen
}

// resetTimings forgets every server's smoothed response time and ignores
// samples from queries that began before it (called on a network change). The
// success scores are kept.
func (self *serverStats) resetTimings() {
	if self == nil {
		return
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	self.timingGen++
	for _, st := range self.byUrl {
		st.latencyMs = 0
		st.latencyAt = time.Time{}
	}
}

// seed pre-loads each server's windows with a persisted score (clamped to
// dohSeedMaxScore), spread evenly across the windows so the summed score
// matches and decays on the normal trailing-window schedule. Used at
// construction to carry the fan-out ordering across a restart.
func (self *serverStats) seed(scores map[string]float64) {
	if self == nil || len(scores) == 0 {
		return
	}
	now := time.Now()
	self.lock.Lock()
	defer self.lock.Unlock()
	for url, score := range scores {
		if score <= 0 {
			continue
		}
		score = min(score, dohSeedMaxScore)
		st := self.byUrl[url]
		if st == nil {
			st = &serverStat{windows: make([]tokenBucket, len(dohServerWindows))}
			self.byUrl[url] = st
		}
		for k, span := range dohServerWindows {
			st.windows[k].add(span, now, score/float64(len(dohServerWindows)))
		}
	}
}

// seedSpeeds pre-loads each server's smoothed successful response time in
// milliseconds from a persisted session; a fresh file is loaded at
// construction. Non-positive or non-finite values are ignored. The timing ages
// out on the normal window schedule unless a new success updates it.
func (self *serverStats) seedSpeeds(speeds map[string]float64) {
	self.seedSpeedsAt(speeds, time.Now())
}

func (self *serverStats) seedSpeedsAt(speeds map[string]float64, now time.Time) {
	if self == nil || len(speeds) == 0 {
		return
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	for url, ms := range speeds {
		if !(0 < ms) || math.IsNaN(ms) || math.IsInf(ms, 0) {
			continue
		}
		st := self.byUrl[url]
		if st == nil {
			st = &serverStat{windows: make([]tokenBucket, len(dohServerWindows))}
			self.byUrl[url] = st
		}
		st.latencyMs = ms
		st.latencyAt = now
	}
}

// scores returns each known server's current summed trailing-window success
// estimate (the fan-out order weights), for the owner to persist and pass back
// as ServerStatsSeed on the next construction. Zero-score servers are omitted.
func (self *serverStats) scores() map[string]float64 {
	if self == nil {
		return nil
	}
	now := time.Now()
	self.lock.Lock()
	defer self.lock.Unlock()
	scores := map[string]float64{}
	for url := range self.byUrl {
		if score := self.scoreLocked(url, now); 0 < score {
			scores[url] = score
		}
	}
	return scores
}

// scoreLocked sums a server's trailing-window success estimates; untried = 0.
func (self *serverStats) scoreLocked(url string, now time.Time) float64 {
	st := self.byUrl[url]
	if st == nil {
		return 0
	}
	var score float64
	for k, span := range dohServerWindows {
		score += st.windows[k].estimate(span, now)
	}
	return score
}

// latencyLocked returns a server's smoothed response time in milliseconds when
// it is fresh and the server has a positive success score; stale timing (older
// than the longest success window) or an untried server reads 0.
func (self *serverStats) latencyLocked(url string, score float64, now time.Time) float64 {
	if score <= 0 {
		return 0
	}
	st := self.byUrl[url]
	if st == nil || st.latencyMs <= 0 {
		return 0
	}
	if dohServerWindows[len(dohServerWindows)-1] < now.Sub(st.latencyAt) {
		return 0
	}
	return st.latencyMs
}

// dohServerWeight returns the weight of one server in the fan-out order: its
// success score discounted by up to dohSpeedWeightFloor when it is slower than
// fastestMs, plus the exploration floor. Untimed and untried servers keep
// their old weight (floor + score).
func dohServerWeight(score, latencyMs, fastestMs float64) float64 {
	weight := score
	if 0 < latencyMs && 0 < fastestMs {
		factor := fastestMs / latencyMs
		factor = max(dohSpeedWeightFloor, min(1, factor))
		weight *= factor
	}
	return dohServerWeightFloor + weight
}

// speeds returns each known server's current smoothed successful response time
// in milliseconds, fresh within the longest success window, for the owner to
// persist and pass back as ServerSpeedSeed on the next construction.
func (self *serverStats) speeds() map[string]float64 {
	return self.speedsAt(time.Now())
}

func (self *serverStats) speedsAt(now time.Time) map[string]float64 {
	if self == nil {
		return nil
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	speeds := map[string]float64{}
	for url := range self.byUrl {
		if latencyMs := self.latencyLocked(url, self.scoreLocked(url, now), now); 0 < latencyMs {
			speeds[url] = latencyMs
		}
	}
	return speeds
}

// order returns urls in a weighted-random permutation: a server's weight is its
// summed recent success score, discounted when it is slower than the fastest,
// plus an exploration floor. Uses the Efraimidis–Spirakis weighted-permutation
// method (key = u^(1/w); higher weight -> earlier). A nil *serverStats yields a
// uniform-random shuffle.
func (self *serverStats) order(urls []string) []string {
	return self.orderAt(urls, time.Now())
}

func (self *serverStats) orderAt(urls []string, now time.Time) []string {
	ordered := append([]string{}, urls...)
	if len(ordered) <= 1 {
		return ordered
	}
	if self == nil {
		mathrand.Shuffle(len(ordered), func(i, j int) {
			ordered[i], ordered[j] = ordered[j], ordered[i]
		})
		return ordered
	}

	type weighted struct {
		url       string
		key       float64
		score     float64
		latencyMs float64
	}
	ws := make([]weighted, len(ordered))
	fastestMs := 0.0
	self.lock.Lock()
	for i, url := range ordered {
		score := self.scoreLocked(url, now)
		latencyMs := self.latencyLocked(url, score, now)
		ws[i] = weighted{url: url, score: score, latencyMs: latencyMs}
		if 0 < latencyMs && (fastestMs <= 0 || latencyMs < fastestMs) {
			fastestMs = latencyMs
		}
	}
	for i := range ws {
		w := &ws[i]
		weight := dohServerWeight(w.score, w.latencyMs, fastestMs)
		var u float64
		if self.draw != nil {
			u = self.draw(w.url)
		} else {
			u = mathrand.Float64()
		}
		if u <= 0 {
			u = math.SmallestNonzeroFloat64
		}
		w.key = math.Pow(u, 1/weight)
	}
	self.lock.Unlock()

	sort.Slice(ws, func(i, j int) bool {
		return ws[i].key > ws[j].key
	})
	for i := range ws {
		ordered[i] = ws[i].url
	}
	return ordered
}

// urlsForServers returns the server URLs in order, for the weighted-permutation
// ordering step.
func urlsForServers(servers []DohServer) []string {
	urls := make([]string, len(servers))
	for i, s := range servers {
		urls[i] = s.Url
	}
	return urls
}

// serversByUrl reorders servers to match the given url order (the output of
// serverStats.order), preserving each server's Format tag.
func serversByUrl(servers []DohServer, orderedUrls []string) []DohServer {
	byUrl := make(map[string]DohServer, len(servers))
	for _, s := range servers {
		byUrl[s.Url] = s
	}
	ordered := make([]DohServer, 0, len(orderedUrls))
	for _, u := range orderedUrls {
		if s, ok := byUrl[u]; ok {
			ordered = append(ordered, s)
		}
	}
	for _, s := range servers {
		if _, ok := byUrl[s.Url]; !ok {
			ordered = append(ordered, s)
		}
	}
	return ordered
}

type dohQueryResult struct {
	AddrTtls map[netip.Addr]int
	// Txts is the TXT answers of a TXT query, one entry per record with its
	// character strings joined, which is how a long signed record is
	// published and read (the extender bootstrap, net_extender_network.go).
	// Empty for an address query.
	Txts []string
	Miss bool
	// BriefMiss is set when the Miss was taken because dohMissHoldCap or a
	// deadline ended the wait while an earlier server was still running.
	BriefMiss bool
	// Responded is set when a server sent a usable DNS response of any kind.
	Responded bool
	// AnyResponded is set when a server sent any DNS response, even when
	// checkDohAnswer stripped all addresses.
	AnyResponded bool
	// Exhausted is set when every server was asked and none responded.
	Exhausted bool
	// FromBackup is set when the result is the backup servers'.
	FromBackup bool
	// LastResortTtls are private addresses answered for a public platform name
	// (checkDohAnswer), used only when no server gives a public one.
	LastResortTtls map[netip.Addr]int
}

// lastResortOnly reports a result with no address but a last resort.
func (self *dohQueryResult) lastResortOnly() bool {
	return len(self.AddrTtls) == 0 && 0 < len(self.LastResortTtls)
}

// usableTtls are the addresses a lookup that ends with this result gives.
func (self *dohQueryResult) usableTtls() map[netip.Addr]int {
	if self.lastResortOnly() {
		return self.LastResortTtls
	}
	return self.AddrTtls
}

func newDohQueryResult() *dohQueryResult {
	return &dohQueryResult{
		AddrTtls: map[netip.Addr]int{},
	}
}

func dohQueryWithClientResult(
	ctx context.Context,
	httpClient *http.Client,
	stats *serverStats,
	dohServers []DohServer,
	ipVersion int,
	recordType string,
	settings *DohSettings,
	domains ...string,
) *dohQueryResult {
	// run all the queries in parallel to all servers

	queryCtx, queryCancel := context.WithCancel(ctx)
	defer queryCancel()

	switch recordType {
	case "A", "AAAA", "TXT":
	default:
		return newDohQueryResult()
	}

	// reserve memory from the optional budget; blocks until available (or ctx
	// ends). released on return. no-op when MemoryTarget is nil.
	if settings.MemoryTarget != nil {
		if !settings.MemoryTarget.Acquire(ctx, dohQueryReserveByteCount) {
			return newDohQueryResult()
		}
		defer settings.MemoryTarget.Release(dohQueryReserveByteCount)
	}

	query := func(server DohServer, domain string) *dohQueryResult {
		name, err := Punycode(domain)
		if err != nil {
			return newDohQueryResult()
		}
		if server.Format == DohFormatWire {
			return checkDohAnswer(settings, server.Url, name, dohQueryWire(queryCtx, httpClient, server.Url, recordType, name))
		}
		return checkDohAnswer(settings, server.Url, name, dohQueryJson(queryCtx, httpClient, server.Url, recordType, name))
	}

	queryCount := len(dohServers) * len(domains)
	if queryCount == 0 || settings.RequestTimeout <= 0 {
		return newDohQueryResult()
	}
	receiveResults := make(chan *dohQueryResult, queryCount)
	// stop launches the moment a winning answer arrives (fastest-record-wins):
	// pending goroutines finish naturally, their results are discarded via select.
	stop := make(chan struct{})
	var stopOnce sync.Once
	// stopLaunching halts further launches AND cancels in-flight losers the
	// moment a winning answer arrives (fastest-record-wins): a slow or dead
	// server must not burn its full RequestTimeout after a winner is known.
	// Cancelling queryCtx does not corrupt scoring: record() only credits
	// successes (ok==true), and a cancelled loser returns an empty result
	// (Miss=false) so it is simply not scored, keeping its prior score.
	stopLaunching := func() { stopOnce.Do(func() { close(stop); queryCancel() }) }
	defer stopLaunching()

	// weighted-random fan-out order: fast/recently-successful servers tend to
	// fire first; a dead server sinks to the exploration floor. stats may be nil
	// (one-shot queries) -> uniform-random order via order().
	orderedServers := dohServers
	if len(dohServers) > 1 && stats != nil {
		orderedServers = serversByUrl(dohServers, stats.order(urlsForServers(dohServers)))
	}

	orderedServers = namedDohServersFirst(settings, orderedServers)
	stagger := settings.DohServerStagger
	var launched atomic.Int64
	// launch servers in weighted order, one per stagger wave; a prior wave's
	// answer (or any winning record) closes stop so later servers never fire.
	launchCtx, launchCancel := context.WithCancel(queryCtx)
	defer launchCancel()
	// closed once a last resort is held: the other servers are asked at once
	hurry := make(chan struct{})
	// signaled when all launched servers have failed, so the next server launches
	// immediately instead of waiting out the full stagger after a refusal
	nextWave := make(chan struct{}, 1)
	go HandleError(func() {
		for i := range orderedServers {
			// stagger gates the delay BEFORE launching server i; a winner
			// (stop) or cancellation aborts further waves. once we're past
			// the delay, server i is committed to launch — we must not skip
			// it just because a winner arrived, or a stagger=0 (all-at-once)
			// launch would drop peers that hadn't fired yet.
			if 0 < i && 0 < stagger {
				select {
				case <-time.After(stagger):
				case <-nextWave:
				case <-hurry:
				case <-stop:
					return
				case <-launchCtx.Done():
					return
				}
			}
			launched.Add(1)
			for _, domain := range domains {
				// capture the exact server for this goroutine: the loop variable is
				// reused across iterations, so we must not close over it by reference
				srv := orderedServers[i]
				go HandleError(func() {
					var generation uint64
					if stats != nil {
						generation = stats.timingGeneration()
					}
					start := time.Now()
					result := query(srv, domain)
					// record server success for future fan-out ordering
					if stats != nil {
						stats.recordTimed(srv.Url, 0 < len(result.AddrTtls) || 0 < len(result.Txts) || result.Miss, time.Since(start), generation)
					}
					select {
					case receiveResults <- result:
					case <-stop:
					case <-launchCtx.Done():
					}
				})
			}
		}
	})

	endTime := time.Now().Add(settings.RequestTimeout)
	mergedResult := newDohQueryResult()
	// the result of a wait that ended without an answer
	ended := func() *dohQueryResult {
		return &dohQueryResult{
			AddrTtls:       mergedResult.AddrTtls,
			Txts:           mergedResult.Txts,
			Miss:           mergedResult.Miss,
			Responded:      mergedResult.Responded,
			AnyResponded:   mergedResult.AnyResponded,
			Exhausted:      dohExhausted(ctx, int(launched.Load()), len(orderedServers), mergedResult.Responded),
			LastResortTtls: mergedResult.LastResortTtls,
		}
	}
	completed := 0
	for range queryCount {
		timeout := endTime.Sub(time.Now())
		if timeout <= 0 {
			return ended()
		}
		select {
		case <-queryCtx.Done():
			return ended()
		case result := <-receiveResults:
			completed += 1
			maps.Copy(mergedResult.AddrTtls, result.AddrTtls)
			for _, txt := range result.Txts {
				if !slices.Contains(mergedResult.Txts, txt) {
					mergedResult.Txts = append(mergedResult.Txts, txt)
				}
			}
			if result.Miss {
				mergedResult.Miss = true
			}
			mergedResult.Responded = mergedResult.Responded || result.Responded
			mergedResult.AnyResponded = mergedResult.AnyResponded || result.Responded || result.AnyResponded
			if 0 < len(result.LastResortTtls) {
				if mergedResult.LastResortTtls == nil {
					mergedResult.LastResortTtls = map[netip.Addr]int{}
					close(hurry)
					if lastResortTime := time.Now().Add(dohLastResortWait); lastResortTime.Before(endTime) {
						endTime = lastResortTime
					}
				}
				maps.Copy(mergedResult.LastResortTtls, result.LastResortTtls)
			}
			if 0 < len(mergedResult.AddrTtls) || 0 < len(mergedResult.Txts) {
				stopLaunching()
				return &dohQueryResult{
					AddrTtls:     mergedResult.AddrTtls,
					Txts:         mergedResult.Txts,
					Responded:    true,
					AnyResponded: true,
				}
			}
			if completed >= int(launched.Load())*len(domains) {
				select {
				case nextWave <- struct{}{}:
				default:
				}
			}
		case <-time.After(timeout):
			return ended()
		}
	}
	mergedResult.Miss = len(mergedResult.AddrTtls) == 0 && len(mergedResult.Txts) == 0 && mergedResult.Miss
	mergedResult.Exhausted = dohExhausted(ctx, int(launched.Load()), len(orderedServers), mergedResult.Responded)
	return mergedResult
}

// dohQueryJson runs a Google-style JSON DoH query (Accept application/dns-json, GET ?name=&type=).
// name must already be punycoded ascii.
func dohQueryJson(ctx context.Context, httpClient *http.Client, dohUrl string, recordType string, name string) *dohQueryResult {
	result := newDohQueryResult()

	params := url.Values{}
	params.Add("name", name)
	params.Add("type", recordType)
	requestUrl := fmt.Sprintf("%s?%s", dohUrl, params.Encode())

	request, err := http.NewRequestWithContext(&dohRequestContext{Context: untracedContext(ctx)}, "GET", requestUrl, nil)
	if err != nil {
		return result
	}
	request.Header.Set("Accept", "application/dns-json")
	// note, we do not set the User-Agent for DoH requests
	// see https://bugzilla.mozilla.org/show_bug.cgi?id=1543201#c4

	response, err := httpClient.Do(request)
	if err != nil {
		return result
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return result
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxDohResponseBytes))
	if err != nil {
		return result
	}
	var qType dnsmessage.Type
	switch recordType {
	case "A":
		qType = dnsmessage.TypeA
	case "AAAA":
		qType = dnsmessage.TypeAAAA
	case "TXT":
		qType = dnsmessage.TypeTXT
	}
	if !dohJsonResponseAnswers(data, name, qType) {
		return result
	}

	dohResponse := &DohResponse{}
	if err := json.Unmarshal(data, dohResponse); err != nil {
		return result
	}
	result.Responded = true
	switch dohResponse.Status {
	case 0:
	case 3:
		result.Miss = true
		return result
	default:
		return result
	}
	for _, answer := range dohResponse.Answer {
		// records of another type or family are not what was asked
		if ip, ok := dohJsonAddr(answer, qType); ok {
			result.AddrTtls[ip] = max(result.AddrTtls[ip], answer.TTL)
		} else if txt, ok := dohJsonTxt(answer, qType); ok && !slices.Contains(result.Txts, txt) {
			result.Txts = append(result.Txts, txt)
		}
	}
	if len(result.AddrTtls) == 0 && len(result.Txts) == 0 {
		// what was cut off says what the name has
		result.Miss = !dohResponse.TC
	}
	return result
}

// joinDohJsonTxt joins the character strings of one JSON TXT answer: the json
// api writes each character string of the record as a quoted string, one
// after another, and the record's value is the strings run together, the same
// join parseDohWire makes of a wire-format TXT record (RFC 7208 §3.3).
func joinDohJsonTxt(data string) string {
	var joined strings.Builder
	for i := 0; i < len(data); {
		if data[i] != '"' {
			i++
			continue
		}
		j := i + 1
		for j < len(data) {
			switch data[j] {
			case '\\':
				j += 2
				continue
			case '"':
			default:
				j++
				continue
			}
			break
		}
		quoted := data[i:min(j+1, len(data))]
		if txt, err := strconv.Unquote(quoted); err == nil {
			joined.WriteString(txt)
		} else {
			joined.WriteString(strings.Trim(quoted, "\""))
		}
		i = j + 1
	}
	return joined.String()
}

// dohQueryWire runs an RFC 8484 wire-format DoH query (Accept application/dns-message,
// GET ?dns=<base64url DNS message>). name must already be punycoded ascii.
func dohQueryWire(ctx context.Context, httpClient *http.Client, dohUrl string, recordType string, name string) *dohQueryResult {
	result := newDohQueryResult()

	dnsName, err := dnsmessage.NewName(name + ".")
	if err != nil {
		return result
	}
	var qType dnsmessage.Type
	switch recordType {
	case "A":
		qType = dnsmessage.TypeA
	case "AAAA":
		qType = dnsmessage.TypeAAAA
	case "TXT":
		qType = dnsmessage.TypeTXT
	default:
		return result
	}
	// id 0 is recommended for DoH (RFC 8484 §4.1); recursion desired
	msg := dnsmessage.Message{
		Header:    dnsmessage.Header{RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: dnsName, Type: qType, Class: dnsmessage.ClassINET}},
	}
	wire, err := msg.Pack()
	if err != nil {
		return result
	}
	requestUrl := fmt.Sprintf("%s?dns=%s", dohUrl, base64.RawURLEncoding.EncodeToString(wire))

	request, err := http.NewRequestWithContext(&dohRequestContext{Context: untracedContext(ctx)}, "GET", requestUrl, nil)
	if err != nil {
		return result
	}
	request.Header.Set("Accept", "application/dns-message")

	response, err := httpClient.Do(request)
	if err != nil {
		return result
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return result
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxDohResponseBytes))
	if err != nil || !dohResponseAnswers(data, wire) {
		return result
	}
	return parseDohWire(data, qType)
}

// dohQueryWireRaw runs one opaque RFC 8484 wire-format query for any record
// type and returns the response wire when it carries a usable answer (NOERROR
// or NXDOMAIN), for DohCache.Forward. responded is set by a response with any
// code. name must already be punycoded ascii.
func dohQueryWireRaw(ctx context.Context, httpClient *http.Client, dohUrl string, qType dnsmessage.Type, name string) (answer []byte, usable bool, responded bool) {
	dnsName, err := dnsmessage.NewName(name + ".")
	if err != nil {
		return nil, false, false
	}
	// id 0 is recommended for DoH (RFC 8484 §4.1); recursion desired
	msg := dnsmessage.Message{
		Header:    dnsmessage.Header{RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: dnsName, Type: qType, Class: dnsmessage.ClassINET}},
	}
	wire, err := msg.Pack()
	if err != nil {
		return nil, false, false
	}
	requestUrl := fmt.Sprintf("%s?dns=%s", dohUrl, base64.RawURLEncoding.EncodeToString(wire))

	request, err := http.NewRequestWithContext(&dohRequestContext{Context: untracedContext(ctx)}, "GET", requestUrl, nil)
	if err != nil {
		return nil, false, false
	}
	request.Header.Set("Accept", "application/dns-message")

	response, err := httpClient.Do(request)
	if err != nil {
		return nil, false, false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, false, false
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxDohResponseBytes))
	if err != nil || !dohResponseAnswers(data, wire) {
		return nil, false, false
	}
	var parser dnsmessage.Parser
	header, err := parser.Start(data)
	if err != nil || !header.Response {
		return nil, false, false
	}
	switch header.RCode {
	case dnsmessage.RCodeSuccess:
		if header.Truncated && !dohWireHasCompleteAnswer(data, qType) {
			return nil, false, true
		}
		return data, true, true
	case dnsmessage.RCodeNameError:
		return data, true, true
	default:
		return nil, false, true
	}
}

// parseDohWire parses an RFC 8484 wire-format DNS response, extracting the A or AAAA answers
// matching qType. NXDOMAIN, and a NOERROR with no matching answer, is a Miss; other non-success
// RCODEs are a failure (empty, not Miss), and so is a truncated NOERROR with no matching answer:
// what was cut off says what the name has.
func parseDohWire(data []byte, qType dnsmessage.Type) *dohQueryResult {
	result := newDohQueryResult()

	var p dnsmessage.Parser
	header, err := p.Start(data)
	if err != nil || !header.Response {
		return result
	}
	result.Responded = true
	switch header.RCode {
	case dnsmessage.RCodeSuccess:
	case dnsmessage.RCodeNameError: // NXDOMAIN
		result.Miss = true
		return result
	default:
		return result
	}
	if err := p.SkipAllQuestions(); err != nil {
		return result
	}
	for {
		ah, err := p.AnswerHeader()
		if err == dnsmessage.ErrSectionDone {
			break
		}
		if err != nil {
			return result
		}
		switch {
		case ah.Type == dnsmessage.TypeA && qType == dnsmessage.TypeA:
			r, err := p.AResource()
			if err != nil {
				return result
			}
			ip := netip.AddrFrom4(r.A)
			result.AddrTtls[ip] = max(result.AddrTtls[ip], int(ah.TTL))
		case ah.Type == dnsmessage.TypeAAAA && qType == dnsmessage.TypeAAAA:
			r, err := p.AAAAResource()
			if err != nil {
				return result
			}
			ip := netip.AddrFrom16(r.AAAA)
			result.AddrTtls[ip] = max(result.AddrTtls[ip], int(ah.TTL))
		case ah.Type == dnsmessage.TypeTXT && qType == dnsmessage.TypeTXT:
			r, err := p.TXTResource()
			if err != nil {
				return result
			}
			// one record is a sequence of character strings that together
			// form one value; a value long enough to need splitting -- a
			// signed record is -- arrives as several
			txt := strings.Join(r.TXT, "")
			if txt != "" && !slices.Contains(result.Txts, txt) {
				result.Txts = append(result.Txts, txt)
			}
		default:
			if err := p.SkipAnswer(); err != nil {
				return result
			}
		}
	}
	if len(result.AddrTtls) == 0 && len(result.Txts) == 0 {
		result.Miss = !header.Truncated
	}
	return result
}

type DohKey struct {
	RecordType string
	Domain     string
}

func NewDohKey(recordType string, domain string) DohKey {
	return DohKey{
		RecordType: strings.ToUpper(recordType),
		Domain:     strings.ToLower(domain),
	}
}

type DohResult struct {
	Time            time.Time
	AddrExpirations map[netip.Addr]time.Time
	Miss            bool
	// HardExpiration, when set, is the last instant the result may be served
	// at all. Serve-stale does not extend it. Only answers from a fallback, a
	// backup DoH server or the bootstrap plain dns, carry one.
	HardExpiration time.Time

	// Set once a resolution ahead of the end was claimed for this answer
	// (DohCache.takeRefreshLocked), or gets none (follow). Guarded by the
	// cache's stateLock, as failed is.
	refreshTaken bool
	// the addresses dials of the name used before this answer, which a dial
	// tries before the others (firstAddrs). Set before the answer is cached.
	kept []netip.Addr
	// the addresses whose last connect failed, or did not finish before one
	// that began later (DohCache.dialed)
	failed []netip.Addr
}

// Valid reports whether the result can still be served at now: a result
// holding addresses is served while any address is not yet expired; a result
// holding none is served only for an authoritative miss (Miss) recorded
// within missExpiration. The exclusivity of the miss bound matters: it is
// what makes a cached NXDOMAIN/NODATA answer expire instead of persisting
// forever.
func (self *DohResult) Valid(now time.Time, missExpiration time.Duration) bool {
	if !self.HardExpiration.IsZero() && !self.HardExpiration.After(now) {
		return false
	}
	if len(self.AddrExpirations) == 0 {
		return self.Miss && !self.Time.Add(missExpiration).Before(now)
	}
	for _, expireTime := range self.AddrExpirations {
		if expireTime.Before(now) {
			return false
		}
	}
	return true
}

// staleUsable reports whether this (now-expired) result may still be served as
// a stale answer: it must hold addresses (never a miss) and the records must
// have expired within dohStaleServeBound. Used by serve-stale (RFC 8767) when a
// live resolution fails, so a recently-cached address keeps working through a
// resolver outage instead of returning SERVFAIL.
func (self *DohResult) staleUsable(now time.Time) bool {
	if len(self.AddrExpirations) == 0 {
		return false
	}
	if !self.HardExpiration.IsZero() && !self.HardExpiration.After(now) {
		return false
	}
	return self.Time.Add(dohStaleServeBound).After(now)
}

// Addrs returns the result's addresses as a slice; the order is unspecified
// because the addresses are stored in a map. The slice is empty for a miss or
// an address-less result.
func (self *DohResult) Addrs() []netip.Addr {
	ips := []netip.Addr{}
	for ip := range self.AddrExpirations {
		ips = append(ips, ip)
	}
	return ips
}

type DohQuestion struct {
	Name string `json:"name"`
	Type int    `json:"type"`
}

type DohAnswer struct {
	Name string `json:"name"`
	Type int    `json:"type"`
	TTL  int    `json:"TTL"`
	Data string `json:"data"`
}

type DohResponse struct {
	Status   int           `json:"Status"`
	TC       bool          `json:"TC"`
	RD       bool          `json:"RD"`
	RA       bool          `json:"RA"`
	AD       bool          `json:"AD"`
	CD       bool          `json:"CD"`
	Question []DohQuestion `json:"Question"`
	Answer   []DohAnswer   `json:"Answer"`
}

func Punycode(domain string) (string, error) {
	name := strings.TrimSpace(domain)

	return idna.New(
		idna.MapForLookup(),
		idna.Transitional(true),
		idna.StrictDomainName(false),
	).ToASCII(name)
}

const DefaultDnsUpgradeMaskAddress = "65.49.70.65"

// CloseIdleConnections releases the cache's currently idle pooled DoH
// connections while keeping the cache usable. Network changes and memory
// pressure use this operation before a later query or warm re-dials.
// (Adapted from upstream net_http_doh.go at 20b29f79: the fork keeps the two
// HTTP clients directly on the cache instead of the remoteClient/localClient
// wrappers.)
func (self *DohCache) CloseIdleConnections() {
	// servers that were silent on the last network may work on this one, and
	// response times measured on it do not apply here
	self.primaryState.reset()
	self.stats.resetTimings()
	self.httpClient.CloseIdleConnections()
	self.localHttpClient.CloseIdleConnections()
}

// namedDohServersFirst puts the servers of NamedRemoteDohUrls ahead of the rest
// and keeps the order within each group. It does not change servers.
func namedDohServersFirst(settings *DohSettings, servers []DohServer) []DohServer {
	if len(settings.NamedRemoteDohUrls) == 0 {
		return servers
	}
	named := func(server DohServer) bool {
		return slices.Contains(settings.NamedRemoteDohUrls, server.Url)
	}
	ordered := make([]DohServer, 0, len(servers))
	for _, server := range servers {
		if named(server) {
			ordered = append(ordered, server)
		}
	}
	for _, server := range servers {
		if !named(server) {
			ordered = append(ordered, server)
		}
	}
	return ordered
}
