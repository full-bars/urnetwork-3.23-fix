package connect

// A switch to refusing while the client runs: nothing it opened before the
// switch, and did not check, may carry a credential afterwards.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/urnetwork/connect/protocol"
)

type x509PoolForTest struct{ CertPool *x509.CertPool }

type platformAuthTestRequests struct {
	lock  sync.Mutex
	lines []string
}

func (self *platformAuthTestRequests) add(r *http.Request) {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.lines = append(self.lines, r.Host+" "+r.Method+" "+r.URL.Path+" auth="+r.Header.Get("Authorization"))
}

// Whether a request of path carried a credential.
func (self *platformAuthTestRequests) sentCredential(path string) bool {
	self.lock.Lock()
	defer self.lock.Unlock()
	for _, line := range self.lines {
		if strings.Contains(line, " "+path+" auth=Bearer") {
			return true
		}
	}
	return false
}

// An h2 api server that proves only on the pre-request, and only when prove is
// set. /start redirects to redirect when it is set.
func newPlatformAuthTestSwitchServer(t *testing.T, prove bool, redirect string) (string, *x509PoolForTest, *platformAuthTestRequests) {
	t.Helper()
	root := platformAuthTestKey(t, 0x01)
	front := newPlatformAuthTestFront(t, root, platformAuthTestNow.Add(-time.Hour), platformAuthTestNow.Add(71*time.Hour))
	tlsCertificate, pool := platformAuthTestTlsCertificate(t)
	requests := &platformAuthTestRequests{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.add(r)
		if prove && r.URL.Path == PlatformAuthPath {
			w.Header().Set(PlatformAuthProofHeader, front.proofHeader(t, protocol.PlatformServiceApi, r.TLS))
			return
		}
		if redirect != "" && r.URL.Path == "/start" {
			http.Redirect(w, r, redirect, http.StatusTemporaryRedirect)
			return
		}
		io.WriteString(w, "{}")
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCertificate}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server.Listener.Addr().String(), &x509PoolForTest{CertPool: pool}, requests
}

func newPlatformAuthTestSwitchDialer(policy *PlatformAuthPolicy, address string, pool *x509PoolForTest) *clientDialer {
	settings := DefaultClientStrategySettings()
	settings.PlatformAuthPolicy = policy
	dial := func(protos ...string) DialTlsContextFunction {
		return func(ctx context.Context, network string, target string) (net.Conn, error) {
			serverName, _, err := net.SplitHostPort(target)
			if err != nil {
				return nil, err
			}
			return (&tls.Dialer{Config: &tls.Config{RootCAs: pool.CertPool, ServerName: serverName, NextProtos: protos}}).DialContext(ctx, network, address)
		}
	}
	return &clientDialer{settings: settings, dialTlsContext: dial("http/1.1"), httpDialTlsContext: dial("h2", "http/1.1")}
}

// One api attempt as the strategy makes it: the dialer's client, then armed.
func platformAuthTestAttempt(t *testing.T, policy *PlatformAuthPolicy, dialer *clientDialer, path string) (*http.Response, error) {
	t.Helper()
	client := dialer.HttpClient()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+platformAuthTestApiHost+path, strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer synthetic-test")
	armed, attempt := policy.armHttpRequest(request)
	response, err := attempt.do(client, armed)
	if err == nil {
		io.Copy(io.Discard, response.Body)
		response.Body.Close()
	}
	return response, err
}

// A connection pooled in log mode, and never proven, is not reused once the
// client refuses. Without a switch the client and its pool are kept.
func TestPlatformAuthLiveSwitchDropsPooledConnections(t *testing.T) {
	policy := newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), nil)
	address, pool, requests := newPlatformAuthTestSwitchServer(t, false, "")
	dialer := newPlatformAuthTestSwitchDialer(policy, address, pool)
	defer dialer.Close()

	if _, err := platformAuthTestAttempt(t, policy, dialer, "/one"); err != nil {
		t.Fatal(err)
	}
	// the default mode never drops a client
	client := dialer.HttpClient()
	policy.SetMode(PlatformAuthModeLog)
	policy.SetPostQuantum(false)
	policy.SetPostQuantum(true)
	policy.SetMode(PlatformAuthModeRelease)
	if dialer.HttpClient() != client {
		t.Fatal("a client was replaced without refusing")
	}

	policy.SetMode(PlatformAuthModeEnforce)
	if _, err := platformAuthTestAttempt(t, policy, dialer, "/two"); !errors.Is(err, ErrPlatformAuthRefused) {
		t.Fatalf("after the switch: err = %v, want a refusal", err)
	}
	if requests.sentCredential("/two") {
		t.Fatalf("the credential left on an unchecked connection: %q", requests.lines)
	}
}

