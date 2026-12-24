package connect

// Plain HTTP and redirects of the api clients. A fake SOCKS5 server records
// the local address of every socket it opens, so a request that reaches a
// server from any other address was dialed past the proxy.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testPlainSocks struct {
	address string

	mutex    sync.Mutex
	upstream map[string]bool
}

func newTestPlainSocks(t *testing.T) *testPlainSocks {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	socks := &testPlainSocks{address: listener.Addr().String(), upstream: map[string]bool{}}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go socks.serve(conn)
		}
	}()
	return socks
}

func (self *testPlainSocks) serve(conn net.Conn) {
	defer conn.Close()
	b := make([]byte, 262)
	read := func(n int) bool {
		_, err := io.ReadFull(conn, b[:n])
		return err == nil
	}
	if !read(2) || !read(int(b[1])) {
		return
	}
	conn.Write([]byte{5, 0})
	if !read(4) {
		return
	}
	var host string
	switch b[3] {
	case 1:
		if !read(4) {
			return
		}
		host = net.IP(b[:4]).String()
	case 3:
		if !read(1) || !read(int(b[0])) {
			return
		}
		host = string(b[:int(b[0])])
	default:
		return
	}
	if !read(2) {
		return
	}
	port := int(binary.BigEndian.Uint16(b[:2]))
	upstream, err := net.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return
	}
	defer upstream.Close()
	self.mutex.Lock()
	self.upstream[upstream.LocalAddr().String()] = true
	self.mutex.Unlock()
	conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	go io.Copy(upstream, conn)
	io.Copy(conn, upstream)
}

func (self *testPlainSocks) opened(address string) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.upstream[address]
}

// The plain server counts every request, and those that did not come from the
// proxy.
type testPlainServer struct {
	*httptest.Server
	hits   atomic.Int64
	direct atomic.Int64
}

func newTestPlainServer(t *testing.T, socks *testPlainSocks) *testPlainServer {
	t.Helper()
	plain := &testPlainServer{}
	plain.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plain.hits.Add(1)
		if !socks.opened(r.RemoteAddr) {
			plain.direct.Add(1)
		}
		w.Write([]byte("{}"))
	}))
	t.Cleanup(plain.Close)
	return plain
}

func (self *testPlainServer) requireNotReached(t *testing.T) {
	t.Helper()
	if hits, direct := self.hits.Load(), self.direct.Load(); hits != 0 {
		t.Fatalf("the plain server was reached %d times, %d of them past the proxy", hits, direct)
	}
}

func newTestRedirectServer(t *testing.T, target string) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusFound)
	}))
	t.Cleanup(server.Close)
	return server
}

func testPlainDialSettings(socks *testPlainSocks, servers ...*httptest.Server) *ClientStrategySettings {
	settings := DefaultClientStrategySettings()
	settings.EnableResilient = false
	if len(servers) != 0 {
		roots := x509.NewCertPool()
		for _, server := range servers {
			roots.AddCert(server.Certificate())
		}
		settings.ConnectSettings.TlsConfig = &tls.Config{RootCAs: roots}
	}
	if socks != nil {
		settings.ConnectSettings.ProxySettings = &ProxySettings{Network: "tcp", Address: socks.address}
	}
	return settings
}

// Stands in for the tls path of an extender or vless route: it reaches the
// https fixture without the plain dial under test.
func testPlainTlsDial(settings *ClientStrategySettings) DialTlsContextFunction {
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		return (&tls.Dialer{Config: settings.ConnectSettings.TlsConfig}).DialContext(ctx, network, address)
	}
}

func testTunneledDialers(settings *ClientStrategySettings) map[string]*clientDialer {
	extenderConfig := &ExtenderConfig{Ip: netip.MustParseAddr("192.0.2.10")}
	return map[string]*clientDialer{
		"extender": {
			extenderConfig: extenderConfig,
			dialTlsContext: testPlainTlsDial(settings),
			settings:       settings,
		},
		"vless": {
			vlessConfig:    &VlessConfig{},
			dialTlsContext: testPlainTlsDial(settings),
			settings:       settings,
		},
	}
}

