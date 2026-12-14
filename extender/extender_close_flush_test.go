package extender

import (
	"bytes"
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
	"testing"
	"time"

	quic "github.com/quic-go/quic-go"
)

func flushTestTlsConfig(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "flush-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		NextProtos:   []string{"flush-test"},
	}
}

// Bytes written before Close must reach the peer, followed by a clean end of
// stream. Close may abort a writer that is blocked, but it must not discard
// data that Write already accepted.
func TestExtenderStreamCloseDeliversAcceptedBytes(t *testing.T) {
	listener, err := quic.ListenAddr("127.0.0.1:0", flushTestTlsConfig(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	payload := make([]byte, 256*1024)
	for i := range payload {
		payload[i] = byte(i)
	}

	serverDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		conn, err := listener.Accept(ctx)
		if err != nil {
			serverDone <- err
			return
		}
		stream, err := conn.AcceptStream(ctx)
		if err != nil {
			serverDone <- err
			return
		}
		buf := make([]byte, 1)
		if _, err := io.ReadFull(stream, buf); err != nil {
			serverDone <- err
			return
		}
		c := &streamConn{stream: stream}
		if _, err := c.Write(payload); err != nil {
			serverDone <- err
			return
		}
		serverDone <- c.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	clientTls := &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"flush-test"}}
	conn, err := quic.DialAddr(ctx, listener.Addr().String(), clientTls, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseWithError(0, "")
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	_ = stream.SetReadDeadline(time.Now().Add(10 * time.Second))
	got, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("read after server Close: %v after %d of %d bytes", err, len(got), len(payload))
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("received %d bytes, want %d identical bytes", len(got), len(payload))
	}
	if err := <-serverDone; err != nil {
		t.Fatal(err)
	}
}
