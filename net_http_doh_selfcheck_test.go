package connect

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Answers each DoH host with its own address records, each of the type of its
// family, in memory.
func dohAnswerClient(answers map[string][]string) *http.Client {
	return &http.Client{Transport: dohRoundTripper(func(r *http.Request) (*http.Response, error) {
		response := &DohResponse{}
		for _, data := range answers[r.URL.Host] {
			recordType := dnsmessage.TypeA
			if strings.Contains(data, ":") {
				recordType = dnsmessage.TypeAAAA
			}
			response.Answer = append(response.Answer, DohAnswer{Type: int(recordType), TTL: 60, Data: data})
		}
		body, err := json.Marshal(response)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})}
}

func dohAnswerAddrs(settings *DohSettings, answers map[string][]string, servers []string, name string) []string {
	dohServers := []DohServer{}
	for _, host := range servers {
		dohServers = append(dohServers, DohServer{Url: "https://" + host + "/dns-query", Format: DohFormatJson})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	addrs := []string{}
	// both types, so a record of either family is judged
	for _, recordType := range []string{"A", "AAAA"} {
		result := dohQueryWithClientResult(ctx, dohAnswerClient(answers), nil, dohServers, 0, recordType, settings, name)
		for addr := range result.AddrTtls {
			addrs = append(addrs, addr.String())
		}
	}
	slices.Sort(addrs)
	return addrs
}

func TestDohPlatformNameRejectsImpossibleAnswers(t *testing.T) {
	impossible := []string{
		"0.0.0.0", "::",
		"127.0.0.1", "::1",
		"10.0.0.1", "172.16.0.1", "192.168.1.1", "fd00::1",
		"169.254.1.1", "fe80::1",
		"224.0.0.1", "ff02::1",
		"::ffff:10.0.0.1", "::ffff:127.0.0.1",
		"255.255.255.255", "::ffff:255.255.255.255",
	}
	for _, name := range []string{"api.bringyour.com", "extender.ur.network", "API.BringYour.com.", "bringyour.com"} {
		for _, bad := range impossible {
			synctest.Test(t, func(t *testing.T) {
				answers := map[string][]string{"liar.test": {bad}, "honest.test": {"192.0.2.1"}}
				got := dohAnswerAddrs(DefaultDohSettings(), answers, []string{"liar.test", "honest.test"}, name)
				if !slices.Equal(got, []string{"192.0.2.1"}) {
					t.Errorf("%s answered %s: got %v, want the other server's answer", name, bad, got)
				}
			})
		}
	}
}

func TestDohPlatformNameKeepsUsableAnswers(t *testing.T) {
	// NAT64 (64:ff9b::/96) and the IPv4 fake-ip range (198.18.0.0/15) are kept
	for _, good := range []string{"192.0.2.1", "64:ff9b::c000:201", "198.18.0.1", "100.64.0.1", "2001:db8::1"} {
		synctest.Test(t, func(t *testing.T) {
			answers := map[string][]string{"one.test": {good, "10.0.0.1"}}
			got := dohAnswerAddrs(DefaultDohSettings(), answers, []string{"one.test"}, "api.bringyour.com")
			want := netip.MustParseAddr(good).String()
			if !slices.Equal(got, []string{want}) {
				t.Errorf("got %v, want %s alone", got, want)
			}
		})
	}
}

// Other names keep private answers: a self-hosted deployment, a proxy on the
// local network, and every name carried for others.
func TestDohOtherNamesKeepPrivateAnswers(t *testing.T) {
	for _, test := range []struct {
		name     string
		settings *DohSettings
	}{
		{"api.self.hosted.example", DefaultDohSettings()},
		{"notbringyour.com", DefaultDohSettings()},
		{"bringyour.com.example", DefaultDohSettings()},
		{"api.bringyour.com", CarriedDohSettings()},
	} {
		synctest.Test(t, func(t *testing.T) {
			answers := map[string][]string{"one.test": {"10.0.0.1"}}
			got := dohAnswerAddrs(test.settings, answers, []string{"one.test"}, test.name)
			if !slices.Equal(got, []string{"10.0.0.1"}) {
				t.Errorf("%s: got %v, want the private answer", test.name, got)
			}
		})
	}
}

// Servers that only answer impossible addresses count as not responding: the
// backups are asked, and nothing is remembered as "no such name".
func TestDohLyingDefaultsReachTheBackups(t *testing.T) {
	for _, backups := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			defer SetDohBackupEnabled(SetDohBackupEnabled(backups))
			settings := DefaultDohSettings()
			settings.Log = NewNoopLogger()
			settings.IpVersion = 4
			settings.DnsResolverSettings = &DnsResolverSettings{
				EnableRemoteDoh:      true,
				RemoteDohServersIpv4: []DohServer{{Url: "https://liar.test/dns-query", Format: DohFormatJson}},
				BackupDohServersIpv4: []DohServer{{Url: "https://backup.test/dns-query", Format: DohFormatJson}},
			}
			cache := NewDohCache(settings)
			defer cache.Close()
			cache.httpClient = dohAnswerClient(map[string][]string{"liar.test": {"0.0.0.0"}, "backup.test": {"192.0.2.1"}})
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			addrs, authoritative := cache.QueryResult(ctx, "A", "api.bringyour.com")
			if backups && (len(addrs) != 1 || addrs[0] != netip.MustParseAddr("192.0.2.1")) {
				t.Errorf("got %v, want the backup's answer", addrs)
			}
			if !backups && (len(addrs) != 0 || authoritative) {
				t.Errorf("backups off: got %v authoritative=%t, want a failed lookup", addrs, authoritative)
			}
		})
	}
}

