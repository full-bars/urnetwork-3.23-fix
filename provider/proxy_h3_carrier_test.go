package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/urnetwork/connect"
)

func TestProxyH3CarriersUseProviderSlotAndRelay(t *testing.T) {
	for _, tc := range []struct {
		mode    connect.TransportMode
		setting string
		decoder connect.PacketTranslationMode
		name    string
	}{
		{connect.TransportModeH3, "all", "", "platform.example.test"},
		{connect.TransportModeH3Dns, "10", connect.PacketTranslationModeDecode53, "platform.example.test"},
		{connect.TransportModeH3DnsPump, "auto", connect.PacketTranslationModeDecode53RequireDnsPump, "pump.example.test"},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			withTempHome(t)
			resetH3AutoForTest(t)
			h3AutoMemoryLimit = func() int64 { return 4 << 30 }
			saved := globalControlState
			globalControlState = newControlState()
			t.Cleanup(func() { globalControlState = saved })
			globalControlState.set("h3", tc.setting)
			setting, err := parseH3Mode(tc.setting)
			if err != nil {
				t.Fatal(err)
			}
			h3AutoTarget.Store(1)

			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			// Neither virtual IP is assigned to an interface. Only the fake
			// SOCKS server maps them to the local DoH and QUIC endpoints.
			dohIP := net.IPv4(192, 0, 2, 53)
			quicIP := net.IPv4(192, 0, 2, 44)
			queried := make(chan string, 8)
			doh := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				name := r.URL.Query().Get("name")
				select {
				case queried <- name:
				default:
				}
				if name != tc.name || r.URL.Query().Get("type") != "A" {
					t.Errorf("unexpected DoH question %q %q", name, r.URL.Query().Get("type"))
					http.Error(w, "unexpected question", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/dns-json")
				fmt.Fprintf(w, `{"Status":0,"Answer":[{"name":%q,"type":1,"TTL":60,"data":%q}]}`, name, quicIP.String())
			}))
			defer doh.Close()
			relay := startFakeSocks5With(t, "", "", false, func(server *fakeSocks5) {
				server.udpAlias = quicIP
				server.connectTo = func(ip net.IP, port uint16) (net.Conn, error) {
					if !ip.Equal(dohIP) || port != 443 {
						t.Errorf("unexpected SOCKS CONNECT destination %s:%d", ip, port)
						return nil, errors.New("unmapped SOCKS destination")
					}
					return (&net.Dialer{}).DialContext(ctx, "tcp4", doh.Listener.Addr().String())
				}
			})
			proxySettings := proxySettingsFor(relay)
			proxySettings.Index = 1
			noteH3Candidates([]*connect.ProxySettings{proxySettings})

			slotSettings := testProxySlotUdpSettings()
			slotSettings.FirstProbeJitter = time.Hour
			slot := newProxySlotUdp(ctx, proxySettings, slotSettings, nil, nil)
			defer slot.close()
			const platform = "https://platform.example.test"
			settings := providerPlatformTransportSettings(proxySettings, false, platform, slot)
			if settings.H3PacketConnFactory == nil || settings.H3ProxyUDPAllowed == nil || settings.H3ProxyUDPAllowed() {
				t.Fatal("ranked slot should have its endpoint and start without a verified verdict")
			}
			for _, mode := range []connect.TransportMode{connect.TransportModeH3, connect.TransportModeH3Dns, connect.TransportModeH3DnsPump} {
				if settings.ModePreferences[mode] == 0 {
					t.Fatalf("%s omitted %s from the slot fallback set", setting, mode)
				}
			}
			parked := make(chan struct{}, 1)
			logRefusal := settings.H3ProxyRefused
			settings.H3ProxyRefused = func(reason string) {
				logRefusal(reason)
				if reason == "not_ok" {
					select {
					case parked <- struct{}{}:
					default:
					}
				}
			}

			const alpn = "proxy-h3-test"
			const tld = "carrier.example."
			udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer udp.Close()
			var quicSocket net.PacketConn = udp
			if tc.decoder != "" {
				translation := connect.DefaultPacketTranslationSettings()
				translation.DnsTlds = [][]byte{[]byte(tld)}
				quicSocket, err = connect.NewPacketTranslation(ctx, tc.decoder, udp, translation)
				if err != nil {
					t.Fatal(err)
				}
				defer quicSocket.Close()
			}
			listener, err := quic.Listen(quicSocket, &tls.Config{
				Certificates: doh.TLS.Certificates, NextProtos: []string{alpn},
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			port := udp.LocalAddr().(*net.UDPAddr).Port
			settings.IpFamily = 4
			settings.H3Port, settings.DnsPort = port, port
			settings.DnsPumpHost = "pump.example.test"
			settings.DnsTlds = [][]byte{[]byte(tld)}
			settings.QuicTlsConfig = &tls.Config{InsecureSkipVerify: true, NextProtos: []string{alpn}}

			strategySettings := connect.DefaultClientStrategySettings()
			strategySettings.ProxySettings = proxySettings
			avoidHostDNS := &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
				t.Error("host DNS was used for proxy H3")
				return nil, errors.New("unexpected host DNS")
			}}
			strategySettings.ConnectSettings.Resolver = avoidHostDNS
			strategySettings.DohSettings.ConnectSettings.Resolver = avoidHostDNS
			strategySettings.ConnectSettings.DialControl = func(_, address string, _ syscall.RawConn) error {
				if address != proxySettings.Address {
					t.Errorf("provider socket connected directly to %s", address)
					return errors.New("unexpected direct socket")
				}
				return nil
			}
			dohSettings := strategySettings.DohSettings
			dohSettings.IpVersion = 4
			dohSettings.DnsResolverSettings.RemoteDohServersIpv4 = []connect.DohServer{{
				Url:    "https://" + net.JoinHostPort(dohIP.String(), strconv.Itoa(443)) + "/dns-query",
				Format: connect.DohFormatJson,
			}}
			roots := x509.NewCertPool()
			roots.AddCert(doh.Certificate())
			dohSettings.DnsResolverSettings.TlsConfig = &tls.Config{RootCAs: roots, ServerName: "127.0.0.1"}

			strategy := connect.NewClientStrategy(ctx, strategySettings)
			defer strategy.Close()
			transport := connect.NewPlatformTransportWithTargetMode(ctx, strategy, connect.NewRouteManager(ctx, "proxy-h3-test"),
				platform, &connect.ClientAuth{ByJwt: "jwt", InstanceId: connect.NewId()}, tc.mode, settings)
			defer func() {
				closeCtx, closeCancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer closeCancel()
				if err := transport.CloseAndWait(closeCtx); err != nil {
					t.Errorf("transport shutdown: %v", err)
				}
			}()

			select {
			case <-parked:
			case <-ctx.Done():
				t.Fatal("transport did not wait for the UDP verdict")
			}
			if relay.accepts.Load() != 0 {
				t.Fatal("unproven slot attempted DoH or UDP")
			}
			slot.setEnabled(proxyUDPOK)
			session, err := listener.Accept(ctx)
			if err != nil {
				t.Fatalf("QUIC did not arrive through the SOCKS relay: %v", err)
			}
			defer session.CloseWithError(0, "test complete")
			stream, err := session.AcceptStream(ctx)
			if err != nil {
				t.Fatal(err)
			}
			framer := connect.NewFramer(connect.DefaultFramerSettings(1024))
			auth, err := framer.Read(stream)
			if err != nil {
				t.Fatal(err)
			}
			err = framer.Write(stream, auth)
			connect.MessagePoolReturn(auth)
			if err != nil {
				t.Fatal(err)
			}
			for {
				changed := transport.ConnectedNotify()
				if transport.IsConnected() {
					break
				}
				select {
				case <-changed:
				case <-ctx.Done():
					t.Fatal("QUIC authentication did not register the route")
				}
			}
			select {
			case name := <-queried:
				if name != tc.name {
					t.Fatalf("DoH queried %q, want %q", name, tc.name)
				}
			default:
				t.Fatal("no DoH query reached the fake proxy")
			}
			if got := session.RemoteAddr().(*net.UDPAddr).Port; got != relay.waitRelayPort(t) {
				t.Fatalf("QUIC arrived from port %d rather than the SOCKS relay", got)
			}
			if relay.connects.Load() != 1 || relay.relayedDatagrams.Load() == 0 {
				t.Fatalf("SOCKS CONNECTs=%d UDP datagrams=%d", relay.connects.Load(), relay.relayedDatagrams.Load())
			}
			slot.setEnabled(proxyUDPUnknown)
			select {
			case <-relay.associationEnded:
			case <-ctx.Done():
				t.Fatal("revoked verdict left its live SOCKS UDP association open")
			}
			if _, err := settings.H3PacketConnFactory(ctx); err == nil {
				t.Fatal("revoked slot handed out a fresh UDP endpoint")
			}
		})
	}
}
