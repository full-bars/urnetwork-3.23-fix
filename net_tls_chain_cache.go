package connect

// net_tls_chain_cache.go: a cache of verified certificate chains.
//
// A server presents the same certificate chain on every dial, and verifying it
// is most of a handshake's cpu. The cache remembers one exact chain's
// verification under one exact root pool, and answers it again.
//
// It remembers only a verification that succeeded, keyed by the presented
// certificates byte for byte, the server name, and the identity of the root
// pool it ran under, with the chains it built. Every full handshake still
// checks, cached or not:
//   - key possession: the server's signature with the leaf key (the tls 1.3
//     CertificateVerify, the tls 1.2 ServerKeyExchange) or the rsa key
//     transport, and the Finished macs. The tls stack checks these after this
//     verification, on every handshake.
//   - the server name, against the leaf (`x509.Certificate.VerifyHostname`).
//   - the validity time: a remembered chain answers only while the dial's
//     clock is inside every certificate's validity window, as Go compares it.
//
// Anything else is a miss, which verifies in full exactly as the tls stack
// would and returns its errors: a different byte in any certificate, another
// server name, another root pool, a window that no longer covers the dial's
// clock, an entry past its maximum age. Errors are never remembered, so a
// refusal always comes from a full verification or the name check.
//
// A registered pool's identity is its registration, not its contents. A
// CertPool can only gain certificates, and a pool's remembered verifications
// answer only dials that verify against that same pool, so a chain that
// verified before a pool gained a root verifies after it.
//
// The DoH clients use it (net_http_doh_tls.go). The platform dials do not.
//
// Safe for concurrent use.

import (
	"container/list"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"slices"
	"sync"
	"time"
)

// tlsVerifiedChainCacheSettings tunes a verified-chain cache.
type tlsVerifiedChainCacheSettings struct {
	// MaxEntryCount bounds the remembered verifications; storing past it drops
	// the least recently used. 256: the DoH servers present a handful of chains
	// (one per certificate and name), and an entry holds its parsed chains, a
	// few KiB. Non-positive remembers nothing, and every dial verifies as the
	// tls stack does.
	MaxEntryCount int
	// MaxEntryAge bounds how long a verification is reused after it was made,
	// on the cache's clock, whatever the certificates' validity. 1h: a renewed
	// certificate or a changed chain is new bytes, a miss at once; the age only
	// bounds how stale the set of chains a verification built can grow (a chain
	// that becomes valid later is not added). Non-positive remembers nothing.
	MaxEntryAge time.Duration
	// MaxRootPoolCount bounds the registered root pools. Registering past it
	// drops the oldest registration, whose dials then verify as the tls stack
	// does. A process registers at most one, the built-in public roots of a
	// host with no certificate store (dohRootCAs). Non-positive registers none.
	MaxRootPoolCount int
	// Now is the cache's clock, for entry age. A chain's validity is judged on
	// the dial's own clock (`tls.Config.Time`), as the tls stack judges it.
	Now func() time.Time
}

func defaultTlsVerifiedChainCacheSettings() *tlsVerifiedChainCacheSettings {
	return &tlsVerifiedChainCacheSettings{
		MaxEntryCount:    256,
		MaxEntryAge:      1 * time.Hour,
		MaxRootPoolCount: 16,
		Now:              time.Now,
	}
}

// TlsVerifiedChainCacheStats counts one verified-chain cache's work since it
// was made.
type TlsVerifiedChainCacheStats struct {
	// eligible handshakes that reused a remembered verification
	HitCount uint64
	// eligible handshakes that verified in full
	MissCount uint64
	// verifications remembered
	StoreCount uint64
	// remembered verifications dropped to stay within the entry bound
	EvictCount uint64
	// remembered verifications held now
	EntryCount int
}

// The key of one verification: a digest of the root pool's identity, the
// server name and every presented certificate, each length prefixed, so two
// different inputs never share the encoding the digest covers.
type tlsVerifiedChainKey [sha256.Size]byte

