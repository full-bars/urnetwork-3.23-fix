package connect

// net_tls_hello.go — the tls client hello of the normal and resilient dialers.
//
// Go's crypto/tls hello is distinctive: its cipher suites, groups and
// extensions name the Go runtime to any observer, so a network that filters
// by fingerprint can single the strategy's direct dials out. These dialers
// present the newest stable Chrome hello of the vendored uTLS instead
// (`chromeClientHelloId`), with the grease values, the extension order
// shuffled per connection and the X25519MLKEM768 key share that profile
// defines. Which hello a dial presents is decided per dial, not per path: the
// process-wide runtime gate (`SetTlsClientHelloChrome`,
// net_tls_hello_gate.go) overrides the strategy's fingerprint when the
// provider's tls_hello control key or URNETWORK_TLS_HELLO has set it, so a
// running provider switches hellos without a restart and each new connection
// follows the latest value. What belongs to the dial stays as with Go's
// hello: the server name, certificate verification (roots, the skip, the peer
// and connection verifiers) and the error types of a refused certificate, the
// application protocols, the timeouts, and the resilient fragment/reorder
// wrapping, which takes the larger hello (about 1.7 KiB, 2 KiB with a ticket)
// as one record like any other.
//
// The alpn list is the dial path's own, never Chrome's: the websocket dial
// offers http/1.1 alone, as Chrome itself does for a websocket. Application
// settings (alps) go only with an offered h2, the one protocol Chrome
// configures them for.
//
// Resumption follows Chrome. A first contact carries no pre_shared_key; a
// later dial to the same server offers the server's ticket as the final
// extension. Each dial path owns a bounded session cache, as with Go's hello
// (`newClientTlsConfig`), so a ticket never links two paths. uTLS cannot
// answer a hello retry after offering a ticket (it fails the dial, and drops
// the ticket), so a server whose first contact needed a retry gets no ticket
// kept: it is always dialed as a first contact, which retries fine
// (`chromeSessionCache`).
//
// net/http (Go 1.27) reads the negotiated protocol of a DialTLSContext
// connection from its crypto/tls ConnectionState method, which
// `chromeTlsConn` answers, so the api dial negotiates h2 as before. Older
// net/http (verified for Go 1.25) reads it only from a *tls.Conn and would
// speak http/1.1 into an h2 connection, so a build with a toolchain before
// Go 1.27 keeps Go's hello on a path that offers h2
// (`httpTransportReadsTlsConnectionState`).
//
// A configuration the Chrome hello cannot carry exactly keeps Go's hello too:
// client certificates, an ech configuration, or a restriction of the cipher
// suites, groups or versions, each of which the Chrome hello would drop or
// widen.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"math/rand/v2"
	"net"
	"slices"
	"sync"
	"sync/atomic"

	utls "github.com/refraction-networking/utls"

	"github.com/urnetwork/glog"
)

// The values of `ConnectSettings.TlsClientHelloFingerprint`.
const (
	TlsClientHelloFingerprintChrome = "chrome"
	TlsClientHelloFingerprintGo     = "go"
)

// The newest stable Chrome profile of the vendored uTLS (v1.8.2). Named
// rather than `utls.HelloChrome_Auto`, so a uTLS upgrade changes the hello
// only with a change here (a test fails when Auto moves past it).
var chromeClientHelloId = utls.HelloChrome_133

// The signature algorithms the Chrome hello offers: a GREASE value, then the
// classic list that the uTLS Chrome 133 profile already carries. A captured
// Chromium 159 also offers the three ML-DSA schemes (0x0904 to 0x0906) right
// after the GREASE value. They are left out on purpose. uTLS cannot verify an
// ML-DSA signature, so a server that picked one would fail the dial. The
// conformance tests state this one deviation (`chromeOmittedSignatureSchemes`).
var chromeSignatureAlgorithms = []utls.SignatureScheme{
	utls.ECDSAWithP256AndSHA256,
	utls.PSSWithSHA256,
	utls.PKCS1WithSHA256,
	utls.ECDSAWithP384AndSHA384,
	utls.PSSWithSHA384,
	utls.PKCS1WithSHA384,
	utls.PSSWithSHA512,
	utls.PKCS1WithSHA512,
}