func testPlainGet(t *testing.T, client *http.Client, url string) (*http.Response, error) {
	t.Helper()
	t.Cleanup(client.CloseIdleConnections)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer test")
	response, err := client.Do(request)
	if err == nil {
		t.Cleanup(func() { response.Body.Close() })
	}
	return response, err
}

func TestPlainHttpOfANormalDialerUsesTheProxy(t *testing.T) {
	socks := newTestPlainSocks(t)
	plain := newTestPlainServer(t, socks)
	strategy := NewClientStrategy(t.Context(), testPlainDialSettings(socks))
	t.Cleanup(strategy.Close)

	if _, err := HttpGetWithStrategyRaw(t.Context(), strategy, plain.URL, "test"); err != nil {
		t.Fatal(err)
	}
	if plain.hits.Load() == 0 || plain.direct.Load() != 0 {
		t.Fatalf("hits = %d, past the proxy = %d", plain.hits.Load(), plain.direct.Load())
	}
}

func TestHttpsToHttpRedirectIsRefused(t *testing.T) {
	socks := newTestPlainSocks(t)
	plain := newTestPlainServer(t, socks)
	secure := newTestRedirectServer(t, plain.URL)
	settings := testPlainDialSettings(socks, secure)

	t.Run("strategy get", func(t *testing.T) {
		strategy := NewClientStrategy(t.Context(), settings)
		t.Cleanup(strategy.Close)
		if _, err := HttpGetWithStrategyRaw(t.Context(), strategy, secure.URL, "test"); err == nil {
			t.Error("the redirect was followed")
		}
		plain.requireNotReached(t)
	})
	t.Run("strategy post", func(t *testing.T) {
		strategy := NewClientStrategy(t.Context(), settings)
		t.Cleanup(strategy.Close)
		if _, err := HttpPostWithStrategyRaw(t.Context(), strategy, secure.URL, []byte("{}"), "test"); err == nil {
			t.Error("the redirect was followed")
		}
		plain.requireNotReached(t)
	})
	t.Run("connect probe", func(t *testing.T) {
		dialer := &clientDialer{dialTlsContext: testPlainTlsDial(settings), settings: settings}
		if _, _, err := connectProbe(t.Context(), dialer, secure.URL); err != nil {
			t.Fatal(err)
		}
		plain.requireNotReached(t)
	})
	for name, dialer := range testTunneledDialers(settings) {
		t.Run(name, func(t *testing.T) {
			response, err := testPlainGet(t, dialer.HttpClient(), secure.URL)
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusFound {
				t.Errorf("status = %d, expected the redirect itself", response.StatusCode)
			}
			plain.requireNotReached(t)
		})
	}
	t.Run("extender http client", func(t *testing.T) {
		client := NewExtenderHttpClient(&settings.ConnectSettings, &ExtenderConfig{Ip: netip.MustParseAddr("192.0.2.10")})
		client.Transport.(*http.Transport).DialTLSContext = testPlainTlsDial(settings)
		response, err := testPlainGet(t, client, secure.URL)
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusFound {
			t.Errorf("status = %d, expected the redirect itself", response.StatusCode)
		}
		plain.requireNotReached(t)
	})
}

// A redirect that stays on https is still followed, and the chain stays bounded.
func TestHttpsRedirectIsStillFollowed(t *testing.T) {
	final := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/loop" {
			http.Redirect(w, r, "/loop", http.StatusFound)
			return
		}
		w.Write([]byte("final"))
	}))
	t.Cleanup(final.Close)
	secure := newTestRedirectServer(t, final.URL)
	settings := testPlainDialSettings(nil, secure, final)
	dialer := &clientDialer{dialTlsContext: testPlainTlsDial(settings), settings: settings}

	response, err := testPlainGet(t, dialer.HttpClient(), secure.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "final" {
		t.Fatalf("body = %q, err = %v", body, err)
	}
	if _, err := testPlainGet(t, dialer.HttpClient(), final.URL+"/loop"); err == nil {
		t.Fatal("a redirect loop was not stopped")
	}
}

