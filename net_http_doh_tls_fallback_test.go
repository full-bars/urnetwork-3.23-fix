package connect

// The nameless retry of a named DoH handshake (net_http_doh_tls_name.go).
// Some networks reset or garble a tls handshake without a server name, which
// is why the dial of an operator's address sends its name. Censors that block
// a well known DoH name do the opposite. So a named handshake that ends before
// the server's hello, and with no certificate seen, is retried once on the
// same server without a name, verified against the address, inside the
// handshake timer. A certificate that does not verify for the name is never
// retried without it. Each holds as well where the DoH verified-chain cache
// verifies the chains (net_http_doh_tls.go). The servers are local tls servers that act on each
// ClientHello by its server name (testDohNameServer), the resolvers are
// walked from the lists connect ships, and only documentation addresses and
// .example names appear here.

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// One lookup of dohUrl's family through a cache over settings: its addresses
// and the cache's counts of named handshakes and nameless retries.
func testDohFallbackLookup(t *testing.T, dohUrl string, settings *DohSettings) ([]netip.Addr, *dohTlsNameCounts) {
	t.Helper()
	cache := NewDohCache(settings)
	defer cache.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	recordType := "A"
	if testDohUrlAddr(dohUrl).Is6() {
		recordType = "AAAA"
	}
	addrs := cache.Query(ctx, recordType, "probe.example")
	return addrs, cache.tlsNameCounts
}

// A server that resets every handshake without a name, as the egress of
// provider fleets behind third-party proxies does, is reached under the name,
// once.
func TestDohDialReachesByNameAServerThatResetsNamelessHandshakes(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached=%t", cached), func(t *testing.T) {
			before := GetDohTlsHandshakeStats()
			for _, dohUrl := range testShippedIpAddressedDohUrls(t) {
				server := newTestDohNameServer(t)
				if cached {
					server.verifyThroughTheDohChainCache(t)
				}
				server.actOnHellos(func(helloName string) testDohHelloAction {
					if helloName == "" {
						return testDohHelloReset
					}
					return testDohHelloServe
				})
				addrs, counts := testDohFallbackLookup(t, dohUrl, server.dohSettings(dohUrl))
				if len(addrs) == 0 {
					t.Errorf("%s: no answer from a server that resets only nameless handshakes (hellos %q)", dohUrl, server.recordedHelloNames())
					continue
				}
				if helloNames := server.recordedHelloNames(); slices.Contains(helloNames, "") || len(helloNames) == 0 || !testIsTlsHostName(helloNames[0]) {
					t.Errorf("%s: handshake server names %q, want the operator's name alone", dohUrl, helloNames)
				}
				if counts.named.Load() == 0 || counts.namelessRetries.Load() != 0 {
					t.Errorf("%s: named %d, nameless retries %d, want named handshakes and no retry", dohUrl, counts.named.Load(), counts.namelessRetries.Load())
				}
			}
			if after := GetDohTlsHandshakeStats(); cached && after.FullCount == before.FullCount {
				t.Error("no handshake verified through the cache")
			}
		})
	}
}

// A server whose network ends every named handshake before the server's
// hello, by a reset, an end of stream or a plaintext block page, as a censor
// of a DoH name does, is reached by one retry without a name, verified
// against the address.
func TestDohDialRetriesWithoutANameAServerThatEndsNamedHandshakes(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached=%t", cached), func(t *testing.T) {
			before := GetDohTlsHandshakeStats()
			for _, action := range []testDohHelloAction{testDohHelloReset, testDohHelloEnd, testDohHelloGarbage} {
				for _, dohUrl := range testShippedIpAddressedDohUrls(t) {
					server := newTestDohNameServer(t)
					if cached {
						server.verifyThroughTheDohChainCache(t)
					}
					server.certifyAddrOnly(testDohUrlAddr(dohUrl))
					server.actOnHellos(func(helloName string) testDohHelloAction {
						if helloName != "" {
							return action
						}
						return testDohHelloServe
					})
					addrs, counts := testDohFallbackLookup(t, dohUrl, server.dohSettings(dohUrl))
					helloNames := server.recordedHelloNames()
					if len(addrs) == 0 {
						t.Errorf("action %d %s: no answer by the nameless retry (hellos %q)", action, dohUrl, helloNames)
						continue
					}
					if len(helloNames) != 2 || !testIsTlsHostName(helloNames[0]) || helloNames[1] != "" {
						t.Errorf("action %d %s: handshake server names %q, want the operator's name, then none", action, dohUrl, helloNames)
					}
					if counts.named.Load() != 0 || counts.namelessRetries.Load() != 1 || counts.nameless.Load() != 1 {
						t.Errorf("action %d %s: named %d, nameless retries %d, nameless %d, want 0, 1, 1", action, dohUrl, counts.named.Load(), counts.namelessRetries.Load(), counts.nameless.Load())
					}
				}
			}
			if after := GetDohTlsHandshakeStats(); cached && after.FullCount == before.FullCount {
				t.Error("no handshake verified through the cache")
			}
		})
	}
}

