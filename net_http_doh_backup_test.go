package connect

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	testDohAnswer int32 = iota
	testDohUnavailable
	testDohServfail
	testDohNxdomain
	testDohSilent
)

type testDohServer struct {
	url  string
	cert *x509.Certificate
	mode atomic.Int32
	hits atomic.Int32
}

func newTestDohServer(t *testing.T, mode int32) *testDohServer {
	t.Helper()
	server := &testDohServer{}
	server.mode.Store(mode)
	httpServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.hits.Add(1)
		mode := server.mode.Load()
		switch mode {
		case testDohUnavailable:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case testDohSilent:
			<-r.Context().Done()
			return
		}
		wire, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var query dnsmessage.Message
		if err := query.Unpack(wire); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		response := dnsmessage.Message{
			Header:    dnsmessage.Header{Response: true},
			Questions: query.Questions,
		}
		switch mode {
		case testDohServfail:
			response.RCode = dnsmessage.RCodeServerFailure
		case testDohNxdomain:
			response.RCode = dnsmessage.RCodeNameError
		default:
			response.Answers = []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Name: query.Questions[0].Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
				Body:   &dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}},
			}}
		}
		out, err := response.Pack()
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		w.Write(out)
	}))
	httpServer.EnableHTTP2 = true
	httpServer.StartTLS()
	t.Cleanup(httpServer.Close)
	server.url = httpServer.URL + "/dns-query"
	server.cert = httpServer.Certificate()
	return server
}

func testBackupSettings(primary *testDohServer, backup *testDohServer) *DohSettings {
	roots := x509.NewCertPool()
	roots.AddCert(primary.cert)
	roots.AddCert(backup.cert)
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.IpVersion = 4
	settings.DohServerStagger = 0
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh:      true,
		TlsConfig:            &tls.Config{RootCAs: roots},
		RemoteDohServersIpv4: []DohServer{{Url: primary.url, Format: DohFormatWire}},
		BackupDohServersIpv4: []DohServer{{Url: backup.url, Format: DohFormatWire}},
	}
	return settings
}

func testBackupQuery(t *testing.T, cache *DohCache, name string, timeout time.Duration) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return len(cache.Query(ctx, "A", name))
}

func TestDohBackupOnlyWhenNoPrimaryResponds(t *testing.T) {
	for _, test := range []struct {
		name       string
		mode       int32
		addrs      int
		backupHits int32
	}{
		{"answering primary", testDohAnswer, 1, 0},
		{"primary servfail", testDohServfail, 0, 0},
		{"primary nxdomain", testDohNxdomain, 0, 0},
		{"unavailable primary", testDohUnavailable, 1, 1},
	} {
		primary := newTestDohServer(t, test.mode)
		backup := newTestDohServer(t, testDohAnswer)
		cache := NewDohCache(testBackupSettings(primary, backup))
		if addrs := testBackupQuery(t, cache, "probe.example", 10*time.Second); addrs != test.addrs {
			t.Errorf("%s: %d addresses, want %d", test.name, addrs, test.addrs)
		}
		if hits := backup.hits.Load(); hits != test.backupHits {
			t.Errorf("%s: backup asked %d times, want %d", test.name, hits, test.backupHits)
		}
		cache.Close()
	}
}

func TestDohBackupCanBeTurnedOff(t *testing.T) {
	defer SetDohBackupEnabled(SetDohBackupEnabled(false))
	primary := newTestDohServer(t, testDohUnavailable)
	backup := newTestDohServer(t, testDohAnswer)
	cache := NewDohCache(testBackupSettings(primary, backup))
	defer cache.Close()
	if addrs := testBackupQuery(t, cache, "probe.example", 10*time.Second); addrs != 0 || backup.hits.Load() != 0 {
		t.Fatalf("backups off: %d addresses, backup asked %d times", addrs, backup.hits.Load())
	}
}

// Primaries that stay silent use up the first lookup's time. Later lookups
// keep part of their time for the backups, and ask the primaries first still.
func TestDohBackupAfterSilentPrimaries(t *testing.T) {
	primary := newTestDohServer(t, testDohSilent)
	backup := newTestDohServer(t, testDohAnswer)
	cache := NewDohCache(testBackupSettings(primary, backup))
	defer cache.Close()

	testBackupQuery(t, cache, "first.example", time.Second)
	if addrs := testBackupQuery(t, cache, "second.example", 2*time.Second); addrs != 1 {
		t.Fatalf("second lookup: %d addresses, want the backup's answer", addrs)
	}
	if hits := primary.hits.Load(); hits != 2 {
		t.Errorf("primary asked %d times, want once per lookup", hits)
	}

	// a primary that answers again ends it
	primary.mode.Store(testDohAnswer)
	backupHits := backup.hits.Load()
	testBackupQuery(t, cache, "third.example", 2*time.Second)
	if hits := backup.hits.Load(); hits != backupHits {
		t.Errorf("backup asked while the primary answers")
	}
}