// The system resolver's impossible address is dropped and never beats a
// usable private DoH answer or replaces a public cache entry.
func TestDohSystemResolverSinkholeIsDropped(t *testing.T) {
	for _, say := range []string{"10.0.0.1", "0.0.0.0"} {
		private := dohScript{say: say}
		dohScriptTest(t, false, dohScripts(private, private), func(t *testing.T, cache *DohCache) {
			cache.settings.BootstrapPlainDnsDomains = []string{"bringyour.com"}
			cache.bootstrapLookupIP = func(context.Context, string, string) ([]net.IP, error) {
				return []net.IP{net.ParseIP("0.0.0.0")}, nil
			}
			addrs, _, _ := dohScriptQuery(cache, 15*time.Second, "A", dohPlatformTestName)
			for _, addr := range addrs {
				if addr.IsUnspecified() {
					t.Errorf("doh %s: 0.0.0.0 was returned for a platform name", say)
				}
			}
			if say == "10.0.0.1" && !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("10.0.0.1")}) {
				t.Errorf("doh 10.0.0.1: got %v, want 10.0.0.1", addrs)
			}
			if say == "0.0.0.0" && len(addrs) != 0 {
				t.Errorf("doh 0.0.0.0: got %v, want empty", addrs)
			}
		})
	}
}

// The plain-DNS platform check drops the IPv4 limited broadcast address too,
// including its IPv4-mapped IPv6 form.
func TestDohPlatformNamePlainRejectsBroadcast(t *testing.T) {
	settings := DefaultDohSettings()
	for _, ip := range []string{"255.255.255.255", "::ffff:255.255.255.255"} {
		public, private := checkPlainPlatformIps(settings, "api.bringyour.com", []net.IP{net.ParseIP(ip)}, false)
		if len(public) != 0 || len(private) != 0 {
			t.Errorf("%s: got public=%v private=%v, want it dropped", ip, public, private)
		}
	}
}

// A private address from remote plain DNS starts the last-resort budget: the
// local plain-DNS lookup after it is bounded by dohLastResortWait too.
func TestDohPlatformNameRemotePrivatePlainAnswerBoundsLocalDns(t *testing.T) {
	fail := dohScript{say: "fail"}
	dohScriptTest(t, false, dohScripts(fail, fail), func(t *testing.T, cache *DohCache) {
		cache.settings.DnsResolverSettings.EnableRemoteDoh = false
		cache.settings.DnsResolverSettings.EnableRemoteDns = true
		cache.settings.DnsResolverSettings.EnableLocalDns = true
		cache.remoteResolver = dohPlainTestResolver("10.0.0.1")
		cache.localResolver = &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		addrs, authoritative, took := dohScriptQuery(cache, 15*time.Second, "A", dohPlatformTestName)
		if !authoritative || !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("10.0.0.1")}) {
			t.Fatalf("got %v authoritative=%t after %s", addrs, authoritative, took)
		}
		if 2*time.Second < took {
			t.Errorf("took %s, the local plain-dns lookup outlasted the last-resort wait", took)
		}
	})
}