// The trust anchors extension (type 0xca34, the IANA temporary registration of
// the trust anchor identifiers draft) that desktop Chrome sends: a list of 28
// relative OIDs for the roots and intermediates its root program names. A
// Windows Chrome 158, a Linux Google Chrome 158 and a macOS Chrome 156 send the
// same 186 bytes, a two-byte list length and the list. The bytes are a copy of
// that capture, and the weekly drift check compares a current Chrome's list
// with it. The provider verifies with its own roots, so a server that shortened
// its chain because of this list could fail the dial. The platform and the DoH
// resolvers tested on 2026-12-08 sent the same chain with and without it.
const chromeTrustAnchorsHex = "00b80582df1302010582df1302060582df13020d0582df13020e0582df13020f0582df1302120582df1302130582df13021408839a648c9b2d010708839a648c9b2d010808839a648c9b2d010908839a648c9b2d010a08839a648c9b2d010b08839a648c9b2d010c08839a648c9b2d010d08839a648c9b2d011208839a648c9b2d011304d679090104d679090404d679090504d679090604d679090704d679090804d679090a04d679090b04d679090c04d679090d04d679090f"

func chromeTrustAnchorsPayload() []byte {
	payload, err := hex.DecodeString(chromeTrustAnchorsHex)
	if err != nil {
		panic(err)
	}
	return payload
}

// A GREASE value (RFC 8701): one of 0x0a0a, 0x1a1a, ... 0xfafa.
func chromeGreaseValue() uint16 {
	nibble := uint16(rand.IntN(16))
	return nibble<<12 | 0x0a00 | nibble<<4 | 0x0a
}

// Whether a dial path presents the Chrome hello: the fingerprint selects it, the
// configuration is one it carries exactly, and a path that offers h2 has a
// net/http that reads the negotiated protocol off the uTLS connection.
func chromeClientHelloApplies(fingerprint string, config *tls.Config, readsTlsConnectionState bool) bool {
	// an unset value takes the default, chrome; "go" or an unknown value keeps
	// Go's hello
	switch fingerprint {
	case "", TlsClientHelloFingerprintChrome:
	default:
		return false
	}
	if len(config.Certificates) != 0 || config.GetClientCertificate != nil {
		return false
	}
	if len(config.EncryptedClientHelloConfigList) != 0 {
		return false
	}
	// the hello offers its own suites and groups, and tls 1.2 and 1.3
	if len(config.CipherSuites) != 0 || len(config.CurvePreferences) != 0 {
		return false
	}
	if tls.VersionTLS12 < config.MinVersion || (config.MaxVersion != 0 && config.MaxVersion < tls.VersionTLS13) {
		return false
	}
	if slices.Contains(config.NextProtos, "h2") && !readsTlsConnectionState {
		return false
	}
	return true
}

// The Chrome hello of one dial, with the dial path's application protocols.
// The profile shuffles its extensions on every call, as Chrome does per
// connection.
func chromeClientHelloSpec(nextProtos []string) (*utls.ClientHelloSpec, error) {
	return chromeClientHelloSpecWith(nextProtos, true)
}

// The Chrome hello spec, with or without the trust anchors extension. The
// retry after a failed certificate check sends it without.
func chromeClientHelloSpecWith(nextProtos []string, trustAnchors bool) (*utls.ClientHelloSpec, error) {
	spec, err := utls.UTLSIdToSpec(chromeClientHelloId)
	if err != nil {
		return nil, err
	}
	h2 := slices.Contains(nextProtos, "h2")
	extensions := make([]utls.TLSExtension, 0, len(spec.Extensions)+1)
	for _, extension := range spec.Extensions {
		switch extension := extension.(type) {
		case *utls.SignatureAlgorithmsExtension:
			schemes := make([]utls.SignatureScheme, 0, len(chromeSignatureAlgorithms)+1)
			schemes = append(schemes, utls.SignatureScheme(chromeGreaseValue()))
			schemes = append(schemes, chromeSignatureAlgorithms...)
			extension.SupportedSignatureAlgorithms = schemes
		case *utls.ALPNExtension:
			if len(nextProtos) == 0 {
				continue
			}
			extension.AlpnProtocols = slices.Clone(nextProtos)
		case *utls.ApplicationSettingsExtensionNew:
			if !h2 {
				continue
			}
		}
		extensions = append(extensions, extension)
	}
	// the trust anchors extension goes at a random place between the opening
	// and the closing grease, as Chrome's shuffled order puts it. Each spec gets
	// its own copy of the payload.
	if trustAnchors && 1 < len(extensions) {
		position := 1 + rand.IntN(len(extensions)-1)
		extensions = slices.Insert(extensions, position, utls.TLSExtension(&utls.GenericExtension{Id: 0xca34, Data: chromeTrustAnchorsPayload()}))
	}
	// last, after the closing grease, as Chrome sends it; omitted while the
	// session cache holds no ticket for the server (`utls.Config.OmitEmptyPsk`)
	extensions = append(extensions, &utls.UtlsPreSharedKeyExtension{})
	spec.Extensions = extensions
	return &spec, nil
}