// A certificate that does not verify for the operator's name is never
// retried without the name, even where the address certificate would verify:
// the server answered under the name, and its failure is its own.
func TestDohDialNeverRetriesANameCertificateMismatchWithoutAName(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached=%t", cached), func(t *testing.T) {
			before := GetDohTlsHandshakeStats()
			for _, dohUrl := range testShippedIpAddressedDohUrls(t) {
				server := newTestDohNameServer(t)
				if cached {
					server.verifyThroughTheDohChainCache(t)
				}
				server.certifyAddrOnly(testDohUrlAddr(dohUrl))
				server.actOnHellos(func(helloName string) testDohHelloAction {
					if helloName != "" {
						return testDohHelloWrongName
					}
					return testDohHelloServe
				})
				addrs, counts := testDohFallbackLookup(t, dohUrl, server.dohSettings(dohUrl))
				if len(addrs) != 0 {
					t.Errorf("%s: answered %v after a certificate for another name", dohUrl, addrs)
				}
				if helloNames := server.recordedHelloNames(); len(helloNames) == 0 || slices.Contains(helloNames, "") {
					t.Errorf("%s: handshake server names %q, want named handshakes only", dohUrl, helloNames)
				}
				if counts.namelessRetries.Load() != 0 {
					t.Errorf("%s: %d nameless retries after a certificate mismatch, want none", dohUrl, counts.namelessRetries.Load())
				}
			}
			if after := GetDohTlsHandshakeStats(); cached && after.FullCount == before.FullCount {
				t.Error("no handshake verified through the cache")
			}
		})
	}
}

// A named handshake that a censor drops gets NamedTlsTimeout, then one
// nameless retry on the same server, and the two together end at TlsTimeout:
// one named and one nameless handshake, the second at NamedTlsTimeout, and
// the request ends at TlsTimeout as a stall.
func TestDohDialRetriesOnceWithoutANameInsideTheHandshakeBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const tlsTimeout = 8 * time.Second
		const namedTlsTimeout = 3 * time.Second
		dohUrl := testShippedIpAddressedDohUrls(t)[0]
		settings := DefaultDohSettings()
		settings.Log = NewNoopLogger()
		settings.RequestTimeout = time.Hour
		settings.TlsTimeout = tlsTimeout
		settings.NamedTlsTimeout = namedTlsTimeout
		settings.DnsResolverSettings = &DnsResolverSettings{EnableRemoteDoh: true}
		server := []DohServer{{Url: dohUrl, Format: DohFormatWire}}
		if testDohUrlAddr(dohUrl).Is6() {
			settings.DnsResolverSettings.RemoteDohServersIpv6 = server
		} else {
			settings.DnsResolverSettings.RemoteDohServersIpv4 = server
		}

		type hello struct {
			name string
			at   time.Duration
		}
		var stateLock sync.Mutex
		hellos := []hello{}
		release := make(chan struct{})
		startTime := time.Now()
		serverConfig := &tls.Config{
			// reads every ClientHello and never answers it
			GetConfigForClient: func(clientHello *tls.ClientHelloInfo) (*tls.Config, error) {
				func() {
					stateLock.Lock()
					defer stateLock.Unlock()
					hellos = append(hellos, hello{name: clientHello.ServerName, at: time.Since(startTime)})
				}()
				<-release
				return nil, errors.New("released")
			},
		}
		peers := make(chan net.Conn, 8)
		settings.DialContextSettings = &DialContextSettings{
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				client, peer := net.Pipe()
				peers <- peer
				go tls.Server(peer, serverConfig).Handshake()
				return client, nil
			},
		}
		cache := NewDohCache(settings)
		defer cache.Close()
		defer func() {
			close(release)
			close(peers)
			for peer := range peers {
				peer.Close()
			}
			synctest.Wait()
		}()

		recordType := "A"
		if testDohUrlAddr(dohUrl).Is6() {
			recordType = "AAAA"
		}
		addrs := cache.Query(context.Background(), recordType, "stalled.example")
		if len(addrs) != 0 {
			t.Errorf("a stalled server answered %v", addrs)
		}
		if elapsed := time.Since(startTime); elapsed != tlsTimeout {
			t.Errorf("the lookup ended after %v, want at TlsTimeout %v", elapsed, tlsTimeout)
		}
		stateLock.Lock()
		defer stateLock.Unlock()
		if len(hellos) != 2 || !testIsTlsHostName(hellos[0].name) || hellos[0].at != 0 || hellos[1].name != "" || hellos[1].at != namedTlsTimeout {
			t.Errorf("hellos %+v, want one named at 0 and one nameless at %v", hellos, namedTlsTimeout)
		}
	})
}