// A private address from a server the owner named is trusted and not
// overridden by a public answer from a default server.
func TestDohNamedServerPrivateAnswerIsTrusted(t *testing.T) {
	scripts := dohScripts(dohScript{after: 50 * time.Millisecond, say: "192.0.2.1"}, dohScript{})
	scripts["d3"] = dohScript{after: 10 * time.Millisecond, say: "10.0.0.1"}
	dohScriptTest(t, false, scripts, func(t *testing.T, cache *DohCache) {
		cache.settings.NamedRemoteDohUrls = []string{"https://d3/dns-query"}
		addrs, _, _ := dohScriptQuery(cache, 15*time.Second, "A", dohPlatformTestName)
		if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("10.0.0.1")}) {
			t.Errorf("got %v, want the named server's private answer", addrs)
		}
	})
}

// Responding defaults that answer a private platform address are not
// marked down.
func TestDohPrivateAnswerDoesNotMarkDefaultsDown(t *testing.T) {
	private := dohScript{say: "10.0.0.1"}
	dohScriptTest(t, false, dohScripts(private, private), func(t *testing.T, cache *DohCache) {
		dohScriptQuery(cache, 15*time.Second, "A", dohPlatformTestName)
		if cache.primaryState.down() {
			t.Error("responding defaults were marked down")
		}
	})
}

// One NXDOMAIN alongside a private answer does not skip the system
// resolver.
func TestDohPrivateAnswerWithMissStillAsksSystemResolver(t *testing.T) {
	scripts := dohScripts(dohScript{say: "nxdomain"}, dohScript{say: "nxdomain"})
	scripts["d3"] = dohScript{say: "10.0.0.1"}
	dohScriptTest(t, false, scripts, func(t *testing.T, cache *DohCache) {
		cache.settings.BootstrapPlainDnsDomains = []string{"bringyour.com"}
		asked := false
		cache.bootstrapLookupIP = func(context.Context, string, string) ([]net.IP, error) {
			asked = true
			return []net.IP{net.ParseIP("192.0.2.1")}, nil
		}
		addrs, _, _ := dohScriptQuery(cache, 15*time.Second, "A", dohPlatformTestName)
		if !asked {
			t.Error("the system resolver was not asked")
		}
		if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("192.0.2.1")}) {
			t.Errorf("got %v, want the system resolver's public answer", addrs)
		}
	})
}

// A private last-resort answer has a hard expiration and is not served stale
// past MinCacheTtl.
func TestDohLastResortIsNotServedStale(t *testing.T) {
	private := dohScript{say: "10.0.0.1"}
	dohScriptTest(t, false, dohScripts(private, private), func(t *testing.T, cache *DohCache) {
		dohScriptQuery(cache, 15*time.Second, "A", dohPlatformTestName)
		time.Sleep(4 * time.Minute)
		fail := dohScript{say: "fail"}
		cache.httpClient = dohScriptClient(dohScripts(fail, fail))
		cache.bootstrapLookupIP = func(context.Context, string, string) ([]net.IP, error) {
			return nil, errors.New("no system resolver")
		}
		addrs, _, _ := dohScriptQuery(cache, 15*time.Second, "A", dohPlatformTestName)
		if len(addrs) != 0 {
			t.Errorf("got %v, private address was served stale", addrs)
		}
	})
}