func newTlsVerifiedChainKey(rootPoolIdentity uint64, serverName string, certificates []*x509.Certificate) tlsVerifiedChainKey {
	hash := sha256.New()
	var numberBytes [8]byte
	writeNumber := func(number uint64) {
		binary.BigEndian.PutUint64(numberBytes[:], number)
		hash.Write(numberBytes[:])
	}
	hash.Write([]byte("urnetwork tls verified chain v1"))
	writeNumber(rootPoolIdentity)
	writeNumber(uint64(len(serverName)))
	hash.Write([]byte(serverName))
	writeNumber(uint64(len(certificates)))
	for _, certificate := range certificates {
		writeNumber(uint64(len(certificate.Raw)))
		hash.Write(certificate.Raw)
	}
	var key tlsVerifiedChainKey
	hash.Sum(key[:0])
	return key
}

// One chain a verification built, leaf first and root last, with the window
// in which every certificate of it is valid: the latest NotBefore and the
// earliest NotAfter.
type tlsVerifiedChain struct {
	certificates []*x509.Certificate
	notBefore    time.Time
	notAfter     time.Time
}

// Valid at now as x509 compares a certificate's validity: not before
// NotBefore and not after NotAfter, for every certificate of the chain.
func (self *tlsVerifiedChain) validAt(now time.Time) bool {
	return !now.Before(self.notBefore) && !now.After(self.notAfter)
}

// One remembered verification.
type tlsVerifiedChainEntry struct {
	key    tlsVerifiedChainKey
	chains []*tlsVerifiedChain
	// on the cache's clock
	storeTime time.Time
}

type tlsVerifiedChainCache struct {
	settings *tlsVerifiedChainCacheSettings

	stateLock sync.Mutex
	// remembered verifications, most recently used first; each value is a
	// *tlsVerifiedChainEntry
	entries    *list.List
	keyEntries map[tlsVerifiedChainKey]*list.Element
	// the registered root pools, with the identity each verifies under
	rootPoolIdentities map[*x509.CertPool]uint64
	// the registered root pools, oldest registration first
	rootPools            []*x509.CertPool
	nextRootPoolIdentity uint64
	hitCount             uint64
	missCount            uint64
	storeCount           uint64
	evictCount           uint64
}

func newTlsVerifiedChainCache(settings *tlsVerifiedChainCacheSettings) *tlsVerifiedChainCache {
	return &tlsVerifiedChainCache{
		settings:           settings,
		entries:            list.New(),
		keyEntries:         map[tlsVerifiedChainKey]*list.Element{},
		rootPoolIdentities: map[*x509.CertPool]uint64{},
	}
}

// Registers a root pool connect built, so the dials that verify against it are
// eligible. A pool registered again keeps its identity.
func (self *tlsVerifiedChainCache) addRootPool(rootPool *x509.CertPool) {
	if rootPool == nil || self.settings.MaxRootPoolCount <= 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if _, ok := self.rootPoolIdentities[rootPool]; ok {
		return
	}
	for self.settings.MaxRootPoolCount <= len(self.rootPools) {
		delete(self.rootPoolIdentities, self.rootPools[0])
		self.rootPools = slices.Delete(self.rootPools, 0, 1)
	}
	// identities are never reused, so a pool registered after its drop gets a
	// new one, and no verification made under another registration answers it
	self.nextRootPoolIdentity += 1
	self.rootPoolIdentities[rootPool] = self.nextRootPoolIdentity
	self.rootPools = append(self.rootPools, rootPool)
}

