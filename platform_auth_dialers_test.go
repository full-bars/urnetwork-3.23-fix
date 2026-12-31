package connect

// The check reads the tls exporter from the connection a platform dial
// returns (platformAuthConnExporter). A dialer that wraps its connection above
// tls would hide it: the outcome would count exporter_unavailable, and a
// refusing client would refuse a good server. This holds every tls dial of the
// strategy's normal and resilient dialers to an exporter equal to the server's.

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

func TestPlatformAuthEveryStrategyDialerExposesTheExporter(t *testing.T) {
	tlsCertificate, pool := platformAuthTestTlsCertificate(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	serverExporters := make(chan []byte, 1)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				server := tls.Server(conn, &tls.Config{
					Certificates: []tls.Certificate{tlsCertificate},
					NextProtos:   []string{"h2", "http/1.1"},
				})
				if err := server.HandshakeContext(t.Context()); err != nil {
					return
				}
				state := server.ConnectionState()
				exporter, err := state.ExportKeyingMaterial(protocol.PlatformAuthExporterLabel, nil, protocol.PlatformAuthExporterSize)
				if err != nil {
					return
				}
				serverExporters <- exporter
				// hold the connection until the client closes it
				server.Read(make([]byte, 1))
			}()
		}
	}()

	for _, fingerprint := range []string{TlsClientHelloFingerprintChrome, TlsClientHelloFingerprintGo} {
		settings := DefaultClientStrategySettings()
		settings.ExposeServerHostNames = true
		settings.ExposeServerIps = true
		settings.EnableNormal = true
		settings.EnableResilient = true
		settings.TlsClientHelloFingerprint = fingerprint
		settings.TlsConfig = &tls.Config{RootCAs: pool}
		settings.DialContextSettings = &DialContextSettings{
			DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
			},
		}

		ctx, cancel := context.WithCancel(t.Context())
		strategy := NewClientStrategy(ctx, settings)

		strategy.mutex.Lock()
		dialers := []*clientDialer{}
		for dialer := range strategy.dialers {
			if dialer.extenderConfig == nil && dialer.vlessConfig == nil {
				dialers = append(dialers, dialer)
			}
		}
		strategy.mutex.Unlock()
		if len(dialers) == 0 {
			t.Fatal("the strategy built no dialer")
		}

		chromeConnCount := 0
		for _, dialer := range dialers {
			dials := map[string]DialTlsContextFunction{
				"websocket": dialer.dialTlsContext,
				"api":       dialer.httpDialTlsContext,
			}
			for path, dial := range dials {
				name := fingerprint + "/" + dialer.description + "/" + path
				if dial == nil {
					t.Fatalf("%s: no dial", name)
				}
				conn, err := dial(ctx, "tcp", net.JoinHostPort(platformAuthTestApiHost, "443"))
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				exporter, err := platformAuthConnExporter(conn)
				if err != nil {
					t.Fatalf("%s (%T): %v", name, conn, err)
				}
				if string(exporter) != string(<-serverExporters) {
					t.Fatalf("%s (%T): the exporter differs from the server's", name, conn)
				}
				if _, ok := conn.(*chromeTlsConn); ok {
					chromeConnCount += 1
				}
				conn.Close()
			}
		}
		// the uTLS connection is the one with its own exporter path
		if fingerprint == TlsClientHelloFingerprintChrome && chromeConnCount == 0 {
			t.Fatal("no dial presented the Chrome hello")
		}
		cancel()
	}
}

// An extender or vless dialer has one tls dial for both paths. A refusing
// client checks its api connections too, before the request leaves.
func TestPlatformAuthRefusesBeforeTheCredentialOnASingleDial(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	front := newPlatformAuthTestFront(t, root, platformAuthTestNow.Add(-1*time.Hour), platformAuthTestNow.Add(71*time.Hour))
	// a relay: the proof is over another connection's exporter
	front.otherExporter = make([]byte, protocol.PlatformAuthExporterSize)
	policySettings := DefaultPlatformAuthSettings()
	policySettings.RefuseFromRelease = "2026.12.9"
	policy := newPlatformAuthTestPolicy(t, root, policySettings)
	address, pool, lines := newPlatformAuthTestPreRequestServer(t, front)

	settings := DefaultClientStrategySettings()
	settings.PlatformAuthPolicy = policy
	dialer := &clientDialer{
		settings: settings,
		dialTlsContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
			return (&tls.Dialer{Config: &tls.Config{RootCAs: pool, ServerName: platformAuthTestApiHost}}).DialContext(ctx, network, address)
		},
	}
	client := dialer.HttpClient()
	defer client.CloseIdleConnections()

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+platformAuthTestApiHost+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer synthetic-test")
	response, err := client.Do(request)
	if response != nil {
		response.Body.Close()
	}
	if !errors.Is(err, ErrPlatformAuthRefused) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if got := lines(); len(got) != 1 || got[0] != "GET "+PlatformAuthPath+" " {
		t.Fatalf("a refused connection carried %v", got)
	}
}