// off to on turns refusing on through SetPostQuantum.
func TestPlatformAuthSwitchFromOffDropsPooledConnections(t *testing.T) {
	policy := newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), nil)
	policy.SetPostQuantum(false)
	address, pool, requests := newPlatformAuthTestSwitchServer(t, false, "")
	dialer := newPlatformAuthTestSwitchDialer(policy, address, pool)
	defer dialer.Close()

	if _, err := platformAuthTestAttempt(t, policy, dialer, "/one"); err != nil {
		t.Fatal(err)
	}
	policy.SetMode(PlatformAuthModeEnforce)
	policy.SetPostQuantum(true)
	if _, err := platformAuthTestAttempt(t, policy, dialer, "/two"); !errors.Is(err, ErrPlatformAuthRefused) {
		t.Fatalf("after the switch: err = %v, want a refusal", err)
	}
	if requests.sentCredential("/two") {
		t.Fatalf("the credential left on an unchecked connection: %q", requests.lines)
	}
}

// A body that cannot be replayed takes its own transport, checked too.
func TestPlatformAuthRefusesAOneShotStreamPost(t *testing.T) {
	policy := newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), nil)
	policy.SetMode(PlatformAuthModeEnforce)
	address, pool, requests := newPlatformAuthTestSwitchServer(t, false, "")
	settings := DefaultClientStrategySettings()
	settings.PlatformAuthPolicy = policy
	settings.TlsConfig = &tls.Config{RootCAs: pool.CertPool}
	settings.DialContextSettings = &DialContextSettings{DialContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}}
	strategy := NewClientStrategy(t.Context(), settings)
	defer strategy.Close()

	_, err := HttpPostStreamWithStrategyRaw(t.Context(), strategy, "https://"+platformAuthTestApiHost+"/stream", io.MultiReader(strings.NewReader("x")), "synthetic-test")
	if !errors.Is(err, ErrPlatformAuthRefused) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if requests.sentCredential("/stream") {
		t.Fatalf("the credential left unchecked: %q", requests.lines)
	}
}

// A refusing client does not follow a checked host's redirect to a host that
// is not checked, where net/http would send the token or the body.
func TestPlatformAuthRefusesARedirectToAnUncheckedHost(t *testing.T) {
	policy := newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), nil)
	policy.SetMode(PlatformAuthModeEnforce)
	// a subdomain keeps Authorization across the redirect; it must be on the
	// certificate for the send to happen at all
	address, pool, requests := newPlatformAuthTestSwitchServer(t, true, "https://"+platformAuthTestConnectHost+"/end")
	policy.hostServices = map[string]string{platformAuthTestApiHost: protocol.PlatformServiceApi}
	dialer := newPlatformAuthTestSwitchDialer(policy, address, pool)
	defer dialer.Close()

	_, err := platformAuthTestAttempt(t, policy, dialer, "/start")
	if !errors.Is(err, ErrPlatformAuthRefused) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	for _, line := range requests.lines {
		if strings.Contains(line, " /end ") {
			t.Fatalf("the redirect was followed: %q", requests.lines)
		}
	}
}

// A guarded plain client serves one endpoint: while refusing it dials no
// other, which only a redirect would ask for.
func TestPlatformAuthGuardedTransportRefusesAnUncheckedHost(t *testing.T) {
	policy := newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), nil)
	policy.SetMode(PlatformAuthModeEnforce)
	address, pool, requests := newPlatformAuthTestSwitchServer(t, true, "https://"+platformAuthTestConnectHost+"/end")
	policy.hostServices = map[string]string{platformAuthTestApiHost: protocol.PlatformServiceApi}
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool.CertPool},
		DialContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, address)
		},
	}
	defer transport.CloseIdleConnections()
	policy.GuardHttpTransport("https://"+platformAuthTestApiHost, transport)
	response, err := (&http.Client{Transport: transport}).Post("https://"+platformAuthTestApiHost+"/start", "text/plain", strings.NewReader("x"))
	if response != nil {
		response.Body.Close()
	}
	if !errors.Is(err, ErrPlatformAuthRefused) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	for _, line := range requests.lines {
		if strings.Contains(line, " /end ") {
			t.Fatalf("the redirect was followed: %q", requests.lines)
		}
	}
}