// The identity of a registered root pool. ok is false for every other pool,
// and for nil (the system roots).
func (self *tlsVerifiedChainCache) rootPoolIdentity(rootPool *x509.CertPool) (identity uint64, ok bool) {
	if rootPool == nil {
		return 0, false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	identity, ok = self.rootPoolIdentities[rootPool]
	return
}

// The chains of the remembered verification of key that are valid at now, the
// dial's clock, in copies the caller owns. ok is false on a miss: no entry, an
// entry past its maximum age, or no chain valid at now.
func (self *tlsVerifiedChainCache) chains(key tlsVerifiedChainKey, now time.Time) (chains [][]*x509.Certificate, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	element := self.keyEntries[key]
	if element == nil {
		self.missCount += 1
		return nil, false
	}
	entry := element.Value.(*tlsVerifiedChainEntry)
	if !self.settings.Now().Before(entry.storeTime.Add(self.settings.MaxEntryAge)) {
		self.entries.Remove(element)
		delete(self.keyEntries, key)
		self.missCount += 1
		return nil, false
	}
	for _, chain := range entry.chains {
		if chain.validAt(now) {
			chains = append(chains, slices.Clone(chain.certificates))
		}
	}
	if len(chains) == 0 {
		// the entry may answer again at another clock reading, so it stays
		self.missCount += 1
		return nil, false
	}
	self.entries.MoveToFront(element)
	self.hitCount += 1
	return chains, true
}

// Remembers a verification that succeeded, with a copy of the chains it built.
func (self *tlsVerifiedChainCache) store(key tlsVerifiedChainKey, chains [][]*x509.Certificate) {
	entry := &tlsVerifiedChainEntry{
		key: key,
	}
	for _, certificates := range chains {
		if len(certificates) == 0 {
			continue
		}
		chain := &tlsVerifiedChain{
			certificates: slices.Clone(certificates),
			notBefore:    certificates[0].NotBefore,
			notAfter:     certificates[0].NotAfter,
		}
		for _, certificate := range certificates[1:] {
			if chain.notBefore.Before(certificate.NotBefore) {
				chain.notBefore = certificate.NotBefore
			}
			if certificate.NotAfter.Before(chain.notAfter) {
				chain.notAfter = certificate.NotAfter
			}
		}
		entry.chains = append(entry.chains, chain)
	}
	if len(entry.chains) == 0 {
		return
	}

	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	entry.storeTime = self.settings.Now()
	if element := self.keyEntries[key]; element != nil {
		element.Value = entry
		self.entries.MoveToFront(element)
	} else {
		self.keyEntries[key] = self.entries.PushFront(entry)
	}
	self.storeCount += 1
	for self.settings.MaxEntryCount < self.entries.Len() {
		oldest := self.entries.Back()
		self.entries.Remove(oldest)
		delete(self.keyEntries, oldest.Value.(*tlsVerifiedChainEntry).key)
		self.evictCount += 1
	}
}

func (self *tlsVerifiedChainCache) stats() TlsVerifiedChainCacheStats {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return TlsVerifiedChainCacheStats{
		HitCount:   self.hitCount,
		MissCount:  self.missCount,
		StoreCount: self.storeCount,
		EvictCount: self.evictCount,
		EntryCount: self.entries.Len(),
	}
}

// Verifies the presented certificates, leaf first, for serverName against
// rootPool at now, the dial's clock: from a remembered verification of exactly
// these certificates, this name and this root pool where one is valid at now
// and the leaf holds the name, and otherwise in full as the tls stacks verify
// (`x509.Certificate.Verify` with the rest of the certificates as
// intermediates), remembering a success. cached says which. The error is
// x509's, for the caller to wrap in its tls stack's error type. certificates
// must not be empty.
func (self *tlsVerifiedChainCache) verifyChain(
	rootPoolIdentity uint64,
	rootPool *x509.CertPool,
	serverName string,
	now time.Time,
	certificates []*x509.Certificate,
) (chains [][]*x509.Certificate, cached bool, err error) {
	key := newTlsVerifiedChainKey(rootPoolIdentity, serverName, certificates)
	if chains, ok := self.chains(key, now); ok {
		// the key binds the name, so a sound entry always holds it; it is
		// checked on every handshake regardless
		if err := certificates[0].VerifyHostname(serverName); err != nil {
			return nil, true, err
		}
		return chains, true, nil
	}
	options := x509.VerifyOptions{
		Roots:         rootPool,
		CurrentTime:   now,
		DNSName:       serverName,
		Intermediates: x509.NewCertPool(),
	}
	for _, certificate := range certificates[1:] {
		options.Intermediates.AddCert(certificate)
	}
	chains, err = certificates[0].Verify(options)
	if err != nil {
		return nil, false, err
	}
	self.store(key, chains)
	return chains, false, nil
}