func TestTunneledDialersRefusePlainHttp(t *testing.T) {
	for _, proxied := range []bool{true, false} {
		socks := newTestPlainSocks(t)
		plain := newTestPlainServer(t, socks)
		var settings *ClientStrategySettings
		if proxied {
			settings = testPlainDialSettings(socks)
		} else {
			settings = testPlainDialSettings(nil)
		}
		for name, dialer := range testTunneledDialers(settings) {
			t.Run(name+" proxied="+strconv.FormatBool(proxied), func(t *testing.T) {
				if _, err := testPlainGet(t, dialer.HttpClient(), plain.URL); err == nil {
					t.Error("plain http was not refused")
				}
				wsUrl := "ws://" + plain.Listener.Addr().String()
				conn, _, err := dialer.WsDialer(settings).DialContext(t.Context(), wsUrl, nil)
				if err == nil {
					conn.Close()
				}
				plain.requireNotReached(t)
			})
		}
		t.Run("extender http client proxied="+strconv.FormatBool(proxied), func(t *testing.T) {
			client := NewExtenderHttpClient(&settings.ConnectSettings, &ExtenderConfig{Ip: netip.MustParseAddr("192.0.2.10")})
			if _, err := testPlainGet(t, client, plain.URL); err == nil {
				t.Error("plain http was not refused")
			}
			plain.requireNotReached(t)
		})
	}
}

// A plain websocket of a normal dialer goes through a supplied dialer too, not
// only through a SOCKS proxy.
func TestPlainWebsocketOfANormalDialerUsesTheSuppliedDialer(t *testing.T) {
	socks := newTestPlainSocks(t)
	plain := newTestPlainServer(t, socks)
	settings := testPlainDialSettings(nil)
	var supplied atomic.Int64
	settings.ConnectSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			supplied.Add(1)
			return nil, net.ErrClosed
		},
	}
	dialer := &clientDialer{dialTlsContext: testPlainTlsDial(settings), settings: settings}

	conn, _, err := dialer.WsDialer(settings).DialContext(t.Context(), "ws://"+plain.Listener.Addr().String(), nil)
	if err == nil {
		conn.Close()
	}
	if supplied.Load() == 0 {
		t.Error("the supplied dialer was not used")
	}
	plain.requireNotReached(t)
}

// A proxy that cannot be reached fails the request. Nothing is dialed directly.
func TestPlainHttpFailsWhenTheProxyIsDown(t *testing.T) {
	socks := newTestPlainSocks(t)
	plain := newTestPlainServer(t, socks)
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := closed.Addr().String()
	closed.Close()
	settings := testPlainDialSettings(socks)
	settings.ConnectSettings.ProxySettings.Address = address
	dialer := &clientDialer{dialTlsContext: testPlainTlsDial(settings), settings: settings}

	if _, err := testPlainGet(t, dialer.HttpClient(), plain.URL); err == nil {
		t.Error("the request succeeded with no proxy")
	}
	conn, _, err := dialer.WsDialer(settings).DialContext(t.Context(), "ws://"+plain.Listener.Addr().String(), nil)
	if err == nil {
		conn.Close()
	}
	plain.requireNotReached(t)
}

// A local refusal of a plain dial says nothing about the extender: the request
// never left this host, so it must not hold or remove a healthy one.
func TestClientDialerPlainHttpRefusalIsNoVerdict(t *testing.T) {
	for _, failure := range []error{
		errPlainHttpRefused,
		fmt.Errorf("synthetic refusal: %w", errPlainHttpRefused),
		errors.Join(errPlainHttpRefused, errExtenderMemoryBudget),
	} {
		dialer := &clientDialer{extenderConfig: &ExtenderConfig{}}
		dialer.Update(t.Context(), failure, time.Millisecond)
		if dialer.errorCount != 0 || !dialer.lastErrorTime.IsZero() || dialer.successCount != 0 {
			t.Fatal("local plain http refusal counted as an extender outcome")
		}
	}
	hard := errors.New("synthetic physical dial failure")
	dialer := &clientDialer{extenderConfig: &ExtenderConfig{}}
	dialer.Update(t.Context(), errors.Join(errPlainHttpRefused, hard), time.Millisecond)
	if dialer.errorCount != 1 || dialer.lastErrorTime.IsZero() || dialer.successCount != 0 {
		t.Fatal("a joined hard failure was hidden by a local plain http refusal")
	}
}
