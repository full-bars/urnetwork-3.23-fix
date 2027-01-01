package connect

// The post-quantum check of the platform's servers (platform_auth.go) judges
// each api connection once, however many answers it carries. A pending check
// is capped at PlatformAuthSettings.HttpConnectionCapacity. A verdict must
// outlive that cap, since the server proves only once per connection, so it is
// kept until the connection is gone (judgeHttpConnectionWithLock). Both are
// keyed by a weak pointer to the connection (platformAuthHttpConnectionKey):
// a closed connection must not stay reachable with everything its tls state
// holds. The sdk builds the policy of every space with connect's default
// settings (sdk newSpacePlatformAuthPolicy), a phone's client is PQ-on by
// default (sdk DefaultPostQuantumEncryption), and nothing charges a followed
// connection to a ledger.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	"github.com/urnetwork/connect/protocol"
)

// The api server's tls chain: a root in the client's pool, and the chain the
// server presents, an intermediate and a leaf for the test names, shaped as
// the platform's public chain is.
type memoryBoundIosPlatformAuthChain struct {
	pool        *x509.CertPool
	certificate tls.Certificate
}

func newMemoryBoundIosPlatformAuthChain(t *testing.T) *memoryBoundIosPlatformAuthChain {
	t.Helper()
	notBefore := time.Now().Add(-1 * time.Hour)
	notAfter := time.Now().Add(90 * 24 * time.Hour)
	create := func(template *x509.Certificate, parent *x509.Certificate, publicKey any, signer any) (*x509.Certificate, []byte) {
		der, err := x509.CreateCertificate(rand.Reader, template, parent, publicKey, signer)
		if err != nil {
			t.Fatal(err)
		}
		certificate, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return certificate, der
	}
	newKey := func(curve elliptic.Curve) *ecdsa.PrivateKey {
		key, err := ecdsa.GenerateKey(curve, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	rootKey := newKey(elliptic.P384())
	rootTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "memory bound test root"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	root, _ := create(rootTemplate, rootTemplate, &rootKey.PublicKey, rootKey)
	intermediateKey := newKey(elliptic.P384())
	intermediate, intermediateDer := create(&x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "memory bound test intermediate"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
		IssuingCertificateURL: []string{"http://root.ca.example/"},
		CRLDistributionPoints: []string{"http://root.ca.example/crl"},
	}, root, &intermediateKey.PublicKey, rootKey)
	leafKey := newKey(elliptic.P256())
	_, leafDer := create(&x509.Certificate{
		SerialNumber:          big.NewInt(3),
		Subject:               pkix.Name{CommonName: platformAuthTestApiHost},
		DNSNames:              []string{platformAuthTestApiHost, platformAuthTestConnectHost},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IssuingCertificateURL: []string{"http://intermediate.ca.example/"},
		CRLDistributionPoints: []string{"http://intermediate.ca.example/crl"},
	}, intermediate, &leafKey.PublicKey, intermediateKey)
	pool := x509.NewCertPool()
	pool.AddCert(root)
	return &memoryBoundIosPlatformAuthChain{
		pool: pool,
		certificate: tls.Certificate{
			Certificate: [][]byte{leafDer, intermediateDer},
			PrivateKey:  leafKey,
		},
	}
}

// The in-memory listener of the api server: each dial is a pipe whose server
// end the server accepts, so every goroutine of both ends is the bubble's.
type memoryBoundIosPlatformAuthListener struct {
	conns     chan net.Conn
	closed    chan struct{}
	closeOnce sync.Once
}

func newMemoryBoundIosPlatformAuthListener() *memoryBoundIosPlatformAuthListener {
	return &memoryBoundIosPlatformAuthListener{
		conns:  make(chan net.Conn),
		closed: make(chan struct{}),
	}
}

func (self *memoryBoundIosPlatformAuthListener) Accept() (net.Conn, error) {
	select {
	case conn := <-self.conns:
		return conn, nil
	case <-self.closed:
		return nil, net.ErrClosed
	}
}

func (self *memoryBoundIosPlatformAuthListener) Close() error {
	self.closeOnce.Do(func() {
		close(self.closed)
	})
	return nil
}

func (self *memoryBoundIosPlatformAuthListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 443}
}