func TestDohBackupDefaults(t *testing.T) {
	resolver := DefaultDnsResolverSettings()
	primaries := dohServerUrls(resolver.RemoteDohServersIpv4)
	if len(primaries) != 4 {
		t.Fatalf("primaries changed: %v", primaries)
	}
	backups := dohServerUrls(resolver.BackupDohServersIpv4)
	want := []string{
		"https://223.5.5.5/dns-query",
		"https://1.12.12.12/dns-query",
		"https://77.88.8.8/dns-query",
		"https://86.54.11.100/dns-query",
		"https://94.140.14.140/dns-query",
	}
	if !slices.Equal(backups, want) {
		t.Fatalf("backups %v, want %v", backups, want)
	}
	backups6 := dohServerUrls(resolver.BackupDohServersIpv6)
	want6 := []string{
		"https://[2400:3200::1]/dns-query",
		"https://[2a02:6b8::feed:0ff]/dns-query",
		"https://[2a13:1001::86:54:11:100]/dns-query",
		"https://[2a10:50c0::1:ff]/dns-query",
	}
	if !slices.Equal(backups6, want6) {
		t.Fatalf("v6 backups %v, want %v", backups6, want6)
	}
	for _, server := range resolver.BackupDohServersIpv6 {
		u, err := url.Parse(server.Url)
		if err != nil || u.Scheme != "https" {
			t.Fatalf("bad v6 backup url %q: %v", server.Url, err)
		}
		ip := net.ParseIP(u.Hostname())
		if ip == nil || ip.To4() != nil {
			t.Fatalf("v6 backup %q must be an IPv6 literal", server.Url)
		}
		if server.Format != DohFormatWire {
			t.Fatalf("v6 backup %q has format %q, want wire", server.Url, server.Format)
		}
		// each v6 backup is an operator whose v4 backup is shipped too
		sibling := ""
		for _, pair := range knownDohUrlPairs {
			if pair[1] == server.Url {
				sibling = pair[0]
			}
		}
		if sibling == "" || !slices.Contains(backups, sibling) {
			t.Errorf("v6 backup %s has no shipped v4 sibling in knownDohUrlPairs", server.Url)
		}
	}
}

// A caller that replaces the default servers with its own does not send its
// names to the shipped public backups.
func TestDohBackupDefaultsGoWithTheDefaultServers(t *testing.T) {
	shipped := DefaultDohSettings()
	shipped.IpVersion = 4
	if lists := newDohServerLists(shipped); len(lists.backupDoh) == 0 {
		t.Fatal("the default servers have no backups")
	}
	own := DefaultDohSettings()
	own.IpVersion = 4
	own.DnsResolverSettings.RemoteDohServersIpv4 = []DohServer{{Url: "https://192.0.2.1/dns-query", Format: DohFormatWire}}
	if lists := newDohServerLists(own); len(lists.backupDoh) != 0 {
		t.Fatalf("own servers got the shipped backups: %v", lists.backupDoh)
	}

	shipped6 := DefaultDohSettings()
	shipped6.IpVersion = 6
	if lists := newDohServerLists(shipped6); len(lists.backupDoh) != len(shipped6.DnsResolverSettings.BackupDohServersIpv6) {
		t.Fatalf("the default v6 servers got backups %v", dohServerUrls(lists.backupDoh))
	}
	own6 := DefaultDohSettings()
	own6.IpVersion = 6
	own6.DnsResolverSettings.RemoteDohServersIpv6 = []DohServer{{Url: "https://[2001:db8::1]/dns-query", Format: DohFormatWire}}
	if lists := newDohServerLists(own6); len(lists.backupDoh) != 0 {
		t.Fatalf("own v6 servers got the shipped backups: %v", dohServerUrls(lists.backupDoh))
	}

	// on a dual-stack host each family's shipped backups follow that family's
	// shipped primaries only
	dualOwn4 := DefaultDohSettings()
	dualOwn4.IpVersion = 0
	dualOwn4.DnsResolverSettings.RemoteDohServersIpv4 = []DohServer{{Url: "https://192.0.2.1/dns-query", Format: DohFormatWire}}
	if got := dohServerUrls(newDohServerLists(dualOwn4).backupDoh); len(got) != 0 {
		t.Fatalf("replaced v4 primaries got backups %v, want none", got)
	}
	dualOwn6 := DefaultDohSettings()
	dualOwn6.IpVersion = 0
	dualOwn6.DnsResolverSettings.RemoteDohServersIpv6 = []DohServer{{Url: "https://[2001:db8::1]/dns-query", Format: DohFormatWire}}
	if got := dohServerUrls(newDohServerLists(dualOwn6).backupDoh); !slices.Equal(got, dohServerUrls(dualOwn6.DnsResolverSettings.BackupDohServersIpv4)) {
		t.Fatalf("replaced v6 primaries got backups %v, want the shipped v4 backups only", got)
	}
}

