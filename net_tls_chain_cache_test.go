package connect

// The verified-chain cache (net_tls_chain_cache.go) on its own, and the
// synthetic pki the DoH dial tests use (net_http_doh_tls_test.go): a P-384 root
// and intermediate and a P-256 leaf. The clocks are explicit: the dial's clock
// is an argument, and the cache's clock is its settings' Now.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"slices"
	"sync"
	"testing"
	"time"
)

// The synthetic names the chain test servers are certified for.
const (
	testTlsChainServerName      = "api.chain-cache.example"
	testTlsChainOtherServerName = "other.chain-cache.example"
)

// A clock a test sets.
type testTlsChainClock struct {
	stateLock sync.Mutex
	time      time.Time
}

func newTestTlsChainClock(now time.Time) *testTlsChainClock {
	return &testTlsChainClock{
		time: now,
	}
}

func (self *testTlsChainClock) now() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.time
}

func (self *testTlsChainClock) set(now time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.time = now
}

// A synthetic pki: a P-384 root, a P-384 intermediate it signs, and leaves the
// intermediate signs. With a cross root, the intermediate is signed by a
// P-384 root that the pool root cross-signs, as Let's Encrypt's Root YE is
// cross-signed by ISRG Root X2, and the server presents the cross-signed root
// after the intermediate.
type testTlsChainPki struct {
	rootPool        *x509.CertPool
	root            *x509.Certificate
	intermediate    *x509.Certificate
	intermediateKey *ecdsa.PrivateKey
	// presented after the intermediate; nil without a cross root
	crossRoot *x509.Certificate
}

var testTlsChainSerialNumber = struct {
	stateLock sync.Mutex
	value     int64
}{}

func nextTestTlsChainSerialNumber() *big.Int {
	testTlsChainSerialNumber.stateLock.Lock()
	defer testTlsChainSerialNumber.stateLock.Unlock()
	testTlsChainSerialNumber.value += 1
	return big.NewInt(testTlsChainSerialNumber.value)
}