func (self *memoryBoundIosPlatformAuthListener) dial(ctx context.Context) (net.Conn, error) {
	clientConn, serverConn := net.Pipe()
	select {
	case self.conns <- serverConn:
		return clientConn, nil
	case <-self.closed:
	case <-ctx.Done():
	}
	clientConn.Close()
	serverConn.Close()
	return nil, net.ErrClosed
}

// An api server over h2 that proves on the first answer of each connection
// that asks, as the platform's front does, and a client of it that dials each
// request on a new connection through the Chrome hello of the strategy's api
// path (newClientTlsHandshaker), keeping a weak pointer to every connection it
// dialed.
type memoryBoundIosPlatformAuthApi struct {
	t          *testing.T
	listener   *memoryBoundIosPlatformAuthListener
	server     *http.Server
	served     chan struct{}
	baseConfig *tls.Config
	handshaker *clientTlsHandshaker
	conns      []weak.Pointer[chromeTlsConn]
	h2Count    int
}

func newMemoryBoundIosPlatformAuthApi(t *testing.T, front *platformAuthTestFront) *memoryBoundIosPlatformAuthApi {
	t.Helper()
	chain := newMemoryBoundIosPlatformAuthChain(t)
	type connKey struct{}
	api := &memoryBoundIosPlatformAuthApi{
		t:        t,
		listener: newMemoryBoundIosPlatformAuthListener(),
		server: &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proved := r.Context().Value(connKey{}).(*atomic.Bool)
				if asks, _ := ParsePlatformAuthRequestHeader(r.Header.Get(PlatformAuthRequestHeader)); asks && proved.CompareAndSwap(false, true) {
					w.Header().Set(PlatformAuthProofHeader, front.proofHeader(t, protocol.PlatformServiceApi, r.TLS))
				}
				w.WriteHeader(http.StatusOK)
				io.WriteString(w, "{}")
			}),
			TLSConfig: &tls.Config{
				Certificates: []tls.Certificate{chain.certificate},
				NextProtos:   []string{"h2", "http/1.1"},
			},
			ConnContext: func(ctx context.Context, c net.Conn) context.Context {
				return context.WithValue(ctx, connKey{}, &atomic.Bool{})
			},
		},
		served:     make(chan struct{}),
		baseConfig: newClientTlsConfig(&tls.Config{RootCAs: chain.pool, MinVersion: tls.VersionTLS12}, clientHttpNextProtos),
	}
	api.handshaker = newClientTlsHandshaker("")
	if !api.handshaker.chrome(api.baseConfig) {
		t.Fatal("the api path does not present the Chrome hello")
	}
	go func() {
		defer close(api.served)
		api.server.Serve(tls.NewListener(api.listener, api.server.TLSConfig))
	}()
	return api
}

// One api request on a new connection, armed and observed by policy as the
// strategy's attempts are (armHttpRequest, do), its connection closed
// after the answer, as the transport's idle close closes it.
func (self *memoryBoundIosPlatformAuthApi) request(policy *PlatformAuthPolicy) {
	self.t.Helper()
	transport := &http.Transport{
		DialTLSContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			rawConn, err := self.listener.dial(ctx)
			if err != nil {
				return nil, err
			}
			config := self.baseConfig.Clone()
			config.ServerName = platformAuthTestApiHost
			conn, err := self.handshaker.handshake(ctx, rawConn, config)
			if err != nil {
				return nil, err
			}
			self.conns = append(self.conns, weak.Make(conn.(*chromeTlsConn)))
			return conn, nil
		},
		ForceAttemptHTTP2: true,
	}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequest(http.MethodGet, "https://"+platformAuthTestApiHost+"/hello", nil)
	if err != nil {
		self.t.Fatal(err)
	}
	armed, attempt := policy.armHttpRequest(request)
	if attempt == nil {
		self.t.Fatal("a PQ-on client's api request was not armed")
	}
	response, err := attempt.do(&http.Client{Transport: transport}, armed)
	if err != nil {
		self.t.Fatal(err)
	}
	io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if response.ProtoMajor == 2 {
		self.h2Count += 1
	}
}

// The connections dialed so far that are still reachable. Read after a
// collection.
func (self *memoryBoundIosPlatformAuthApi) reachableCount() int {
	count := 0
	for _, conn := range self.conns {
		if conn.Value() != nil {
			count += 1
		}
	}
	return count
}

func (self *memoryBoundIosPlatformAuthApi) close() {
	self.server.Close()
	self.listener.Close()
	<-self.served
}