// A host with IPv6, including one with no IPv4 path, gets the IPv6 backups,
// and a caller that set its own backup list keeps that list as set.
func TestDohIpv6HostGetsABackup(t *testing.T) {
	withHostIpv6(t, true)
	dual := DefaultDohSettings()
	if dual.IpVersion != 0 {
		t.Fatalf("dual-stack host IpVersion = %d, want 0", dual.IpVersion)
	}
	lists := newDohServerLists(dual)
	v6 := 0
	for _, server := range lists.backupDoh {
		if strings.Contains(server.Url, "https://[") {
			v6++
		}
	}
	if v6 != len(DefaultDnsResolverSettings().BackupDohServersIpv6) {
		t.Fatalf("dual-stack host backups %v, want %d IPv6 backups", dohServerUrls(lists.backupDoh), len(DefaultDnsResolverSettings().BackupDohServersIpv6))
	}
	if len(lists.backupDoh) != len(DefaultDnsResolverSettings().BackupDohServersIpv4)+len(DefaultDnsResolverSettings().BackupDohServersIpv6) {
		t.Fatalf("dual-stack host backups %v, want both families", dohServerUrls(lists.backupDoh))
	}

	only6 := DefaultDohSettings()
	only6.IpVersion = 6
	lists6 := newDohServerLists(only6)
	if len(lists6.backupDoh) == 0 {
		t.Fatal("an IPv6-only host got no backup")
	}
	for _, server := range lists6.backupDoh {
		u, err := url.Parse(server.Url)
		if err != nil || net.ParseIP(u.Hostname()) == nil || net.ParseIP(u.Hostname()).To4() != nil {
			t.Fatalf("IPv6-only host backup %q is not an IPv6 literal", server.Url)
		}
	}
	if len(lists6.backupDoh) != len(DefaultDnsResolverSettings().BackupDohServersIpv6) {
		t.Fatalf("IPv6-only host backups %v, want the shipped v6 backups", dohServerUrls(lists6.backupDoh))
	}

	custom := DefaultDohSettings()
	custom.IpVersion = 6
	customBackup := DohServer{Url: "https://[2001:db8::2]/dns-query", Format: DohFormatWire}
	custom.DnsResolverSettings.BackupDohServersIpv6 = []DohServer{customBackup}
	if got := newDohServerLists(custom).backupDoh; !slices.Equal(got, []DohServer{customBackup}) {
		t.Fatalf("custom v6 backups = %v, want the caller's server", dohServerUrls(got))
	}
}

// Names the provider resolves for others have their own two backups. The
// provider's own lookups keep all five.
func TestCarriedDohSettingsBackups(t *testing.T) {
	want4 := []string{"https://86.54.11.100/dns-query", "https://94.140.14.140/dns-query"}
	want6 := []string{"https://[2a13:1001::86:54:11:100]/dns-query", "https://[2a10:50c0::1:ff]/dns-query"}
	for _, test := range []struct {
		ipVersion int
		want      []string
	}{
		{4, want4},
		{6, want6},
		{0, slices.Concat(want4, want6)},
	} {
		settings := CarriedDohSettings()
		settings.IpVersion = test.ipVersion
		got := dohServerUrls(newDohServerLists(settings).backupDoh)
		slices.Sort(got)
		want := slices.Sorted(slices.Values(test.want))
		if !slices.Equal(got, want) {
			t.Errorf("ip version %d: carried backups %v, want %v", test.ipVersion, got, want)
		}
		// what is asked is a shipped backup of the provider too
		defaults := DefaultDnsResolverSettings()
		for _, server := range newDohServerLists(settings).backupDoh {
			if !slices.Contains(slices.Concat(defaults.BackupDohServersIpv4, defaults.BackupDohServersIpv6), server) {
				t.Errorf("carried backup %v is not a shipped backup", server)
			}
		}
	}
	if own := DefaultDnsResolverSettings(); len(own.BackupDohServersIpv4) != 5 || len(own.BackupDohServersIpv6) != 4 {
		t.Errorf("the provider's own lookups lost a backup: %v %v", own.BackupDohServersIpv4, own.BackupDohServersIpv6)
	}
}

// The two carried backups are shipped servers: a caller that replaces the
// default servers does not send its names to them.
func TestCarriedDohBackupsGoWithTheDefaultServers(t *testing.T) {
	own := CarriedDohSettings()
	own.IpVersion = 4
	own.DnsResolverSettings.RemoteDohServersIpv4 = []DohServer{{Url: "https://192.0.2.1/dns-query", Format: DohFormatWire}}
	if got := newDohServerLists(own).backupDoh; len(got) != 0 {
		t.Errorf("own v4 servers got backups %v", dohServerUrls(got))
	}
	own6 := CarriedDohSettings()
	own6.IpVersion = 6
	own6.DnsResolverSettings.RemoteDohServersIpv6 = []DohServer{{Url: "https://[2001:db8::1]/dns-query", Format: DohFormatWire}}
	if got := newDohServerLists(own6).backupDoh; len(got) != 0 {
		t.Errorf("own v6 servers got backups %v", dohServerUrls(got))
	}
}