// In-memory plain DNS resolver that answers every A/AAAA query with addr.
// net.Pipe returns a stream net.Conn (not a net.PacketConn), so Go's pure-Go
// net.Resolver always uses 2-byte TCP length framing on it.
func dohPlainTestResolver(answer string) *net.Resolver {
	addr := netip.MustParseAddr(answer)
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _ string, _ string) (net.Conn, error) {
			clientConn, serverConn := net.Pipe()
			go func() {
				defer serverConn.Close()
				var lenBuf [2]byte
				if _, err := io.ReadFull(serverConn, lenBuf[:]); err != nil {
					return
				}
				wire := make([]byte, binary.BigEndian.Uint16(lenBuf[:]))
				if _, err := io.ReadFull(serverConn, wire); err != nil {
					return
				}
				var msg dnsmessage.Message
				if err := msg.Unpack(wire); err != nil || len(msg.Questions) == 0 {
					return
				}
				q := msg.Questions[0]
				msg.Header.Response = true
				header := dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: dnsmessage.ClassINET, TTL: 60}
				if q.Type == dnsmessage.TypeA && addr.Is4() {
					msg.Answers = []dnsmessage.Resource{{Header: header, Body: &dnsmessage.AResource{A: addr.As4()}}}
				} else if q.Type == dnsmessage.TypeAAAA && addr.Is6() {
					msg.Answers = []dnsmessage.Resource{{Header: header, Body: &dnsmessage.AAAAResource{AAAA: addr.As16()}}}
				}
				out, err := msg.Pack()
				if err != nil {
					return
				}
				binary.BigEndian.PutUint16(lenBuf[:], uint16(len(out)))
				_, _ = serverConn.Write(lenBuf[:])
				_, _ = serverConn.Write(out)
			}()
			return clientConn, nil
		},
	}
}

// A private address from a plain DNS server named with dns-servers is trusted
// directly, with full LocalExpiration and without asking the system resolver.
// Impossible addresses are still dropped, and unnamed plain servers still keep
// private answers as a brief last resort.
func TestDohNamedPlainServerPrivateAnswerIsTrusted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prev := UserDnsServers()
		defer SetUserDnsServers(prev)
		SetUserDnsServers(DnsServers{PlainIpv4: []string{"10.0.0.53"}})

		settings := dohDownSettings()
		settings.DnsResolverSettings.EnableRemoteDoh = false
		settings.DnsResolverSettings.EnableRemoteDns = true
		settings.BootstrapPlainDnsDomains = []string{"bringyour.com"}
		cache := NewDohCache(settings)
		defer cache.Close()
		cache.remoteResolver = dohPlainTestResolver("10.0.0.1")
		bootstrapAsked := false
		cache.bootstrapLookupIP = func(context.Context, string, string) ([]net.IP, error) {
			bootstrapAsked = true
			return []net.IP{net.ParseIP("192.0.2.1")}, nil
		}

		addrs, authoritative, _ := dohScriptQuery(cache, 15*time.Second, "A", dohPlatformTestName)
		if !authoritative || !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("10.0.0.1")}) {
			t.Fatalf("got %v authoritative=%t, want trusted private answer 10.0.0.1", addrs, authoritative)
		}
		if bootstrapAsked {
			t.Error("system resolver was asked despite a trusted named plain DNS answer")
		}
		// Kept for LocalExpiration (not demoted to the 30s last-resort TTL).
		time.Sleep(cache.settings.MinCacheTtl + time.Second)
		cache.remoteResolver = dohPlainTestResolver("192.0.2.9")
		addrs, _, _ = dohScriptQuery(cache, 15*time.Second, "A", dohPlatformTestName)
		if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("10.0.0.1")}) {
			t.Errorf("after MinCacheTtl: got %v, named plain answer was demoted to brief last-resort TTL", addrs)
		}

		// Impossible addresses are still dropped even from a named plain server.
		cache.remoteResolver = dohPlainTestResolver("0.0.0.0")
		addrs, _, _ = dohScriptQuery(cache, 15*time.Second, "A", "api2.bringyour.com")
		if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("192.0.2.1")}) {
			t.Errorf("named plain 0.0.0.0: got %v, want fallback 192.0.2.1", addrs)
		}

		// Without dns-servers, a plain private answer is still demoted to last resort.
		SetUserDnsServers(DnsServers{})
		cache.remoteResolver = dohPlainTestResolver("10.0.0.1")
		addrs, _, _ = dohScriptQuery(cache, 15*time.Second, "A", "api3.bringyour.com")
		if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("192.0.2.1")}) {
			t.Errorf("unnamed plain 10.0.0.1: got %v, want public fallback 192.0.2.1", addrs)
		}

		// A plain-DNS last resort when DoH did not respond must not reset the
		// plain-fallback streak (no duplicate recordDohResponse call).
		prevStreak := dohPlainFallbackStreak.Swap(2)
		defer dohPlainFallbackStreak.Store(prevStreak)
		cache.bootstrapLookupIP = func(context.Context, string, string) ([]net.IP, error) {
			return nil, errors.New("no system resolver")
		}
		addrs, _, _ = dohScriptQuery(cache, 15*time.Second, "A", "api4.bringyour.com")
		if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("10.0.0.1")}) {
			t.Errorf("plain last resort: got %v, want 10.0.0.1", addrs)
		}
		if got := dohPlainFallbackStreak.Load(); got != 2 {
			t.Errorf("plain last resort changed dohPlainFallbackStreak to %d, want 2", got)
		}
	})
}

