package connect

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

type testTlsIssuer struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTestTlsIssuer(t *testing.T, name string) *testTlsIssuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testTlsIssuer{cert: cert, key: key}
}

func (self *testTlsIssuer) leaf(t *testing.T, host string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, self.cert, &key.PublicKey, self.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

type testReplayConn struct {
	net.Conn
	reader io.Reader
}

func (self *testReplayConn) Read(p []byte) (int, error) { return self.reader.Read(p) }

// A server that answers a hello carrying the trust anchors extension with a
// chain from an issuer the client does not trust, as a server that acts on the
// extension and picks an alternate chain would, and any other hello with a
// chain the client trusts. The first dial fails its certificate check through
// the real uTLS verification and the retry without the extension succeeds.
func TestDialRetriesWithoutTrustAnchorsAgainstARealCertificateFailure(t *testing.T) {
	const host = "example.com"
	trusted := newTestTlsIssuer(t, "trusted")
	untrusted := newTestTlsIssuer(t, "untrusted")
	trustedLeaf := trusted.leaf(t, host)
	untrustedLeaf := untrusted.leaf(t, host)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	var withExtension, withoutExtension atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(10 * time.Second))
				header := make([]byte, 5)
				if _, err := io.ReadFull(conn, header); err != nil {
					return
				}
				body := make([]byte, int(header[3])<<8|int(header[4]))
				if _, err := io.ReadFull(conn, body); err != nil {
					return
				}
				certificate := trustedLeaf
				// extension type 0xca34 followed by its 186 byte payload length
				if bytes.Contains(body, []byte{0xca, 0x34, 0x00, 0xba}) {
					withExtension.Add(1)
					certificate = untrustedLeaf
				} else {
					withoutExtension.Add(1)
				}
				replay := &testReplayConn{Conn: conn, reader: io.MultiReader(bytes.NewReader(append(header, body...)), conn)}
				server := tls.Server(replay, &tls.Config{Certificates: []tls.Certificate{certificate}})
				if err := server.Handshake(); err == nil {
					server.Close()
				}
			}(conn)
		}
	}()

	pool := x509.NewCertPool()
	pool.AddCert(trusted.cert)
	config := newClientTlsConfig(&tls.Config{RootCAs: pool}, clientHttpNextProtos).Clone()
	config.ServerName = host
	handshaker := newClientTlsHandshaker(TlsClientHelloFingerprintChrome)
	if !handshaker.chrome(config) {
		t.Fatal("the Chrome hello does not apply to the test configuration")
	}

	var attempts atomic.Int32
	dial := func(ctx context.Context) (net.Conn, error) {
		attempts.Add(1)
		conn, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			return nil, err
		}
		return handshaker.handshake(ctx, conn, config)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := dialRetryingWithoutTrustAnchors(ctx, dial)
	if err != nil {
		t.Fatalf("the dial failed after the retry: %v", err)
	}
	conn.Close()
	if attempts.Load() != 2 || withExtension.Load() != 1 || withoutExtension.Load() != 1 {
		t.Fatalf("attempts=%d withExtension=%d withoutExtension=%d, want 2 1 1", attempts.Load(), withExtension.Load(), withoutExtension.Load())
	}

	// a server that fails the check whatever the hello is retried once and
	// then returns the certificate error
	attempts.Store(0)
	pool2 := x509.NewCertPool()
	pool2.AddCert(untrusted.cert)
	badConfig := config.Clone()
	badConfig.RootCAs = x509.NewCertPool()
	_, err = dialRetryingWithoutTrustAnchors(ctx, func(ctx context.Context) (net.Conn, error) {
		attempts.Add(1)
		conn, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			return nil, err
		}
		return handshaker.handshake(ctx, conn, badConfig)
	})
	var verifyErr *tls.CertificateVerificationError
	if !errors.As(err, &verifyErr) || attempts.Load() != 2 {
		t.Fatalf("a chain nobody trusts: attempts=%d err=%v, want 2 attempts and a certificate error", attempts.Load(), err)
	}
}