// The handshake timers start after the tcp dial. A dial that takes longer than
// NamedTlsTimeout must not spend the time the named handshake needs.
func TestDohDialHandshakeTimersStartAfterTheDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const dialTime = 5 * time.Second
		dohUrl := testShippedIpAddressedDohUrls(t)[0]
		settings := DefaultDohSettings()
		settings.Log = NewNoopLogger()
		settings.RequestTimeout = time.Hour
		settings.TlsTimeout = 8 * time.Second
		settings.NamedTlsTimeout = 4 * time.Second
		settings.DnsResolverSettings = &DnsResolverSettings{EnableRemoteDoh: true}
		server := []DohServer{{Url: dohUrl, Format: DohFormatWire}}
		if testDohUrlAddr(dohUrl).Is6() {
			settings.DnsResolverSettings.RemoteDohServersIpv6 = server
		} else {
			settings.DnsResolverSettings.RemoteDohServersIpv4 = server
		}
		var stateLock sync.Mutex
		var hellos []time.Duration
		release := make(chan struct{})
		startTime := time.Now()
		serverConfig := &tls.Config{
			GetConfigForClient: func(clientHello *tls.ClientHelloInfo) (*tls.Config, error) {
				stateLock.Lock()
				hellos = append(hellos, time.Since(startTime))
				stateLock.Unlock()
				<-release
				return nil, errors.New("released")
			},
		}
		peers := make(chan net.Conn, 8)
		settings.DialContextSettings = &DialContextSettings{
			DialContext: func(ctx context.Context, _ string, _ string) (net.Conn, error) {
				select {
				case <-time.After(dialTime):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				client, peer := net.Pipe()
				peers <- peer
				go tls.Server(peer, serverConfig).Handshake()
				return client, nil
			},
		}
		cache := NewDohCache(settings)
		defer cache.Close()
		defer func() {
			close(release)
			close(peers)
			for peer := range peers {
				peer.Close()
			}
			synctest.Wait()
		}()
		recordType := "A"
		if testDohUrlAddr(dohUrl).Is6() {
			recordType = "AAAA"
		}
		cache.Query(context.Background(), recordType, "slowdial.example")
		stateLock.Lock()
		defer stateLock.Unlock()
		// the named hello goes out when the dial ends. The nameless retry waits
		// for the rest of the named timeout, then dials for 5s again.
		if len(hellos) != 2 || hellos[0] != dialTime || hellos[1] != dialTime+settings.NamedTlsTimeout+dialTime {
			t.Errorf("hellos at %v, want the named one at %v and the nameless one at %v", hellos, dialTime, dialTime+settings.NamedTlsTimeout+dialTime)
		}
	})
}
