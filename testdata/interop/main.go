package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/quic-go/quic-go/http3"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/extender"
)

const (
	interopSecret     = "interop-secret-1214"
	interopServerName = "front.example"
	interopDestHost   = "dest.example"
)

func main() {
	mode := flag.String("mode", "", "server or client")
	carrier := flag.String("carrier", "quic", "quic or dns")
	scenario := flag.String("scenario", "echo", "echo, slow, 429-seconds, 429-date, refuse-secret, early-refuse")
	port := flag.Int("port", 0, "extender udp port (client mode)")
	payloadText := flag.String("payload", "cross-version-extender-tunnel-ok", "payload to echo")
	flag.Parse()

	switch *mode {
	case "server":
		if err := runServer(*carrier, *scenario); err != nil {
			fmt.Fprintf(os.Stderr, "server error: %v\n", err)
			os.Exit(1)
		}
	case "client":
		if err := runClient(*carrier, *scenario, *port, *payloadText); err != nil {
			fmt.Fprintf(os.Stderr, "client error: %v\n", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown mode %q\n", *mode)
		os.Exit(2)
	}
}

func makeSelfSignedTLS() (*tls.Config, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: interopServerName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{interopServerName},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  priv,
		}},
		NextProtos: []string{http3.NextProtoH3},
	}, nil
}

func runCustomH3Server(scenario string) error {
	tlsCfg, err := makeSelfSignedTLS()
	if err != nil {
		return err
	}
	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		return err
	}
	defer udpConn.Close()
	port := udpConn.LocalAddr().(*net.UDPAddr).Port

	srv := &http3.Server{
		TLSConfig: tlsCfg,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch scenario {
			case "429-seconds":
				if r.ContentLength > 0 {
					_, _ = io.CopyN(io.Discard, r.Body, r.ContentLength)
				}
				w.Header().Set("Retry-After", "45")
				w.WriteHeader(http.StatusTooManyRequests)
			case "429-date":
				if r.ContentLength > 0 {
					_, _ = io.CopyN(io.Discard, r.Body, r.ContentLength)
				}
				w.Header().Set("Retry-After", time.Now().UTC().Add(60*time.Second).Format(http.TimeFormat))
				w.WriteHeader(http.StatusTooManyRequests)
			case "early-refuse":
				// Refuse immediately without draining the request body.
				w.WriteHeader(http.StatusForbidden)
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		}),
	}
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(udpConn)
	}()

	fmt.Printf("READY %d\n", port)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-sigCh:
		_ = srv.Close()
		<-done
		return nil
	case err := <-done:
		return err
	}
}

func runServer(carrier, scenario string) error {
	switch scenario {
	case "429-seconds", "429-date", "early-refuse":
		return runCustomH3Server(scenario)
	}

	echoLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen echo: %w", err)
	}
	defer echoLn.Close()
	echoAddr := echoLn.Addr().String()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	udpPC, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen udp: %w", err)
	}
	defer udpPC.Close()
	udpPort := udpPC.LocalAddr().(*net.UDPAddr).Port

	mode := connect.ExtenderConnectModeQuic
	if carrier == "dns" {
		mode = connect.ExtenderConnectModeDns
	}

	settings := extender.DefaultExtenderSettings()
	settings.HeaderTimeout = 5 * time.Second
	settings.AdmissionActionsPerSubnetPerMinute = 0
	settings.ListenPacket = func(network, address string) (net.PacketConn, error) {
		if address != fmt.Sprintf(":%d", udpPort) {
			return nil, fmt.Errorf("unexpected listen packet %s %s", network, address)
		}
		return udpPC, nil
	}
	settings.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if scenario == "slow" {
			select {
			case <-time.After(300 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp4", echoAddr)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ports := map[int][]connect.ExtenderConnectMode{
		udpPort: {mode},
	}
	srv := extender.NewExtenderServer(
		ctx,
		[]string{interopSecret},
		[]string{interopDestHost},
		ports,
		&net.Dialer{},
		settings,
	)
	done := make(chan error, 1)
	go func() {
		done <- srv.ListenAndServe()
	}()

	fmt.Printf("READY %d\n", udpPort)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-sigCh:
		cancel()
		srv.Close()
		<-done
		return nil
	case err := <-done:
		return err
	}
}

func runClient(carrier, scenario string, port int, payloadText string) error {
	mode := connect.ExtenderConnectModeQuic
	if carrier == "dns" {
		mode = connect.ExtenderConnectModeDns
	}
	secret := interopSecret
	if scenario == "refuse-secret" {
		secret = "wrong-secret"
	}

	cfg := &connect.ExtenderConfig{
		Profile: connect.ExtenderProfile{
			ConnectMode: mode,
			Port:        port,
			ServerName:  interopServerName,
		},
		Ip:     netip.MustParseAddr("127.0.0.1"),
		Secret: secret,
	}
	settings := connect.DefaultConnectSettings()
	settings.ConnectTimeout = 10 * time.Second

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := connect.DialExtender(ctx, settings, cfg, &connect.ExtenderDial{
		DestinationHost: interopDestHost,
		DestinationPort: 443,
	})

	switch scenario {
	case "429-seconds":
		if conn != nil {
			conn.Close()
		}
		var lim *connect.ExtenderLimitedError
		if !errors.As(err, &lim) {
			return fmt.Errorf("expected ExtenderLimitedError for 429-seconds, got %v", err)
		}
		if lim.RetryAfter < 35*time.Second || lim.RetryAfter > 55*time.Second {
			return fmt.Errorf("unexpected RetryAfter for 429-seconds: %v", lim.RetryAfter)
		}
		fmt.Printf("OK 429-seconds RetryAfter=%v\n", lim.RetryAfter)
		return nil

	case "429-date":
		if conn != nil {
			conn.Close()
		}
		var lim *connect.ExtenderLimitedError
		if !errors.As(err, &lim) {
			return fmt.Errorf("expected ExtenderLimitedError for 429-date, got %v", err)
		}
		if lim.RetryAfter < 40*time.Second || lim.RetryAfter > 80*time.Second {
			return fmt.Errorf("unexpected RetryAfter for 429-date: %v", lim.RetryAfter)
		}
		fmt.Printf("OK 429-date RetryAfter=%v\n", lim.RetryAfter)
		return nil

	case "refuse-secret", "early-refuse":
		if conn != nil {
			conn.Close()
		}
		var ref *connect.ExtenderRefusedError
		if !errors.As(err, &ref) {
			return fmt.Errorf("expected ExtenderRefusedError for %s, got %v", scenario, err)
		}
		if ref.StatusCode != http.StatusForbidden {
			return fmt.Errorf("expected 403 for %s, got %d", scenario, ref.StatusCode)
		}
		fmt.Printf("OK %s status=%d\n", scenario, ref.StatusCode)
		return nil
	}

	if err != nil {
		return fmt.Errorf("DialExtender: %w", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}

	payload := []byte(payloadText)
	if _, err := conn.Write(payload); err != nil {
		return fmt.Errorf("write payload: %w", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		return fmt.Errorf("read echoed payload: %w", err)
	}
	if !bytes.Equal(got, payload) {
		return fmt.Errorf("echo mismatch: got %q want %q", got, payload)
	}
	fmt.Printf("OK [%s/%s] echoed %d bytes: %s\n", carrier, scenario, len(got), string(got))
	return nil
}
