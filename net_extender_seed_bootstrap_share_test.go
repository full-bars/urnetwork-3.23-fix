package connect

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testSeedMirrorFor(t *testing.T, server *httptest.Server, name string) *ExtenderSeedMirror {
	address := server.Listener.Addr().String()
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	return &ExtenderSeedMirror{Url: "https://" + net.JoinHostPort(name, port) + "/v1/seed.bin", Address: address}
}

func runTestSeedShare(t *testing.T, mirrors []*ExtenderSeedMirror, configure func(*ExtenderSeedBootstrapSettings)) *ExtenderSeedBootstrapResult {
	bootstrap := newTestSeedBootstrap(t)
	settings := bootstrap.settings(mirrors...)
	configure(settings)
	result, _ := ExtenderSeedBootstrap(t.Context(), bootstrap.directory, bootstrap.acceptor, settings)
	return result
}

// A mirror request looks like a browser's: the browser hello with ALPN
// http/1.1, and a browser User-Agent.
func TestExtenderSeedBootstrapLooksLikeABrowser(t *testing.T) {
	ResetTlsClientHelloGate()
	certificate, pool := newTestSeedMirrorCertificate(t)
	var stateLock sync.Mutex
	var alpn []string
	var grease bool
	var userAgent string
	server := newTestSeedMirrorServer(t, certificate, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stateLock.Lock()
		defer stateLock.Unlock()
		userAgent = r.Header.Get("User-Agent")
		w.WriteHeader(http.StatusNotFound)
	}))
	server.TLS.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		stateLock.Lock()
		defer stateLock.Unlock()
		alpn = slices.Clone(hello.SupportedProtos)
		grease = slices.ContainsFunc(hello.CipherSuites, func(suite uint16) bool {
			return suite&0x0f0f == 0x0a0a && suite>>8 == suite&0xff
		})
		return nil, nil
	}
	mirror := testSeedMirrorFor(t, server, testSeedMirrorNames[0])
	runTestSeedShare(t, []*ExtenderSeedMirror{mirror}, func(settings *ExtenderSeedBootstrapSettings) {
		settings.RootCAs = pool
	})

	stateLock.Lock()
	defer stateLock.Unlock()
	if !slices.Equal(alpn, []string{"http/1.1"}) || !grease {
		t.Fatalf("not the browser hello: alpn=%q grease=%v", alpn, grease)
	}
	if !strings.HasPrefix(userAgent, "Mozilla/5.0 ") {
		t.Fatalf("user agent %q", userAgent)
	}
}

// A mirror that sends large partial bodies spends its own bytes, not the
// pass's, and every mirror gets a first attempt before any retry.
func TestExtenderSeedBootstrapShareOfOneMirror(t *testing.T) {
	certificate, pool := newTestSeedMirrorCertificate(t)
	var cutCount, lastCount atomic.Int64
	cut := newTestSeedMirrorServer(t, certificate, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cutCount.Add(1)
		// promise more than is sent, then drop the connection
		w.Header().Set("Content-Length", "65000")
		w.Write(make([]byte, 60*1024))
	}))
	last := newTestSeedMirrorServer(t, certificate, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastCount.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	result := runTestSeedShare(t, []*ExtenderSeedMirror{
		testSeedMirrorFor(t, cut, testSeedMirrorNames[0]),
		testSeedMirrorFor(t, last, testSeedMirrorNames[1]),
	}, func(settings *ExtenderSeedBootstrapSettings) {
		settings.RootCAs = pool
		settings.ParallelCount = 1
		settings.MinBackoff = time.Millisecond
		settings.MaxBackoff = time.Millisecond
	})
	if lastCount.Load() != 1 {
		t.Fatalf("the second mirror was asked %d times", lastCount.Load())
	}
	if int64(2*ExtenderSeedMaxEnvelopeByteCount) < result.ByteCount {
		t.Fatalf("one mirror took %d bytes of the pass", result.ByteCount)
	}
}

func TestExtenderSeedBootstrapTriesEveryMirror(t *testing.T) {
	certificate, pool := newTestSeedMirrorCertificate(t)
	server := newTestSeedMirrorServer(t, certificate, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	mirrors := []*ExtenderSeedMirror{}
	for range ExtenderSeedMaxMirrorCount {
		mirrors = append(mirrors, testSeedMirrorFor(t, server, testSeedMirrorNames[0]))
	}
	result := runTestSeedShare(t, mirrors, func(settings *ExtenderSeedBootstrapSettings) {
		settings.RootCAs = pool
		settings.MinBackoff = time.Millisecond
		settings.MaxBackoff = time.Millisecond
	})
	for i, mirror := range result.Mirrors {
		if mirror.AttemptCount == 0 {
			t.Fatalf("mirror %d was never tried", i)
		}
	}
}