// One round's measures, taken in its bubble and judged outside it, so a round
// past the bound does not hide the rounds after it.
type memoryBoundIosPlatformAuthRound struct {
	connectionCount int
	limit           int
	h2Count         int
	// the policy's pending and judged entries once every connection closed
	pendingCount int
	judgedCount  int
	// the closed connections still reachable while the policy keeps its
	// entries
	pinnedCount int
	// what the entries keep reachable: the retained bytes dropping them
	// releases
	pinnedByteCount int64
}

// The api connections of an iOS device's space: each answered connection is
// judged by its PQ-on policy, and the device opens a new one for each api
// burst after the transport's 90-second idle close, each network change and
// each dialer a race tries. Rounds of 8, 64 and 128 connections, each closed
// after its answer: no closed connection stays reachable, the policy keeps at
// most one verdict per connection and no more than the cap pending, and what
// its entries retain fits memoryBoundIosUnledgeredByteCount. The bytes are
// what dropping the entries releases, a heap delta in the shared test process.
func TestMemoryBoundIosPlatformAuthClosedApiConnectionsFitTheUnledgeredAllowance(t *testing.T) {
	MessagePoolStats()
	root := platformAuthTestKey(t, 0x01)
	front := newPlatformAuthTestFront(t, root, platformAuthTestNow.Add(-1*time.Hour), platformAuthTestNow.Add(71*time.Hour))
	rounds := []memoryBoundIosPlatformAuthRound{}
	for _, connectionCount := range []int{8, 64, 128} {
		synctest.Test(t, func(t *testing.T) {
			settings := DefaultPlatformAuthSettings()
			policy := newPlatformAuthTestPolicy(t, root, settings)
			api := newMemoryBoundIosPlatformAuthApi(t, front)
			for range connectionCount {
				api.request(policy)
				synctest.Wait()
			}
			// net/http's h2 client keeps the newest closed connection
			// reachable, outside the policy (a request the policy never armed
			// shows it too, an http/1.1 connection does not), until the
			// bubble's clock moves: a nanosecond releases it, yielding does not
			time.Sleep(time.Second)
			synctest.Wait()
			held := readMemoryBoundIosRetained()
			pinnedCount := api.reachableCount()
			pendingCount, judgedCount := func() (int, int) {
				policy.stateLock.Lock()
				defer policy.stateLock.Unlock()
				pendingCount := len(policy.httpConnections)
				judgedCount := len(policy.httpJudged)
				policy.httpConnections = nil
				policy.httpConnectionOrder = nil
				policy.httpJudged = nil
				return pendingCount, judgedCount
			}()
			released := readMemoryBoundIosRetained()
			rounds = append(rounds, memoryBoundIosPlatformAuthRound{
				connectionCount: connectionCount,
				limit:           settings.HttpConnectionCapacity,
				h2Count:         api.h2Count,
				pendingCount:    pendingCount,
				judgedCount:     judgedCount,
				pinnedCount:     pinnedCount,
				pinnedByteCount: held.since(released).byteCount(),
			})
			api.close()
			synctest.Wait()
		})
	}
	for _, round := range rounds {
		t.Logf("[memory-bound-ios] platform auth connections=%d h2=%d limit=%d pending=%d judged=%d pinned=%d pinned_bytes=%d allowance=%d",
			round.connectionCount, round.h2Count, round.limit, round.pendingCount, round.judgedCount, round.pinnedCount,
			round.pinnedByteCount, memoryBoundIosUnledgeredByteCount)
	}
	for _, round := range rounds {
		if round.h2Count != round.connectionCount {
			t.Errorf("%d of %d api answers came over h2, as the platform's do", round.h2Count, round.connectionCount)
		}
		if round.limit < round.pendingCount || round.connectionCount < round.judgedCount {
			t.Errorf("%d pending and %d judged entries for %d connections under a cap of %d", round.pendingCount, round.judgedCount, round.connectionCount, round.limit)
		}
		if round.pinnedCount != 0 {
			t.Errorf("%d closed api connections stay reachable", round.pinnedCount)
		}
		if memoryBoundIosUnledgeredByteCount < round.pinnedByteCount {
			t.Errorf("%d connections' entries retain %d bytes, past the %d an unledgered count may hold on iOS",
				round.connectionCount, round.pinnedByteCount, memoryBoundIosUnledgeredByteCount)
		}
	}
}