// A platform transport's session. prove puts a proof on the 101;
// switchInDial turns refusing on while the first upgrade is being answered.
func runPlatformAuthTestSession(t *testing.T, prove bool, switchInDial bool) {
	root := platformAuthTestKey(t, 0x01)
	front := newPlatformAuthTestFront(t, root, platformAuthTestNow.Add(-time.Hour), platformAuthTestNow.Add(71*time.Hour))
	policy := newPlatformAuthTestPolicy(t, root, nil)
	tlsCertificate, pool := platformAuthTestTlsCertificate(t)

	connected := make(chan struct{}, 16)
	closed := make(chan struct{}, 16)
	asked := make(chan struct{}, 16)
	var upgrades sync.Map
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == PlatformAuthPath {
			// no proof: the refusing client stops here
			select {
			case asked <- struct{}{}:
			default:
			}
			return
		}
		if _, again := upgrades.LoadOrStore("upgrade", true); again && !prove {
			t.Error("a second upgrade carried the credential")
		}
		if switchInDial {
			policy.SetMode(PlatformAuthModeEnforce)
		}
		header := http.Header{}
		if prove {
			header.Set(PlatformAuthProofHeader, front.proofHeader(t, protocol.PlatformServiceConnect, r.TLS))
		}
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, header)
		if err != nil {
			return
		}
		defer ws.Close()
		connected <- struct{}{}
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				closed <- struct{}{}
				return
			}
		}
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCertificate}}
	server.StartTLS()
	defer server.Close()
	address := server.Listener.Addr().String()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	strategySettings := DefaultClientStrategySettings()
	strategySettings.PlatformAuthPolicy = policy
	strategySettings.EnableResilient = false
	strategySettings.TlsConfig = &tls.Config{RootCAs: pool}
	strategySettings.DialContextSettings = &DialContextSettings{DialContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}}
	strategy := NewClientStrategy(ctx, strategySettings)
	defer strategy.Close()

	settings := DefaultPlatformTransportSettings()
	settings.EnableH1Plus = false
	settings.ReconnectTimeout = 5 * time.Millisecond
	transport := NewPlatformTransportWithTargetMode(ctx, strategy, NewRouteManager(ctx, "test-platform-auth"), "wss://"+platformAuthTestConnectHost, &ClientAuth{
		ByJwt:      "synthetic-test",
		InstanceId: NewId(),
		AppVersion: "1.0.0",
	}, TransportModeH1, settings)
	defer transport.Close()

	wait := func(c chan struct{}, what string) {
		t.Helper()
		select {
		case <-c:
		case <-time.After(15 * time.Second):
			t.Fatalf("timeout waiting for %s", what)
		}
	}
	wait(connected, "the first session")
	if !switchInDial {
		// the server has the session before the client does
		deadline := time.Now().Add(15 * time.Second)
		for !transport.IsConnected() {
			if time.Now().After(deadline) {
				t.Fatal("the transport never connected")
			}
			time.Sleep(time.Millisecond)
		}
		policy.SetMode(PlatformAuthModeEnforce)
	}
	if prove {
		select {
		case <-closed:
			t.Fatal("a verified session was dropped")
		case <-time.After(500 * time.Millisecond):
		}
		return
	}
	wait(closed, "the unverified session to close")
	wait(asked, "the checked reconnect")
}

func TestPlatformAuthLiveSwitchReconnectsAnUnverifiedSession(t *testing.T) {
	runPlatformAuthTestSession(t, false, false)
}

func TestPlatformAuthSwitchDuringADialReconnectsItsSession(t *testing.T) {
	runPlatformAuthTestSession(t, false, true)
}

func TestPlatformAuthLiveSwitchKeepsAVerifiedSession(t *testing.T) {
	runPlatformAuthTestSession(t, true, false)
}

// A redirect to plain http would send the token or the body unencrypted.
func TestPlatformAuthGuardedTransportRefusesAPlainHttpRedirect(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		policy := newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), nil)
		policy.SetMode(PlatformAuthModeEnforce)
		address, pool, requests := newPlatformAuthTestSwitchServer(t, true, "http://"+platformAuthTestApiHost+"/end")
		policy.hostServices = map[string]string{platformAuthTestApiHost: protocol.PlatformServiceApi}
		transport := &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool.CertPool},
			DialContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, address)
			},
		}
		defer transport.CloseIdleConnections()
		policy.GuardHttpTransport("https://"+platformAuthTestApiHost, transport)
		request, err := http.NewRequest(method, "https://"+platformAuthTestApiHost+"/start", strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer synthetic")
		response, err := (&http.Client{Transport: transport}).Do(request)
		if response != nil {
			response.Body.Close()
		}
		if !errors.Is(err, ErrPlatformAuthRefused) {
			t.Fatalf("%s: err = %v, want a refusal", method, err)
		}
		for _, line := range requests.lines {
			if strings.Contains(line, " /end ") {
				t.Fatalf("%s: the redirect was followed: %q", method, requests.lines)
			}
		}
	}
}
