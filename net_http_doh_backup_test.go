package connect

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"slices"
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
}