// When dns-servers names plain DNS servers, the bootstrap plain fallback dials
// those same named servers and must trust their private platform answers for
// the full fallback expiration instead of demoting them to MinCacheTtl.
func TestDohNamedPlainBootstrapPrivateAnswerIsTrusted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prev := UserDnsServers()
		defer SetUserDnsServers(prev)
		SetUserDnsServers(DnsServers{PlainIpv4: []string{"10.0.0.53"}})

		settings := dohDownSettings()
		settings.DnsResolverSettings = &DnsResolverSettings{}
		settings.BootstrapPlainDnsDomains = []string{"bringyour.com"}
		cache := NewDohCache(settings)
		defer cache.Close()
		calls := 0
		cache.bootstrapLookupIP = func(context.Context, string, string) ([]net.IP, error) {
			calls++
			return []net.IP{net.ParseIP("10.0.0.1")}, nil
		}

		addrs, authoritative, _ := dohScriptQuery(cache, 15*time.Second, "A", "boot1.bringyour.com")
		if !authoritative || !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("10.0.0.1")}) {
			t.Fatalf("first query: got %v authoritative=%t, want trusted 10.0.0.1", addrs, authoritative)
		}
		time.Sleep(cache.settings.MinCacheTtl + time.Second)
		cache.bootstrapLookupIP = func(context.Context, string, string) ([]net.IP, error) {
			calls++
			return []net.IP{net.ParseIP("192.0.2.9")}, nil
		}
		before := calls
		addrs, authoritative, _ = dohScriptQuery(cache, 15*time.Second, "A", "boot1.bringyour.com")
		if calls != before || !authoritative || !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("10.0.0.1")}) {
			t.Errorf("after MinCacheTtl: got %v authoritative=%t asked=%t, want cached 10.0.0.1", addrs, authoritative, calls != before)
		}

		// Without named plain servers, a bootstrap private answer is still demoted
		// to the brief MinCacheTtl last resort.
		SetUserDnsServers(DnsServers{})
		cache.bootstrapLookupIP = func(context.Context, string, string) ([]net.IP, error) {
			calls++
			return []net.IP{net.ParseIP("10.0.0.1")}, nil
		}
		addrs, _, _ = dohScriptQuery(cache, 15*time.Second, "A", "boot2.bringyour.com")
		if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("10.0.0.1")}) {
			t.Fatalf("unnamed first query: got %v, want 10.0.0.1", addrs)
		}
		time.Sleep(cache.settings.MinCacheTtl + time.Second)
		cache.bootstrapLookupIP = func(context.Context, string, string) ([]net.IP, error) {
			calls++
			return []net.IP{net.ParseIP("192.0.2.9")}, nil
		}
		addrs, _, _ = dohScriptQuery(cache, 15*time.Second, "A", "boot2.bringyour.com")
		if !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("192.0.2.9")}) {
			t.Errorf("unnamed after MinCacheTtl: got %v, want re-queried 192.0.2.9", addrs)
		}
	})
}
