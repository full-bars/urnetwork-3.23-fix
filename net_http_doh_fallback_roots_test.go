//go:build linux

package connect

import (
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

const testDohNoStoreChildEnv = "URNETWORK_TEST_DOH_NO_STORE_CHILD"

// The day testdata/doh_chains was recorded from the live resolvers. The chains
// are checked as of this day, so their expiry does not age the test.
var testDohChainTime = time.Date(2026, time.December, 24, 12, 0, 0, 0, time.UTC)

// Runs the calling test again in a process that sees no system certificate
// store. It reports whether this process is that child.
func testInNoStoreChild(t *testing.T) bool {
	t.Helper()
	if os.Getenv(testDohNoStoreChildEnv) != "" {
		return true
	}
	dir := t.TempDir()
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v")
	command.Env = append(os.Environ(),
		testDohNoStoreChildEnv+"=1",
		"SSL_CERT_FILE="+filepath.Join(dir, "absent.pem"),
		"SSL_CERT_DIR="+dir,
	)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	return false
}

func testDohClientRoots(settings *DohSettings) *x509.CertPool {
	return httpClientWithSettings(settings).Transport.(*http.Transport).TLSClientConfig.RootCAs
}

func testRecordedChain(t *testing.T, name string) (*x509.Certificate, *x509.CertPool, bool) {
	t.Helper()
	fileName := name
	if fileName == "dns10.quad9.net" {
		// Quad9's recorded cert chain carries DNS:dns10.quad9.net in its SAN.
		fileName = "dns.quad9.net"
	}
	data, err := os.ReadFile(filepath.Join("testdata", "doh_chains", fileName+".pem"))
	if err != nil {
		if os.IsNotExist(err) && name == "doh.dns.sb" {
			return nil, nil, false
		}
		t.Fatalf("%s: no recorded chain: %v", name, err)
	}
	var leaf *x509.Certificate
	intermediates := x509.NewCertPool()
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		if leaf == nil {
			leaf = certificate
		} else {
			intermediates.AddCert(certificate)
		}
	}
	if leaf == nil {
		t.Fatalf("%s: empty chain", name)
	}
	return leaf, intermediates, true
}

// On a host with no certificate store, the roots DoH uses verify every server
// shipped by default, the backups included. This is the check that fails if DoH
// is ever given roots that refuse the public resolvers.
func TestDohRootsVerifyTheShippedResolvers(t *testing.T) {
	if !testInNoStoreChild(t) {
		return
	}
	roots := testDohClientRoots(DefaultDohSettings())
	if roots == nil {
		t.Fatal("no certificate store, and DoH has no built-in roots")
	}
	resolver := DefaultDnsResolverSettings()
	servers := slices.Concat(resolver.RemoteDohServersIpv4, resolver.RemoteDohServersIpv6, resolver.BackupDohServersIpv4, resolver.BackupDohServersIpv6)
	if len(resolver.BackupDohServersIpv4) == 0 || len(resolver.BackupDohServersIpv6) == 0 {
		t.Fatal("no backup servers are shipped for both families")
	}
	for _, server := range servers {
		u, err := url.Parse(server.Url)
		if err != nil {
			t.Fatal(err)
		}
		name, ok := DohTlsServerName(u.Hostname())
		if !ok {
			t.Errorf("%s: no operator name", server.Url)
			continue
		}
		leaf, intermediates, recorded := testRecordedChain(t, name)
		if !recorded {
			continue
		}
		if _, err := leaf.Verify(x509.VerifyOptions{
			DNSName:       name,
			Roots:         roots,
			Intermediates: intermediates,
			CurrentTime:   testDohChainTime,
		}); err != nil {
			t.Errorf("%s: %v", server.Url, err)
		}
	}
	// the clients on them verify through the DoH verified-chain cache, under an
	// identity of the pool's own
	transport := httpClientWithSettings(DefaultDohSettings()).Transport.(*http.Transport)
	if _, ok := transport.TLSClientConfig.ClientSessionCache.(*dohTlsSessionStore); !ok {
		t.Error("the DoH verified-chain cache does not serve the built-in roots")
	}
	if identity, ok := processDohTlsVerifiedChainCache.rootPoolIdentity(roots); !ok || identity == dohTlsSystemRootPoolIdentity {
		t.Errorf("the built-in roots verify under identity %d (registered %t)", identity, ok)
	}
	// the built-in roots are DoH's own: the platform stays pinned
	if DefaultConnectSettings().TlsConfig.RootCAs.Equal(roots) {
		t.Error("the platform connection took the DoH roots")
	}
}

// A host with a certificate store uses the store.
func TestDohUsesTheStoreWhenThereIsOne(t *testing.T) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool.Equal(x509.NewCertPool()) {
		t.Skip("this host has no certificate store")
	}
	if roots := testDohClientRoots(DefaultDohSettings()); roots != nil {
		t.Fatal("DoH replaced the system roots on a host that has them")
	}
}