// The uTLS form of a dial's crypto/tls configuration: its server name, its
// verification, and its clock, randomness, ticket, record sizing and key log
// settings. The Chrome hello supplies the rest (`chromeClientHelloApplies`
// admits only a configuration that leaves the rest to the hello).
func newChromeTlsConfig(config *tls.Config, sessionCache utls.ClientSessionCache) *utls.Config {
	chromeConfig := &utls.Config{
		Rand:                        config.Rand,
		Time:                        config.Time,
		RootCAs:                     config.RootCAs,
		ServerName:                  config.ServerName,
		InsecureSkipVerify:          config.InsecureSkipVerify,
		VerifyPeerCertificate:       config.VerifyPeerCertificate,
		SessionTicketsDisabled:      config.SessionTicketsDisabled,
		ClientSessionCache:          sessionCache,
		OmitEmptyPsk:                true,
		DynamicRecordSizingDisabled: config.DynamicRecordSizingDisabled,
		KeyLogWriter:                config.KeyLogWriter,
	}
	if verifyConnection := config.VerifyConnection; verifyConnection != nil {
		chromeConfig.VerifyConnection = func(state utls.ConnectionState) error {
			return verifyConnection(tlsConnectionState(state))
		}
	}
	return chromeConfig
}

// The crypto/tls form of a uTLS connection state. It has no keying material
// exporter (crypto/tls keeps that private), so ExportKeyingMaterial must not
// be called on it; the uTLS connection has its own.
func tlsConnectionState(state utls.ConnectionState) tls.ConnectionState {
	return tls.ConnectionState{
		Version:                     state.Version,
		HandshakeComplete:           state.HandshakeComplete,
		DidResume:                   state.DidResume,
		CipherSuite:                 state.CipherSuite,
		NegotiatedProtocol:          state.NegotiatedProtocol,
		NegotiatedProtocolIsMutual:  state.NegotiatedProtocolIsMutual,
		ServerName:                  state.ServerName,
		PeerCertificates:            state.PeerCertificates,
		VerifiedChains:              state.VerifiedChains,
		SignedCertificateTimestamps: state.SignedCertificateTimestamps,
		OCSPResponse:                state.OCSPResponse,
		TLSUnique:                   state.TLSUnique,
		ECHAccepted:                 state.ECHAccepted,
	}
}

// An established Chrome-hello connection. ConnectionState answers in
// crypto/tls's type, which is where net/http reads the negotiated protocol of
// a DialTLSContext connection, and what any caller inspecting a dialed
// connection already reads.
type chromeTlsConn struct {
	*utls.UConn
}

// The handshake's state in crypto/tls's type (`tlsConnectionState`).
func (self *chromeTlsConn) ConnectionState() tls.ConnectionState {
	return tlsConnectionState(self.UConn.ConnectionState())
}

// The keying material exporter of the connection (RFC 8446 §7.5), which its
// crypto/tls form (ConnectionState) cannot carry: from uTLS's own state. An
// error before the handshake completes, and for a TLS 1.2 connection.
func (self *chromeTlsConn) ExportKeyingMaterial(label string, context []byte, length int) ([]byte, error) {
	state := self.UConn.ConnectionState()
	return platformAuthExportWith(state.HandshakeComplete, label, context, length, state.ExportKeyingMaterial)
}

// The Chrome hello's session cache of one dial path: a bounded cache of the
// servers' tickets that keeps none for a server that answered a first contact
// with a hello retry. uTLS fails a dial whose hello offered a ticket when the
// server asks for a retry, so offering one to such a server would fail every
// dial after its first. A server whose first contacts needed a retry stays
// marked while the path lives (a bounded set), and loses resumption, not
// dials.
//
// Safe for concurrent use.
type chromeSessionCache struct {
	sessionCache utls.ClientSessionCache

	stateLock sync.Mutex
	// the session keys (server names) of servers that asked for a hello retry
	helloRetrySessionKeys map[string]bool
}

// An empty cache, bounded as Go's hello's (`clientTlsSessionCacheCapacity`).
func newChromeSessionCache() *chromeSessionCache {
	return &chromeSessionCache{
		sessionCache:          utls.NewLRUClientSessionCache(clientTlsSessionCacheCapacity),
		helloRetrySessionKeys: map[string]bool{},
	}
}