func newTestTlsChainKey(t testing.TB, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func newTestTlsChainCertificate(t testing.TB, template *x509.Certificate, parent *x509.Certificate, publicKey any, signer *ecdsa.PrivateKey) *x509.Certificate {
	t.Helper()
	template.SerialNumber = nextTestTlsChainSerialNumber()
	if parent == nil {
		parent = template
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, publicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return certificate
}

func newTestTlsChainCaTemplate(name string, notBefore time.Time, notAfter time.Time) *x509.Certificate {
	return &x509.Certificate{
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
}

// A pki valid around now: the root for ten years either side, the
// intermediate for one.
func newTestTlsChainPki(t testing.TB, now time.Time, crossRoot bool) *testTlsChainPki {
	t.Helper()
	return newTestTlsChainPkiWithIntermediateWindow(t, now, now.Add(-365*24*time.Hour), now.Add(365*24*time.Hour), crossRoot)
}

func newTestTlsChainPkiWithIntermediateWindow(t testing.TB, now time.Time, intermediateNotBefore time.Time, intermediateNotAfter time.Time, crossRoot bool) *testTlsChainPki {
	t.Helper()
	rootKey := newTestTlsChainKey(t, elliptic.P384())
	root := newTestTlsChainCertificate(t, newTestTlsChainCaTemplate("chain cache test root", now.Add(-10*365*24*time.Hour), now.Add(10*365*24*time.Hour)), nil, &rootKey.PublicKey, rootKey)
	pki := &testTlsChainPki{
		rootPool: x509.NewCertPool(),
		root:     root,
	}
	pki.rootPool.AddCert(root)

	issuer := root
	issuerKey := rootKey
	if crossRoot {
		crossRootKey := newTestTlsChainKey(t, elliptic.P384())
		pki.crossRoot = newTestTlsChainCertificate(t, newTestTlsChainCaTemplate("chain cache test cross root", now.Add(-5*365*24*time.Hour), now.Add(5*365*24*time.Hour)), root, &crossRootKey.PublicKey, rootKey)
		issuer = pki.crossRoot
		issuerKey = crossRootKey
	}
	pki.intermediateKey = newTestTlsChainKey(t, elliptic.P384())
	pki.intermediate = newTestTlsChainCertificate(t, newTestTlsChainCaTemplate("chain cache test intermediate", intermediateNotBefore, intermediateNotAfter), issuer, &pki.intermediateKey.PublicKey, issuerKey)
	return pki
}

// A leaf for serverName valid from notBefore to notAfter, with the chain the
// server presents and the leaf's key.
func (self *testTlsChainPki) newLeaf(t testing.TB, serverName string, notBefore time.Time, notAfter time.Time) tls.Certificate {
	t.Helper()
	leafKey := newTestTlsChainKey(t, elliptic.P256())
	leaf := newTestTlsChainCertificate(t, &x509.Certificate{
		Subject:     pkix.Name{CommonName: serverName},
		DNSNames:    []string{serverName},
		NotBefore:   notBefore,
		NotAfter:    notAfter,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, self.intermediate, &leafKey.PublicKey, self.intermediateKey)
	chain := [][]byte{leaf.Raw, self.intermediate.Raw}
	if self.crossRoot != nil {
		chain = append(chain, self.crossRoot.Raw)
	}
	return tls.Certificate{
		Certificate: chain,
		PrivateKey:  leafKey,
		Leaf:        leaf,
	}
}

// The same chain bytes held with another key: an impostor that copied the
// genuine chain but not its private key.
func testTlsChainImpostor(t testing.TB, genuine tls.Certificate) tls.Certificate {
	t.Helper()
	return tls.Certificate{
		Certificate: genuine.Certificate,
		PrivateKey:  newTestTlsChainKey(t, elliptic.P256()),
		Leaf:        genuine.Leaf,
	}
}

func newTestTlsChainCache(clock *testTlsChainClock, rootPools ...*x509.CertPool) *tlsVerifiedChainCache {
	settings := defaultTlsVerifiedChainCacheSettings()
	settings.Now = clock.now
	cache := newTlsVerifiedChainCache(settings)
	for _, rootPool := range rootPools {
		cache.addRootPool(rootPool)
	}
	return cache
}

func assertTestTlsChainStats(t *testing.T, description string, cache *tlsVerifiedChainCache, want TlsVerifiedChainCacheStats) {
	t.Helper()
	if stats := cache.stats(); stats != want {
		t.Fatalf("%s: stats = %+v, want %+v", description, stats, want)
	}
}

// Drops a registration, for a test that registered a pool with the process
// cache.
func (self *tlsVerifiedChainCache) testingRemoveRootPool(rootPool *x509.CertPool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.rootPoolIdentities, rootPool)
	self.rootPools = slices.DeleteFunc(self.rootPools, func(registered *x509.CertPool) bool {
		return registered == rootPool
	})
}

// The cache holds at most its entry bound, dropping the least recently used,
// and a verification answers only for its maximum age on the cache's clock.
func TestTlsChainCacheIsBoundedAndAged(t *testing.T) {
	now := time.Now()
	clock := newTestTlsChainClock(now)
	pki := newTestTlsChainPki(t, now, false)
	settings := defaultTlsVerifiedChainCacheSettings()
	settings.Now = clock.now
	settings.MaxEntryCount = 2
	settings.MaxEntryAge = time.Hour
	cache := newTlsVerifiedChainCache(settings)
	cache.addRootPool(pki.rootPool)
	identity, _ := cache.rootPoolIdentity(pki.rootPool)

	certificates := []tls.Certificate{}
	keys := []tlsVerifiedChainKey{}
	for range 3 {
		certificate := pki.newLeaf(t, testTlsChainServerName, now.Add(-time.Hour), now.Add(time.Hour))
		certificates = append(certificates, certificate)
		keys = append(keys, newTlsVerifiedChainKey(identity, testTlsChainServerName, []*x509.Certificate{certificate.Leaf, pki.intermediate}))
	}
	chainsOf := func(certificate tls.Certificate) [][]*x509.Certificate {
		return [][]*x509.Certificate{{certificate.Leaf, pki.intermediate, pki.root}}
	}
	cache.store(keys[0], chainsOf(certificates[0]))
	cache.store(keys[1], chainsOf(certificates[1]))
	// the first is used, so the second is the least recently used
	if _, ok := cache.chains(keys[0], now); !ok {
		t.Fatal("the first entry does not answer")
	}
	cache.store(keys[2], chainsOf(certificates[2]))
	if _, ok := cache.chains(keys[1], now); ok {
		t.Fatal("the least recently used entry was kept past the bound")
	}
	for _, i := range []int{0, 2} {
		if _, ok := cache.chains(keys[i], now); !ok {
			t.Fatalf("entry %d was dropped", i)
		}
	}
	if stats := cache.stats(); stats.EvictCount != 1 || stats.EntryCount != 2 {
		t.Fatalf("stats = %+v, want one eviction and two entries", stats)
	}

	// an hour after it was stored no entry answers, and each is dropped
	clock.set(now.Add(time.Hour - time.Nanosecond))
	if _, ok := cache.chains(keys[0], now); !ok {
		t.Fatal("an entry younger than the maximum age does not answer")
	}
	clock.set(now.Add(time.Hour))
	for _, i := range []int{0, 2} {
		if _, ok := cache.chains(keys[i], now); ok {
			t.Fatalf("entry %d answers at its maximum age", i)
		}
	}
	if stats := cache.stats(); stats.EntryCount != 0 {
		t.Fatalf("stats = %+v, want the aged entries dropped", stats)
	}
}

// The certificates a handshake with the leaf presents.
func testTlsChainPresented(pki *testTlsChainPki, certificate tls.Certificate) []*x509.Certificate {
	return []*x509.Certificate{certificate.Leaf, pki.intermediate}
}

// A verification remembered under one name never answers another, and a hit
// checks the leaf's name whatever the entry says.
func TestTlsChainCacheChecksTheName(t *testing.T) {
	now := time.Now()
	pki := newTestTlsChainPki(t, now, false)
	cache := newTestTlsChainCache(newTestTlsChainClock(now), pki.rootPool)
	identity, _ := cache.rootPoolIdentity(pki.rootPool)
	presented := testTlsChainPresented(pki, pki.newLeaf(t, testTlsChainServerName, now.Add(-time.Hour), now.Add(time.Hour)))

	chains, cached, err := cache.verifyChain(identity, pki.rootPool, testTlsChainServerName, now, presented)
	if err != nil || cached {
		t.Fatalf("first verification: cached %t, err = %v", cached, err)
	}
	var hostnameErr x509.HostnameError
	if _, cached, err := cache.verifyChain(identity, pki.rootPool, testTlsChainOtherServerName, now, presented); cached || !errors.As(err, &hostnameErr) {
		t.Fatalf("another name: cached %t, err = %v, want a full verification that refuses the name", cached, err)
	}
	// an unsound entry, planted under the other name
	cache.store(newTlsVerifiedChainKey(identity, testTlsChainOtherServerName, presented), chains)
	if _, cached, err := cache.verifyChain(identity, pki.rootPool, testTlsChainOtherServerName, now, presented); !cached || !errors.As(err, &hostnameErr) {
		t.Fatalf("planted entry: cached %t, err = %v, want a hit that refuses the name", cached, err)
	}
}

// A verification remembered under one root pool never answers another, and a
// pool registered again answers from nothing of its first registration.
func TestTlsChainCacheKeysByRootPool(t *testing.T) {
	now := time.Now()
	clock := newTestTlsChainClock(now)
	pki := newTestTlsChainPki(t, now, false)
	otherRootPool := newTestTlsChainPki(t, now, false).rootPool
	presented := testTlsChainPresented(pki, pki.newLeaf(t, testTlsChainServerName, now.Add(-time.Hour), now.Add(time.Hour)))
	cache := newTestTlsChainCache(clock, pki.rootPool, otherRootPool)
	identity, _ := cache.rootPoolIdentity(pki.rootPool)
	otherIdentity, _ := cache.rootPoolIdentity(otherRootPool)
	if identity == otherIdentity || identity == dohTlsSystemRootPoolIdentity || otherIdentity == dohTlsSystemRootPoolIdentity {
		t.Fatalf("identities %d and %d are not distinct from each other and the system roots'", identity, otherIdentity)
	}
	if _, _, err := cache.verifyChain(identity, pki.rootPool, testTlsChainServerName, now, presented); err != nil {
		t.Fatal(err)
	}
	var unknownAuthorityErr x509.UnknownAuthorityError
	if _, cached, err := cache.verifyChain(otherIdentity, otherRootPool, testTlsChainServerName, now, presented); cached || !errors.As(err, &unknownAuthorityErr) {
		t.Fatalf("other roots: cached %t, err = %v, want a full verification that refuses the chain", cached, err)
	}
	// the system roots do not hold the test root
	if _, cached, err := cache.verifyChain(dohTlsSystemRootPoolIdentity, nil, testTlsChainServerName, now, presented); cached || err == nil {
		t.Fatalf("system roots: cached %t, err = %v, want a refusal", cached, err)
	}

	settings := defaultTlsVerifiedChainCacheSettings()
	settings.Now = clock.now
	settings.MaxRootPoolCount = 1
	boundedCache := newTlsVerifiedChainCache(settings)
	boundedCache.addRootPool(pki.rootPool)
	firstIdentity, _ := boundedCache.rootPoolIdentity(pki.rootPool)
	boundedCache.addRootPool(otherRootPool)
	if _, ok := boundedCache.rootPoolIdentity(pki.rootPool); ok {
		t.Fatal("a dropped registration still has an identity")
	}
	boundedCache.addRootPool(pki.rootPool)
	if again, ok := boundedCache.rootPoolIdentity(pki.rootPool); !ok || again == firstIdentity {
		t.Fatalf("registered again: identity %d (registered %t), want one other than %d", again, ok, firstIdentity)
	}
}
