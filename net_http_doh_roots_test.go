//go:build linux

package connect

// The roots a DoH server is verified against. The public resolvers chain to
// ordinary web authorities, so DoH trusts the system roots. The platform
// connection keeps its pinned roots, and a tls config set for DoH wins.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

const testDohSystemRootsChildEnv = "CONNECT_TEST_DOH_SYSTEM_ROOTS_CHILD"

// The system roots are read once per process, so the test runs in a child
// whose SSL_CERT_FILE holds the test authority alone.
func TestDohTrustsTheSystemRoots(t *testing.T) {
	if os.Getenv(testDohSystemRootsChildEnv) == "" {
		dir := t.TempDir()
		certDir := filepath.Join(dir, "certs")
		if err := os.Mkdir(certDir, 0o700); err != nil {
			t.Fatal(err)
		}
		command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v")
		command.Env = append(os.Environ(),
			testDohSystemRootsChildEnv+"=1",
			"SSL_CERT_FILE="+filepath.Join(dir, "roots.pem"),
			"SSL_CERT_DIR="+certDir,
		)
		if out, err := command.CombinedOutput(); err != nil {
			t.Fatalf("child: %v\n%s", err, out)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	server := newTestDohNameServer(t)
	rootsPem := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.caCert.Raw})
	if err := os.WriteFile(os.Getenv("SSL_CERT_FILE"), rootsPem, 0o600); err != nil {
		t.Fatal(err)
	}
	dohUrl := testShippedIpAddressedDohUrls(t)[0]

	settings := server.dohSettings(dohUrl)
	settings.DnsResolverSettings.TlsConfig = nil
	if addrs := testDohNameQuery(ctx, dohUrl, settings); len(addrs) == 0 {
		t.Errorf("%s: no answer from a server the system roots trust", dohUrl)
	}

	// a tls config set for DoH wins over the system roots
	explicit := server.dohSettings(dohUrl)
	explicit.DnsResolverSettings.TlsConfig = &tls.Config{RootCAs: x509.NewCertPool()}
	if addrs := testDohNameQuery(ctx, dohUrl, explicit); len(addrs) != 0 {
		t.Errorf("%s: answered %v under a tls config that trusts no authority", dohUrl, addrs)
	}

	// the platform connection does not follow: it stays on its pinned roots
	platform := DefaultConnectSettings().TlsConfig.Clone()
	platform.ServerName = "platform.example"
	conn, err := (&tls.Dialer{Config: platform}).DialContext(ctx, "tcp", server.listener.Addr().String())
	if err == nil {
		conn.Close()
		t.Fatal("the platform tls config accepted a server that only the system roots trust")
	}
	var unknownAuthority x509.UnknownAuthorityError
	if !errors.As(err, &unknownAuthority) {
		t.Fatalf("platform tls config: %v, want an unknown authority", err)
	}
}