// Whether the server of sessionKey is marked as one that asks for a hello
// retry.
func (self *chromeSessionCache) helloRetried(sessionKey string) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.helloRetrySessionKeys[sessionKey]
}

// Marks the server of sessionKey as one that asks for a hello retry and drops
// any ticket it holds.
func (self *chromeSessionCache) markHelloRetry(sessionKey string) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if clientTlsSessionCacheCapacity <= len(self.helloRetrySessionKeys) {
			clear(self.helloRetrySessionKeys)
		}
		self.helloRetrySessionKeys[sessionKey] = true
	}()
	self.sessionCache.Put(sessionKey, nil)
}

// Implements utls.ClientSessionCache: no ticket for a marked server.
func (self *chromeSessionCache) Get(sessionKey string) (*utls.ClientSessionState, bool) {
	if self.helloRetried(sessionKey) {
		return nil, false
	}
	return self.sessionCache.Get(sessionKey)
}

// Implements utls.ClientSessionCache: a marked server's ticket is not kept. A
// nil session, uTLS dropping a ticket, always goes through.
func (self *chromeSessionCache) Put(sessionKey string, session *utls.ClientSessionState) {
	if session != nil && self.helloRetried(sessionKey) {
		return
	}
	self.sessionCache.Put(sessionKey, session)
}

// The tls handshake of one dial path: the normal or one resilient dialer, for
// one set of application protocols. Built once per path from the path's
// configuration (`newClientTlsConfig`); safe for concurrent use.
type clientTlsHandshaker struct {
	// the strategy's fingerprint, the base the runtime gate overrides
	// (`tlsClientHelloFingerprint`). Read on every dial, never resolved here.
	fingerprint string
	// the Chrome hello's tickets. Always allocated, because the gate can turn
	// the Chrome hello on after the path was built; unused while Go's hello is
	// the one presented.
	chromeSessionCache *chromeSessionCache
}

// The handshaker of a dial path, presenting the hello the fingerprint names
// where the Chrome hello applies (`chromeClientHelloApplies`) and Go's hello
// everywhere else. The fingerprint is the base the runtime gate overrides, so
// it is kept rather than resolved.
func newClientTlsHandshaker(fingerprint string) *clientTlsHandshaker {
	return &clientTlsHandshaker{
		fingerprint:        fingerprint,
		chromeSessionCache: newChromeSessionCache(),
	}
}

// Whether one dial presents the Chrome hello: the runtime gate where it has
// been set (net_tls_hello_gate.go), otherwise the strategy's fingerprint, and
// in either case only a configuration the Chrome hello carries exactly.
func (self *clientTlsHandshaker) chrome(config *tls.Config) bool {
	fingerprint := tlsClientHelloFingerprint(self.fingerprint)
	return chromeClientHelloApplies(fingerprint, config, httpTransportReadsTlsConnectionState)
}

