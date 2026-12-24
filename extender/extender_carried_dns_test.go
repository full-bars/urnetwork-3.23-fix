package extender

import (
	"context"
	"net"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect"
)

var (
	ownNamesOnlyDohHosts = []string{
		"223.5.5.5", "2400:3200::1", // AliDNS
		"1.12.12.12",                     // DNSPod
		"77.88.8.8", "2a02:6b8::feed:ff", // Yandex
	}
	carriedBackupDohHosts4 = []string{"86.54.11.100", "94.140.14.140"}
	carriedBackupDohHosts6 = []string{"2a13:1001::86:54:11:100", "2a10:50c0::1:ff"}
)

// dohDialRecorder refuses every DoH dial and keeps the hosts asked.
type dohDialRecorder struct {
	mu    sync.Mutex
	hosts []string
}

func (self *dohDialRecorder) dial(_ context.Context, _ string, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	self.mu.Lock()
	defer self.mu.Unlock()
	self.hosts = append(self.hosts, net.ParseIP(host).String())
	return nil, net.ErrClosed
}

func (self *dohDialRecorder) take() []string {
	self.mu.Lock()
	defer self.mu.Unlock()
	hosts := self.hosts
	self.hosts = nil
	return hosts
}

// recordCarriedDohDials keeps the shipped server lists and replaces only the
// dial, so no lookup of the test leaves the process.
func recordCarriedDohDials(t *testing.T, ipVersion int) *dohDialRecorder {
	t.Helper()
	recorder := &dohDialRecorder{}
	shipped := carriedDohSettings
	t.Cleanup(func() { carriedDohSettings = shipped })
	carriedDohSettings = func() *connect.DohSettings {
		settings := shipped()
		settings.IpVersion = ipVersion
		settings.DohServerStagger = 0
		settings.DnsResolverSettings.EnableLocalDns = false
		settings.DialContextSettings = &connect.DialContextSettings{DialContext: recorder.dial}
		return settings
	}
	return recorder
}

func primaryDohHosts(t *testing.T, ipVersion int) []string {
	t.Helper()
	resolver := connect.DefaultDnsResolverSettings()
	var servers []connect.DohServer
	if ipVersion != 6 {
		servers = append(servers, resolver.RemoteDohServersIpv4...)
	}
	if ipVersion != 4 {
		servers = append(servers, resolver.RemoteDohServersIpv6...)
	}
	var hosts []string
	for _, server := range servers {
		u, err := url.Parse(server.Url)
		if err != nil {
			t.Fatal(err)
		}
		hosts = append(hosts, net.ParseIP(u.Hostname()).String())
	}
	return hosts
}

// With every default server down, a name a stranger caused reaches DNS4EU and
// AdGuard and never AliDNS, DNSPod or Yandex. dns_backup off stops the backups
// of a running extender, and on starts them again.
func TestExtenderCarriedNamesReachOnlyTheCarriedBackups(t *testing.T) {
	lookups := map[string]func(t *testing.T) func(name string){
		"dns forwarder": func(t *testing.T) func(string) {
			server := &ExtenderServer{settings: DefaultExtenderSettings()}
			forwarder := &extenderDnsForwarder{server: server, cancel: func() {}}
			t.Cleanup(forwarder.close)
			return func(name string) {
				if _, ok := forwarder.forward(context.Background(), dnsmessage.TypeA, name); ok {
					t.Error("a refused dial gave an answer")
				}
			}
		},
		"camouflage splice": func(t *testing.T) func(string) {
			settings := DefaultExtenderSettings()
			settings.DialContext = func(context.Context, string, string) (net.Conn, error) {
				return nil, net.ErrClosed
			}
			camouflage, err := newExtenderCamouflage(&ExtenderServer{settings: settings}, settings)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(camouflage.close)
			return func(name string) {
				if conn, err := camouflage.spliceDial(context.Background(), "tcp4", name); err == nil {
					conn.Close()
					t.Error("a refused dial gave a connection")
				}
			}
		},
	}
	for name, newLookup := range lookups {
		for _, ipVersion := range []int{4, 6, 0} {
			t.Run(name+" ip version "+string(rune('0'+ipVersion)), func(t *testing.T) {
				defer connect.SetDohBackupEnabled(connect.SetDohBackupEnabled(true))
				recorder := recordCarriedDohDials(t, ipVersion)
				lookup := newLookup(t)
				var backups []string
				if ipVersion != 6 {
					backups = append(backups, carriedBackupDohHosts4...)
				}
				if ipVersion != 4 {
					backups = append(backups, carriedBackupDohHosts6...)
				}
				primaries := primaryDohHosts(t, ipVersion)
				check := func(name string, want []string) {
					t.Helper()
					lookup(name)
					asked := recorder.take()
					for _, host := range asked {
						if slices.Contains(ownNamesOnlyDohHosts, host) {
							t.Errorf("%s: %s saw a carried name", name, host)
						}
					}
					slices.Sort(asked)
					asked = slices.Compact(asked)
					want = slices.Sorted(slices.Values(want))
					if !slices.Equal(asked, want) {
						t.Errorf("%s: asked %v, want %v", name, asked, want)
					}
				}
				check("first.example", slices.Concat(primaries, backups))
				connect.SetDohBackupEnabled(false)
				check("off.example", primaries)
				connect.SetDohBackupEnabled(true)
				check("on.example", slices.Concat(primaries, backups))
			})
		}
	}
}

// The owner's named servers see no carried name either.
func TestExtenderCarriedNamesSkipTheNamedServers(t *testing.T) {
	previous := connect.UserDnsServers()
	defer connect.SetUserDnsServers(previous)
	connect.SetUserDnsServers(connect.DnsServers{DohUrls: []string{"https://223.5.5.5/dns-query"}})

	recorder := recordCarriedDohDials(t, 4)
	cache := connect.NewDohCache(carriedDohSettings())
	defer cache.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cache.Query(ctx, "A", "named.example")
	cache.Forward(ctx, dnsmessage.TypeA, "named.example")
	asked := recorder.take()
	if len(asked) == 0 {
		t.Fatal("no server was asked")
	}
	if slices.Contains(asked, "223.5.5.5") {
		t.Fatal("a named server saw a carried name")
	}
}