// Runs the handshake over conn. config is the dial's own clone of the path's
// configuration, its server name set. On error the tls connection is closed,
// and with it conn.
func (self *clientTlsHandshaker) handshake(ctx context.Context, conn net.Conn, config *tls.Config) (net.Conn, error) {
	if !self.chrome(config) {
		tlsConn := tls.Client(conn, config)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			tlsConn.Close()
			return nil, err
		}
		return tlsConn, nil
	}
	trustAnchors := !trustAnchorsSuppressed(ctx)
	if trace := trustAnchorTraceFrom(ctx); trace != nil && trustAnchors {
		trace.sent.Store(true)
	}
	spec, err := chromeClientHelloSpecWith(config.NextProtos, trustAnchors)
	if err != nil {
		conn.Close()
		return nil, err
	}
	chromeConfig := newChromeTlsConfig(config, self.chromeSessionCache)
	uconn := utls.UClient(conn, chromeConfig, utls.HelloCustom)
	if err := uconn.ApplyPreset(spec); err != nil {
		uconn.Close()
		return nil, err
	}
	// the groups the hello shares keys for, read before a retry replaces them
	var keyShareGroups []utls.CurveID
	for _, extension := range spec.Extensions {
		if keyShareExtension, ok := extension.(*utls.KeyShareExtension); ok {
			for _, keyShare := range keyShareExtension.KeyShares {
				keyShareGroups = append(keyShareGroups, keyShare.Group)
			}
		}
	}
	if err := uconn.HandshakeContext(ctx); err != nil {
		uconn.Close()
		// crypto/tls's type where it has one, so a refused certificate or a
		// peer that does not speak tls reads the same whichever hello was sent
		var certErr *utls.CertificateVerificationError
		var headerErr utls.RecordHeaderError
		if errors.As(err, &certErr) {
			// only an issuer the root pool lacks is what a server acting on the
			// extension causes, so an expired or mismatched certificate is
			// returned as it is and never retried
			var unknownAuthority x509.UnknownAuthorityError
			if trace := trustAnchorTraceFrom(ctx); trace != nil && trustAnchors && errors.As(certErr.Err, &unknownAuthority) {
				trace.certFailed.Store(true)
			}
			return nil, &tls.CertificateVerificationError{
				UnverifiedCertificates: certErr.UnverifiedCertificates,
				Err:                    certErr.Err,
			}
		} else if errors.As(err, &headerErr) {
			return nil, tls.RecordHeaderError{
				Msg:          headerErr.Msg,
				RecordHeader: headerErr.RecordHeader,
				Conn:         headerErr.Conn,
			}
		}
		return nil, err
	}
	// a server that settled on a group the hello shared no key for asked for a
	// retry; uTLS keys tickets by the server name, or by the remote address
	// when the configuration carries none, so the suppression must use the
	// same key or it never matches
	if serverHello := uconn.HandshakeState.ServerHello; serverHello != nil && serverHello.ServerShare.Group != 0 &&
		!slices.Contains(keyShareGroups, serverHello.ServerShare.Group) {
		sessionKey := config.ServerName
		if sessionKey == "" {
			sessionKey = uconn.RemoteAddr().String()
		}
		self.chromeSessionCache.markHelloRetry(sessionKey)
	}
	// TLS 1.3 has no renegotiation, but the Chrome hello's renegotiation_info
	// extension leaves the config's Renegotiation set, and uTLS then withholds
	// the keying material exporter, as crypto/tls does. The platform's
	// post-quantum check signs the exporter (platform_auth.go), so a TLS 1.3
	// connection's own config is set back to never. Nothing on the wire
	// changes: no renegotiation can happen in TLS 1.3, and this config is the
	// dial's alone.
	if uconn.ConnectionState().Version == utls.VersionTLS13 {
		chromeConfig.Renegotiation = utls.RenegotiateNever
	}
	// only the handshake reads the hello's extensions and its key share
	// private keys; release them, as crypto/tls does, rather than keep about
	// 10 KiB and ephemeral keys for the life of the connection
	uconn.Extensions = nil
	uconn.HandshakeState.State13.KeyShareKeys = nil
	return &chromeTlsConn{UConn: uconn}, nil
}

// The trust anchors extension (0xca34) advertises issuers the dial's own root
// pool may not hold, so a server that acts on it could send a chain that ends
// at one of them and fail the check. A dial that failed its certificate check
// after sending the extension is made once more, on a new connection, without
// it.
type trustAnchorContextKey struct{}
type trustAnchorTraceKey struct{}

type trustAnchorTrace struct {
	sent atomic.Bool
	// a handshake that sent the extension failed its certificate check. The
	// dial can return another error than that one: the family fallback
	// returns the first attempt's timeout when the other family then fails.
	certFailed atomic.Bool
}

func trustAnchorsSuppressed(ctx context.Context) bool {
	suppressed, _ := ctx.Value(trustAnchorContextKey{}).(bool)
	return suppressed
}

func trustAnchorTraceFrom(ctx context.Context) *trustAnchorTrace {
	trace, _ := ctx.Value(trustAnchorTraceKey{}).(*trustAnchorTrace)
	return trace
}

// Runs dial, and runs it once more without the trust anchors extension when the
// first run sent it and failed the certificate check. A refusal by a server
// that never saw the extension is not retried.
func dialRetryingWithoutTrustAnchors(
	ctx context.Context,
	dial func(ctx context.Context) (net.Conn, error),
) (net.Conn, error) {
	trace := &trustAnchorTrace{}
	conn, err := dial(context.WithValue(ctx, trustAnchorTraceKey{}, trace))
	if err == nil || ctx.Err() != nil || !trace.sent.Load() || !trace.certFailed.Load() {
		return conn, err
	}
	glog.Infof("[tls]the certificate check failed after the trust anchors extension, dialing again without it (the first dial returned: %s)\n", err)
	retryConn, retryErr := dial(context.WithValue(ctx, trustAnchorContextKey{}, true))
	if retryErr != nil && ctx.Err() != nil {
		// the budget ran out during the retry: the first error says more
		return nil, err
	}
	return retryConn, retryErr
}
