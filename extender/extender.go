package extender

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/http2"
	"golang.org/x/net/idna"

	quic "github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
)

// The extender server (EXTENDER.md A1 to A4, A7 to A9, B3).
//
// Three carriers yield one reliable byte stream each and share one request
// contract. tcp 443 terminates tls and serves http/1.1 or h2 on it; udp 443
// runs quic with alpn h3; udp 53 runs the same quic server over the decode53
// packet translation. Inside every carrier the client sends one
// `POST /` with the serialized ExtenderHeader, and on acceptance the stream is
// taken over and carries the inner bytes: the client's own tls to the
// destination, which the extender never sees inside.
//
// The extender is deliberately indistinguishable from a misconfigured cdn on
// the wire: it terminates tls for every server name with a certificate it
// generates (B3), and the extender protocol lives inside that tls.
//
// One legacy shape is still accepted on tcp: a v1 client sends a four byte
// big-endian length and a header, with no http and no response. No http method
// and no tls record starts with a length of 1024 or less, so the first four
// bytes tell the two apart. v1 acceptance is dropped one release later.
//
// Everything that is not the extender protocol is answered as a real host
// would answer it: a request whose server name is on the whitelist is reverse
// proxied to that name (A5), and a query on udp 53 that is not the translation
// is resolved and answered (A6). A prober therefore sees a working site and a
// working resolver, and the extender protocol stays inside the outer tls.
//
// An NLayer extender (A11, extender_nlayer.go) relays an accepted forward to
// one of a preset list of other extenders instead of to its destination.
//
// The server is safe for concurrent use. Close interrupts every listener and
// connection it owns; CloseAndWait also joins their goroutines.

// https://go.dev/src/crypto/tls/generate_cert.go

func DefaultExtenderSettings() *ExtenderSettings {
	return &ExtenderSettings{
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
		ValidFrom:    180 * 24 * time.Hour,
		ValidFor:     180 * 24 * time.Hour,

		HeaderTimeout:               10 * time.Second,
		QuicIdleTimeout:             30 * time.Second,
		QuicVersionPolicy:           connect.QuicVersionPolicyPreferV2,
		MaxConnectionCountPerSource: 64,
		MaxConnectionCount:          4096,

		ProxyMaxRequestByteCount:         1024 * 1024,
		ProxyMaxResponseByteCount:        8 * 1024 * 1024,
		ProxyMaxConnectionCountPerSource: 8,
		ProxyMaxConnectionCount:          256,
		ProxyIdleTimeout:                 30 * time.Second,

		DnsMaxQueryRatePerSource:  10,
		DnsMaxQueryBurstPerSource: 20,
		DnsMaxQueryRate:           500,
		DnsMaxQueryBurst:          500,
		DnsMaxResponseByteCount:   4096,
		DnsForwardWorkerCount:     64,
		DnsForwardTimeout:         5 * time.Second,

		DnsTlds: connect.ExtenderDnsTlds(connect.DefaultDnsTld),

		ProbeRttTolerance:       20 * time.Millisecond,
		ProbeAttestationTimeout: 5 * time.Second,
		ProbeMaxRatePerSource:   1,
		ProbeMaxBurstPerSource:  10,

		NLayerMaxDepth:           4,
		NLayerDialTimeout:        10 * time.Second,
		NLayerHoldTimeout:        30 * time.Second,
		NLayerAttempts:           2,
		NLayerClientHelloTimeout: 2 * time.Second,
		NLayerLimitedBackoff:     30 * time.Second,

		AdmissionSubnetsPerMinute:           1000,
		AdmissionActionsPerSubnetPerMinute:  8,
		AdmissionRefusalsPerSubnetPerMinute: 8,
		AdmissionRetryAfterMin:              15 * time.Second,
		AdmissionRetryAfterMax:              60 * time.Second,
		AdmissionIpv4PrefixBitCount:         29,
		AdmissionIpv6PrefixBitCount:         56,
		AdmissionMinSubnetCount:             4096,

		AcceptRetryMinBackoff:       5 * time.Millisecond,
		AcceptRetryMaxBackoff:       1 * time.Second,
		AcceptDownTimeout:           30 * time.Second,
		CarrierRebuildMinBackoff:    1 * time.Second,
		CarrierRebuildMaxBackoff:    5 * time.Minute,
		CarrierRebuildStableTimeout: 5 * time.Minute,

		ExtenderCamouflageTimeWindow:         2 * time.Minute,
		ExtenderCamouflageReplayTagCount:     65536,
		ExtenderCamouflageHelloMaxByteCount:  16 * 1024,
		ExtenderCamouflageSpliceMaxCount:     256,
		ExtenderCamouflageSpliceMaxPerTarget: 32,

		ExtenderCamouflageSpliceMaxPerTargetPerHour: 240,
		ExtenderCamouflageSpliceMaxClientByteCount:  32 * 1024,
		ExtenderCamouflageSpliceMaxDuration:         2 * time.Minute,

		Measurement: DefaultExtenderLagSettings(),
	}
}

type ExtenderSettings struct {
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	ValidFrom    time.Duration
	ValidFor     time.Duration

	// Budget for the outer handshake and the extender request of one
	// connection (A9). A client that opens a connection and says nothing is
	// dropped here.
	HeaderTimeout time.Duration
	// Idle quic connections close after this (A9).
	QuicIdleTimeout time.Duration
	// The QUIC versions the udp and dns carriers accept, and the NLayer hop
	// dials offer (A13, connect/net_quic_version.go). The zero value and an
	// unknown value accept both with version 2 first. A client that offers a
	// version this policy excludes is answered with a Version Negotiation
	// packet naming the versions it does accept.
	QuicVersionPolicy connect.QuicVersionPolicy
	// Concurrent connections from one source (A9), which here and in every other
	// per-source bound is an ipv4 address or an ipv6 /64. <= 0 disables.
	MaxConnectionCountPerSource int
	// Concurrent connections over every carrier (A9). <= 0 disables.
	MaxConnectionCount int

	// WebRtcCarrier serves the peer-to-peer webrtc carrier (EXTENDER.md S,
	// C2a): the role has a signaling path and installs this server as the
	// carrier's stream handler (HandleWebRtcExtenderStream), so the carrier
	// is listed in Carriers, offered to the activation, and the server stays
	// up on it alone when no socket carrier binds (G2). Off by default;
	// nothing is bound for it.
	WebRtcCarrier bool

	// Bounds of the reverse proxy that answers everything that is not an
	// extender request (A5). The request body and the concurrency bounds
	// refuse with 503 before anything is relayed; the response bound cuts a
	// body that is already being written, because the status and headers have
	// already left. <= 0 disables each.
	ProxyMaxRequestByteCount         int64
	ProxyMaxResponseByteCount        int64
	ProxyMaxConnectionCountPerSource int
	ProxyMaxConnectionCount          int
	// Budget for one upstream response header and for each further step of the
	// relay, so a site that stops sending releases the proxied slot (A5).
	ProxyIdleTimeout time.Duration
	// When set, replaces connect.AllSpoofDomains() -- the global list and every
	// country list -- in the whitelist (A5, A10). Tests install synthetic names
	// through it.
	SpoofDomains []string
	// ProxyTlsConfig, when set, is the upstream client configuration of the
	// reverse proxy, which verifies normally. Tests inject the roots of their
	// fixture site. Nil keeps the platform defaults.
	ProxyTlsConfig *tls.Config

	// Bounds of the udp 53 forwarder that answers queries which are not the
	// translation (A6). The per-source rate limit and the one in-flight query
	// per source keep one address from spending the whole budget; a query over
	// any of them is dropped silently. <= 0 disables each.
	DnsMaxQueryRatePerSource  float64
	DnsMaxQueryBurstPerSource int
	DnsMaxQueryRate           float64
	DnsMaxQueryBurst          int
	// Answers larger than this are truncated with the TC bit (A6).
	DnsMaxResponseByteCount int
	// Queries resolved at once. The forwarder hands every query to these
	// workers and drops when they are all busy, so a slow resolver never
	// blocks the translation's read loop (A6).
	DnsForwardWorkerCount int
	// Budget of one resolution, which bounds how long a query holds a worker
	// and its source's in-flight slot. Not named in A6; without it a resolver
	// that never answers retires a worker permanently.
	DnsForwardTimeout time.Duration
	// DnsForward, when set, resolves one question and returns the raw dns
	// response wire (A6). Nil builds a DohCache from DohSettings on first use.
	DnsForward func(ctx context.Context, qType dnsmessage.Type, name string) ([]byte, bool)
	// DohSettings, when set, configures the DoH caches of the forwarder and of
	// the camouflage splice. Nil takes connect.CarriedDohSettings(): the
	// connect default servers (A6), with only the backups that may see a name
	// a stranger caused.
	DohSettings *connect.DohSettings

	// Encoding tlds of the dns carrier. A query that does not use one of them
	// is not part of the translation. The first names a reply to a peer the
	// carrier has no query from, so it is the tld the extender advertises
	// (connect.ExtenderDnsTlds). Empty takes connect.ExtenderDnsTlds("").
	DnsTlds []string

	// DnsPrivilegedPort also binds the dns carrier on 53, beside the
	// unprivileged port the caller configured (L2). Only an extender that
	// runs where it can take 53 sets it: the sn miner, through its device
	// setting, and connectctl under --dns_privileged_port. Every app leaves
	// it off and binds 4053 alone. The bind is never required: a failure is
	// reported through ListenErrorHandler and the carrier keeps serving on its
	// other port. A client tries both ports whichever this extender binds.
	DnsPrivilegedPort bool

	// IdentityKeySeed, when set, is the ed25519 seed of the extender identity
	// (B1). It signs the certificate authority the per-name leaves are issued
	// under, and the challenge in an extender response. Empty leaves the
	// extender without an identity, which a client cannot verify.
	IdentityKeySeed []byte

	// GossipConnHandler receives the taken-over stream of a gossip service
	// request (A8). It owns the stream until it returns, and the extender
	// closes the stream afterward, so a listener implementation should hand
	// the stream on and wait for its consumer. Nil refuses the service.
	GossipConnHandler func(conn net.Conn)
	// FeedConnHandler is the same for the feed service (A8).
	FeedConnHandler func(conn net.Conn)

	// ProbePeerVerifier reports whether an extender pinger's identity key is
	// one the operator's root key vouched for through a record this extender
	// knows (GEOMAP §2.4) -- the verifier of the directory's ServeProbePeers,
	// IsVouchedKey: a record it holds active, or one its caps let go for room
	// alone that has neither expired nor been revoked since. Nil admits no
	// extender pinger: its claims are refused as an unknown pinger. A
	// provider pinger is never asked, since the operator verifies it. It runs
	// on the request goroutine and must not block.
	ProbePeerVerifier func(publicKey []byte) bool
	// How far a claimed rtt may fall below the interval this extender
	// observed before the claim is refused, which is also the most a pinger
	// can deflate its claim by. It absorbs the ordinary jitter between the
	// two round trips; a refused honest sample costs one probe.
	ProbeRttTolerance time.Duration
	// How long the extender waits for the attestation frame after its
	// response before closing the stream, and then for its verdict to be
	// written.
	ProbeAttestationTimeout time.Duration
	// Probes admitted per source address per second, and the burst. <= 0
	// disables the limit.
	ProbeMaxRatePerSource  float64
	ProbeMaxBurstPerSource int

	// NLayerHops, when set, makes this an NLayer extender (A11): a forward
	// request is relayed, as an extender client, to one of these other
	// extenders instead of to its destination, and so is a probe, to the end
	// of the chain (GEOMAP §2.9). Empty forwards to the destination and
	// answers probes as every extender does. The gossip and feed services are
	// served here either way.
	NLayerHops []*connect.ExtenderConfig
	// The most extenders a chain may hold (A11). A forward request whose
	// HopCount says this extender would be deeper is refused with 403, whether
	// or not NLayerHops is set, which is what ends a chain that loops. <= 0
	// disables the bound.
	NLayerMaxDepth int
	// Budget of one NLayer hop dial, from its carrier to its response. <= 0
	// leaves the connect defaults.
	NLayerDialTimeout time.Duration
	// How long an NLayer hop whose dial failed is skipped. A hop that answered
	// with a refusal is not held, since the refusal can be about the request,
	// and neither is one this host's memory budget had no room to dial. <= 0
	// holds nothing.
	NLayerHoldTimeout time.Duration
	// NLayer hops tried for one connection before it is given up, each a
	// different hop. <= 0 tries one.
	NLayerAttempts int
	// How long an NLayer extender waits for the first inner record of a
	// stream, whose tls client random is the loop check (A11). <= 0 disables
	// the check and leaves loops to the depth bound.
	NLayerClientHelloTimeout time.Duration
	// NLayerHoldHandler, when set, receives every change of an NLayer hop's
	// hold, by the hop's index in NLayerHops: held with the dial error that
	// caused it, and released with a nil error when the hold is next consulted
	// after it ran out. connectctl logs it. It runs synchronously and must not
	// block.
	NLayerHoldHandler func(index int, held bool, err error)
	// How long an NLayer hop that answered 429 with no Retry-After is left
	// alone before the +-50 % jitter a Retry-After gets too (A12). A limited
	// hop is not held: the other hops are preferred until its backoff passes.
	NLayerLimitedBackoff time.Duration

	// The admission limits of this instance (A12), each a rate per minute
	// with a burst of the rate. AdmissionSubnetsPerMinute bounds the distinct
	// source subnets admitted in any one minute, which bounds the whole
	// extender; AdmissionActionsPerSubnetPerMinute bounds the actions -- a
	// forward, a gossip or feed stream, a probe -- of one subnet, which a
	// header signed with one of this extender's secrets is exempt from. An
	// action over either is answered 429 with a Retry-After drawn between
	// AdmissionRetryAfterMin and AdmissionRetryAfterMax, and a subnet answered
	// so more than AdmissionRefusalsPerSubnetPerMinute times in a minute is
	// closed at accept, before its handshake. <= 0 disables each.
	AdmissionSubnetsPerMinute           int
	AdmissionActionsPerSubnetPerMinute  int
	AdmissionRefusalsPerSubnetPerMinute int
	AdmissionRetryAfterMin              time.Duration
	AdmissionRetryAfterMax              time.Duration
	// The prefix a source's subnet is taken at, for each family: the /29 of
	// v4 and the /56 of v6 the platform's address hash keys on. The v4 width
	// is the knob for a large nat, which puts many users behind one /29
	// (A12). Outside the family's range, the default.
	AdmissionIpv4PrefixBitCount int
	AdmissionIpv6PrefixBitCount int
	// The least the subnet table holds; a larger per-instance limit widens it
	// to four times the limit, since a minute of admitted subnets must fit
	// with room for the refused ones the refusal cap counts. <= 0 is the
	// default.
	AdmissionMinSubnetCount int
	// Source prefixes exempt from both limits, matched on the source address
	// before it is hashed and never retained: an NLayer hop lists its fronts
	// here, since a front is one subnet to it and rate-limits its own clients
	// under its own limits (A11, A12). Copied at construction. Empty exempts
	// nothing.
	AdmissionUnlimitedSources []netip.Prefix
	// When set, the only clock the admission limits read. Tests slide the
	// windows with it. Nil is time.Now.
	AdmissionNow func() time.Time

	// The camouflage of the tcp carrier (EXTENDER.md P). CamouflageEnabled
	// gates whether the server recognizes the authenticated-hello tag, offers
	// the authenticated http/1.1 config and publishes a RealityPublicKey; it is
	// off by default, as the owner asked. It needs the identity key
	// (IdentityKeySeed), from which the X25519 static key is derived; without
	// one it does nothing. ExtenderCamouflageSplice is the Phase-A -> B flip
	// (P3): off, an unauthenticated hello is terminated as today; on, it is
	// spliced to the real borrowed site. Meaningful only while
	// CamouflageEnabled, off by default and the legacy-safe posture. It is the
	// posture until SetCamouflageSplice sets one at run time, which then wins
	// over it, so a Phase B cohort rolls back to Phase A for new connections
	// without a restart (EXTENDER-UPDATE2 §3.3).
	CamouflageEnabled        bool
	ExtenderCamouflageSplice bool
	// CamouflageSpliceGate, when set, is an extra admission gate on the splice
	// (EXTENDER-UPDATE2 §3.2): splicing runs only while it returns true, even
	// when the posture is on. A role that splices sets this to the Open of an
	// ExtenderCamouflageSpliceSettle fed from its activations, the safe-flip
	// rule: its own record carries the camouflage key and requires
	// tcp-camouflage-v1, and has for at least one record lifetime, so legacy
	// clients' records issued without the requirement have expired. Nil applies
	// no extra gate, which is the posture flag alone. It runs on the accept
	// path, must not block, and is read once per unauthenticated hello.
	CamouflageSpliceGate func() bool
	// The tolerated clock skew each way of a sealed hello time (P1); a client
	// outside it is not authenticated. <= 0 takes the default.
	ExtenderCamouflageTimeWindow time.Duration
	// The bounded, time-windowed seen-tag set that refuses replays (P2). Entries
	// expire after twice the time window and the set is capped here, oldest
	// evicted. <= 0 takes the default.
	ExtenderCamouflageReplayTagCount int
	// The most handshake bytes the peek reassembles before parsing the
	// ClientHello (P3); a hello that does not complete within it is dropped. <=
	// 0 takes the default.
	ExtenderCamouflageHelloMaxByteCount int
	// The total concurrent splices and the per-target concurrent splices (P3),
	// so no one borrowed site is hammered. A splice over either bound is refused
	// and the connection ends without an answer. <= 0 disables each.
	ExtenderCamouflageSpliceMaxCount     int
	ExtenderCamouflageSpliceMaxPerTarget int
	// What one extender may cost one borrowed site beyond that (P3): the splices
	// it begins to the site in an hour, the bytes one visitor can send the site
	// through it (its hello included), and how long one splice lasts. The site's
	// answers keep the ProxyMaxResponseByteCount bound. A hello over the hourly
	// bound ends like one over the bounds above. <= 0 disables each.
	ExtenderCamouflageSpliceMaxPerTargetPerHour int
	ExtenderCamouflageSpliceMaxClientByteCount  int64
	ExtenderCamouflageSpliceMaxDuration         time.Duration
	// The borrowed names this extender has verified and will splice to (P5),
	// the verified subset of the bundled borrow list. Empty leaves the splice
	// with no target, so an unauthenticated hello in splice mode ends without an
	// answer. Copied at construction. A role leaves this empty and its
	// ExtenderCamouflageRole feeds the running server instead, at start and every
	// revalidation interval.
	CamouflageBorrowNames []string
	// CamouflageSpliceDialContext, when set, opens the tcp connection to a
	// borrowed site for the splice (P3), its address the borrowed name and port
	// 443 and its network the client's family (A7). Tests inject the fake
	// borrowed-site here. Nil resolves the name over a DoH cache on the client's
	// family and dials the result over the forward egress.
	CamouflageSpliceDialContext connect.DialContextFunction
	// CamouflageNow, when set, is the only clock the camouflage reads for the
	// time window and the replay expiry. Tests slide the window with it. Nil is
	// time.Now.
	CamouflageNow func() time.Time
	// CamouflageHandler, when set, receives the classification of every peeked
	// ClientHello the camouflage parsed (P3, P4): its sni, the alpn it offered on
	// the wire, and the outcome (authenticated, spliced or terminated). Tests use
	// it to prove what a dial presented and how it was classified. It runs
	// synchronously, must not block, and must not keep the slices.
	CamouflageHandler func(outcome ExtenderCamouflageOutcome)

	// Listen, when set, binds the outer TLS listener. Userspace integration
	// tests use it to place the production extender on a simulated TUN. Nil
	// retains net.Listen. The extender owns and closes returned listeners.
	Listen func(network string, address string) (net.Listener, error)
	// ListenPacket, when set, binds the udp carriers. Tests use it to inject
	// a socket without binding a privileged port. Nil retains
	// net.ListenPacket. The extender owns and closes returned endpoints.
	ListenPacket func(network string, address string) (net.PacketConn, error)
	// DialContext, when set, creates the forwarded inner connection. Userspace
	// integration tests use it for the extender-to-connect segment. Nil
	// retains forwardDialer. The extender owns and closes returned connections.
	DialContext connect.DialContextFunction
	// DialPacketContext is DialContext for the datagram relay: it opens the
	// udp socket to the destination when a client asked for datagrams
	// (extender_datagram.go). Kept separate from DialContext so a test can
	// observe or simulate the two egress kinds independently, and so a
	// userspace TUN can supply udp without also claiming tcp. Nil retains
	// forwardDialer.
	DialPacketContext connect.DialContextFunction
	// ErrorHandler, when set, receives connection-stage failures. Measurement
	// tests use it to make an otherwise client-visible timeout attributable.
	// It runs synchronously and must not block. Nil retains the silent
	// production behavior. No client's address reaches it: only the dial of a
	// destination or a hop reports its whole error, and every other stage reports
	// which class of failure it was (extender_error.go).
	ErrorHandler func(stage string, err error)
	// ListenErrorHandler, when set, receives the bind failure of one carrier
	// (G2). Each carrier is bound independently: a failure disables that
	// carrier and is reported here once, and only a failure of every carrier
	// ends ListenAndServe with an error. The provider role logs it once and
	// retries on the activation cadence, never as a user-visible error. It
	// also receives the failure of a carrier that was serving, and each new
	// reason its rebuild fails for (extender_carrier.go). It runs synchronously
	// and must not block.
	ListenErrorHandler func(carrier string, err error)
	// CarriersChangeHandler, when set, is called after Carriers changed once
	// serving has started: a carrier was lost or came back (G2). It runs
	// synchronously and must not block.
	CarriersChangeHandler func()
	// ConnectionRefusedHandler, when set, is called after a connection limit
	// refused a connection, which is then in ConnectionStats (A9). Nothing else
	// tells of one: the connection is closed without a response. It is told
	// nothing of the connection, runs synchronously on its goroutine, and must
	// not block.
	ConnectionRefusedHandler func()
	// The wait after an accept error that is worth retrying, doubling from the
	// min to the max, as net/http waits (extender_carrier.go). A listener that
	// keeps failing this way for AcceptDownTimeout is reported lost until its
	// accepts stop failing.
	AcceptRetryMinBackoff time.Duration
	AcceptRetryMaxBackoff time.Duration
	AcceptDownTimeout     time.Duration
	// The wait before rebuilding a carrier that ended under a live server,
	// doubling from the min to the max, with jitter so a fleet that lost its
	// carriers together does not rebuild together. It starts over once a
	// carrier has served for CarrierRebuildStableTimeout, so one that binds and
	// dies at once is not rebuilt in a loop (extender_carrier.go).
	CarrierRebuildMinBackoff    time.Duration
	CarrierRebuildMaxBackoff    time.Duration
	CarrierRebuildStableTimeout time.Duration
	// CertificateHandler, when set, receives the outer sni of every handshake
	// as its certificate is selected, on every carrier. Tests use it to observe
	// what a dial presented; an empty name is a ClientHello that carried no sni
	// at all (A10). It runs synchronously and must not block.
	CertificateHandler func(serverName string)
	// HeaderHandler, when set, receives every extender header this extender
	// accepted, just before its stream is served. Tests use it to observe what
	// a chain of NLayer extenders delivered to its last layer (A11). It runs
	// synchronously, must not block, and must not keep or change the header.
	HeaderHandler func(header *protocol.ExtenderHeader)

	// The lag.dev measurement API on the tcp carrier (lag.dev/PLAN.md M10):
	// Measurement is its `measurement:` settings block, and LagLifecycle the
	// role's settings of the lifecycle that keeps its certificate, queues its
	// reports and serves the feed it mounts. Nil LagLifecycle keeps no
	// certificate, so the API never serves.
	Measurement  ExtenderLagSettings
	LagLifecycle *ExtenderLagLifecycleSettings

	// RateNow, when set, is the only clock the carrier rate and minute history
	// read. Tests drive the sample with it. Nil is time.Now.
	RateNow func() time.Time
}

type ExtenderServer struct {
	ctx    context.Context
	cancel context.CancelFunc

	stateLock   sync.Mutex
	closing     bool
	listeners   map[*extenderOwnedListener]bool
	connections map[*extenderOwnedConnection]bool
	closers     map[*extenderOwnedCloser]bool
	workers     sync.WaitGroup

	connectionCount        int
	sourceConnectionCounts map[string]int
	connectionRefusals     extenderConnectionRefusals
	quicConnCarriers       map[*quic.Conn]string
	// the handshakes of the udp carriers that are not connections yet
	quicHandshakes *extenderQuicHandshakes

	// the relayed traffic of O1, summed over every carrier and cumulative for
	// the life of the server. They are taken at the relay copy of each
	// direction rather than at a carrier, so a byte is counted exactly once
	// whatever framed it, and the reverse proxy and the dns forwarder, which
	// relay nothing for a client, count nothing.
	ingressByteCount atomic.Int64
	ingressReadCount atomic.Int64
	egressByteCount  atomic.Int64
	egressReadCount  atomic.Int64

	// per-carrier relayed bytes and reads, counted at the same copy points
	// as the totals. Indexed by extenderCarrierPortIndex. Atomic arrays for
	// lock-free counting on the relay path.
	ingressByteCountByCarrier   [extenderCarrierPortCount]atomic.Uint64
	ingressReadCountByCarrier   [extenderCarrierPortCount]atomic.Uint64
	egressByteCountByCarrier    [extenderCarrierPortCount]atomic.Uint64
	egressReadCountByCarrier    [extenderCarrierPortCount]atomic.Uint64
	ingressByteCountByCarrierV4 [extenderCarrierPortCount]atomic.Uint64
	ingressByteCountByCarrierV6 [extenderCarrierPortCount]atomic.Uint64
	egressByteCountByCarrierV4  [extenderCarrierPortCount]atomic.Uint64
	egressByteCountByCarrierV6  [extenderCarrierPortCount]atomic.Uint64

	// per-carrier live relayed connection count and total connections opened
	liveConnsByCarrier    [extenderCarrierPortCount]atomic.Int64
	connsTotalByCarrier   [extenderCarrierPortCount]atomic.Uint64
	liveConnsByCarrierV4  [extenderCarrierPortCount]atomic.Int64
	liveConnsByCarrierV6  [extenderCarrierPortCount]atomic.Int64
	connsTotalByCarrierV4 [extenderCarrierPortCount]atomic.Uint64
	connsTotalByCarrierV6 [extenderCarrierPortCount]atomic.Uint64
	// The part of each count whose family is not known (relayFamily).
	ingressByteCountByCarrierUnknown [extenderCarrierPortCount]atomic.Uint64
	egressByteCountByCarrierUnknown  [extenderCarrierPortCount]atomic.Uint64
	liveConnsByCarrierUnknown        [extenderCarrierPortCount]atomic.Int64
	connsTotalByCarrierUnknown       [extenderCarrierPortCount]atomic.Uint64

	// the per-carrier rate and minute history, derived from the counters above
	// on the periodic sample rather than per byte.
	carrierRate extenderCarrierRate

	// every byte the extender moves, by service (extender_byte_count.go)
	byteCounts extenderByteCounts

	// what the role is actually used for, by service and by refusal reason
	usage extenderUsage

	serviceHandlers extenderServiceHandlers

	// refusal and carrier summary logging state: a flood must not bury the log it writes to
	refusalLogLock        sync.Mutex
	carrierRefusalLog     [extenderCarrierPortCount][extenderRefusalStageCount]extenderRefusalLogState
	otherRefusalLog       [extenderRefusalStageCount]extenderRefusalLogState
	carrierSummaryLastLog time.Time
	carrierSummaryServed  [extenderCarrierPortCount]uint64
	carrierSummaryRefused [extenderCarrierPortCount]uint64

	// the camouflage counts of P7, cumulative for the life of the server and
	// surfaced beside the admission counts. A spliced byte is never added to the
	// O1 relay counters above (P10), so the two sets never double count a
	// connection.
	camouflageAuthenticatedCount    atomic.Int64
	camouflageSplicedCount          atomic.Int64
	camouflageTerminatedCount       atomic.Int64
	camouflageReplayRefusedCount    atomic.Int64
	camouflageTimeWindowFailedCount atomic.Int64
	camouflageSpliceDialFailedCount atomic.Int64
	camouflageBorrowVerifyFailCount atomic.Int64
	// the degraded-state tell of §3.3: splice is on but no borrowed target was
	// reachable, so the connection ended without an answer. Counted apart from
	// the Phase-A terminate above, since that one is the intended posture and
	// this one shows a prober no site.
	camouflageSpliceFallbackTerminatedCount atomic.Int64

	// the runtime splice posture (EXTENDER-UPDATE2 §3.3): until
	// SetCamouflageSplice sets one, the posture is the ExtenderCamouflageSplice
	// setting, read on each accept as it was before the runtime flip existed,
	// so a setting made before the server serves still applies. Once set, it
	// wins over the setting. Read on each accept so a rollback changes only
	// new connections. The gate is the extra admission condition
	// CamouflageSpliceGate, read beside it.
	camouflageSpliceOverride atomic.Int32

	allowedSecrets []string
	// exact (x) or wildcard (*.x)
	// wildcard *.x does not match exact x
	allowedHosts []string
	ports        map[int][]connect.ExtenderConnectMode
	// the carriers whose bind succeeded, in wire order. Empty until
	// ListenAndServe has bound them, because a carrier that did not bind must
	// not be offered to a client or to an activation (G2).
	carriers          []string
	carrierPortCounts map[string]int
	// the dns ports whose bind succeeded, ascending, which is the order a
	// client dials the ports a record lists in (L2). What the activation
	// advertises, so a port that did not bind is never probed.
	dnsPorts []int
	// the last bind failure of each carrier that has one, which is what a
	// provider role renders beside the carrier list (G2, F3). A carrier that
	// binds clears its entry.
	carrierListenErrs map[string]error
	// the last bind failure of each udp port, kept per port because a carrier
	// with another port serving has no carrier-level failure
	udpPortListenErrs map[int]error
	forwardDialer     *net.Dialer

	// closed once every carrier bind has been attempted, and at the latest
	// when serving ends. A caller that reports the carriers -- the activation
	// loop of G3 -- waits on it rather than announcing a list still being
	// bound.
	listening     chan struct{}
	listeningOnce sync.Once

	certificates    *extenderCertificates
	certificatesErr error

	probeLimiter *extenderProbeLimiter

	// the NLayer hops of A11 in the order of NLayerHops, copied at
	// construction; their hold state and counts are guarded by stateLock
	nlayerHops []*extenderNLayerHop
	// the inner tls client randoms this extender is relaying now, one count
	// per connection holding each, which is the loop check of A11. Bounded by
	// the connections in flight.
	nlayerClientRandomCounts map[[32]byte]int
	// the pinger identities with a probe this extender is relaying now, at
	// most one each, which is the loop check of a relayed probe (GEOMAP
	// §2.9). Bounded by the connections in flight.
	nlayerProbeSources map[nlayerProbeSource]bool
	// the settings of every hop dial, nil when there is no hop
	nlayerConnectSettings *connect.ConnectSettings

	// the admission limits of A12, under their own lock
	admission *extenderAdmission

	// the tcp carrier camouflage of P, nil when the server has no identity key;
	// its recognition, splice and publishing are gated on CamouflageEnabled
	camouflage *extenderCamouflage

	// the lag.dev measurement API (lag.dev/PLAN.md M1 to M7, M10), nil when it
	// is off or the server has no identity key, and the zone of measurement
	// names, which no carrier gives an identity leaf whether or not it is on
	lag             *extenderLagApi
	measurementZone string

	proxy *extenderProxy

	httpServer  *http.Server
	http2Server *http2.Server
	h3Server    *http3.Server

	settings *ExtenderSettings
}

// An extenderOwnedListener identifies one listener in the shutdown set.
type extenderOwnedListener struct {
	listener net.Listener
}

// An extenderOwnedConnection identifies one connection in the shutdown set.
type extenderOwnedConnection struct {
	connection net.Conn
}

// An extenderOwnedCloser identifies one endpoint, quic transport, quic
// listener or quic connection in the shutdown set. These have no common
// interface, so the release is carried as a closure.
type extenderOwnedCloser struct {
	close func()
}

func NewExtenderServerWithDefaults(
	ctx context.Context,
	allowedSecrets []string,
	allowedHosts []string,
	ports map[int][]connect.ExtenderConnectMode,
	forwardDialer *net.Dialer,
) *ExtenderServer {
	return NewExtenderServer(
		ctx,
		allowedSecrets,
		allowedHosts,
		ports,
		forwardDialer,
		DefaultExtenderSettings(),
	)
}

func NewExtenderServer(
	ctx context.Context,
	allowedSecrets []string,
	allowedHosts []string,
	ports map[int][]connect.ExtenderConnectMode,
	forwardDialer *net.Dialer,
	settings *ExtenderSettings,
) *ExtenderServer {
	cancelCtx, cancel := context.WithCancel(ctx)

	self := &ExtenderServer{
		ctx:                      cancelCtx,
		cancel:                   cancel,
		listeners:                map[*extenderOwnedListener]bool{},
		connections:              map[*extenderOwnedConnection]bool{},
		closers:                  map[*extenderOwnedCloser]bool{},
		sourceConnectionCounts:   map[string]int{},
		quicHandshakes:           newExtenderQuicHandshakes(settings),
		quicConnCarriers:         map[*quic.Conn]string{},
		allowedSecrets:           allowedSecrets,
		allowedHosts:             allowedHosts,
		ports:                    ports,
		carriers:                 []string{},
		carrierPortCounts:        map[string]int{},
		dnsPorts:                 []int{},
		carrierListenErrs:        map[string]error{},
		udpPortListenErrs:        map[int]error{},
		forwardDialer:            forwardDialer,
		listening:                make(chan struct{}),
		probeLimiter:             newExtenderProbeLimiter(),
		nlayerHops:               newExtenderNLayerHops(settings.NLayerHops),
		nlayerClientRandomCounts: map[[32]byte]int{},
		nlayerProbeSources:       map[nlayerProbeSource]bool{},
		admission:                newExtenderAdmission(settings),
		settings:                 settings,
	}
	self.serviceHandlers.gossip = settings.GossipConnHandler
	self.serviceHandlers.feed = settings.FeedConnHandler
	if 0 < len(self.nlayerHops) {
		self.nlayerConnectSettings = self.newNLayerConnectSettings()
	}

	// A certificate failure is reported when serving starts, so the
	// constructor keeps its shape for callers that cannot handle an error.
	self.certificates, self.certificatesErr = newExtenderCertificates(settings.IdentityKeySeed, settings)
	self.proxy = newExtenderProxy(self)
	// the camouflage derives its static key from the same identity seed; a
	// construction error is reported the way a certificate error is, when
	// serving starts, so the constructor keeps its shape
	if camouflage, err := newExtenderCamouflage(self, settings); err != nil {
		if self.certificatesErr == nil {
			self.certificatesErr = err
		}
	} else {
		self.camouflage = camouflage
	}
	// the lag.dev measurement API and the lifecycle behind it, each side's one
	// wiring function (lag.dev/PLAN.md M10)
	lagLifecycle := newExtenderLagLifecycle(self, settings.LagLifecycle)
	self.measurementZone = lagApiMeasurementZone(settings.LagLifecycle)
	var measurementChanges *connect.MonitorValue[uint64]
	if settings.LagLifecycle != nil && settings.LagLifecycle.Certificate != nil {
		measurementChanges = settings.LagLifecycle.Certificate.ChangeMonitor()
	}
	self.lag = newExtenderLagApi(
		self,
		settings.Measurement,
		lagLifecycle,
		lagLifecycle,
		lagLifecycle.FeedHandler(),
		measurementChanges,
	)

	handler := &extenderHandler{server: self}
	// an idle h2 connection is reclaimed on the same budget a connection has to
	// make its request; a proxied exchange on it is bounded by the proxy
	self.http2Server = &http2.Server{
		IdleTimeout: settings.HeaderTimeout,
		// a client that stops reading its socket holds every stream of the
		// connection, which the write deadline of one stream cannot end
		WriteByteTimeout: settings.ProxyIdleTimeout,
	}
	self.httpServer = &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: settings.HeaderTimeout,
		// a request whose body never arrives is dropped on the same budget,
		// and net/http clears the deadline on hijack, so the relay that
		// follows an accepted request keeps only its own deadlines (A9)
		ReadTimeout: settings.HeaderTimeout,
		// net/http, http2 and http3 name the client's address in most of what
		// they log, so it goes nowhere. The handler logs its own panics.
		ErrorLog: log.New(io.Discard, "", 0),
		// the sni of a terminated tcp connection is not on the request, which
		// is no longer a *tls.Conn, so it is carried on the connection context
		// along with the per-connection proxy budget (A3, A5)
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			serverName := ""
			carrier := extenderContextCarrier(ctx)
			if requestConn, ok := conn.(*connWithInitialBytes); ok {
				serverName = requestConn.serverName
				if requestConn.carrier != "" {
					carrier = requestConn.carrier
				}
				ctx = withExtenderClientBytes(ctx, requestConn.clientBytes)
			}
			return newExtenderRequestContextWithCarrier(ctx, serverName, carrier)
		},
	}
	// h2 support is configured through the standard path even though the
	// extender dispatches the protocol itself: it has already read the first
	// bytes of the stream to tell v1 from http, so the connection it serves is
	// no longer the *tls.Conn the alpn hook requires.
	if err := http2.ConfigureServer(self.httpServer, self.http2Server); err != nil && self.certificatesErr == nil {
		self.certificatesErr = err
	}
	self.h3Server = &http3.Server{
		Handler:     handler,
		IdleTimeout: settings.QuicIdleTimeout,
		// the headers of a request have the budget the tcp server gives them, and
		// the handler bounds the body, which this server does not (A9)
		ReadHeaderTimeout: settings.HeaderTimeout,
		// the udp carriers take the sni from the request, which carries the
		// terminated connection state, so only the proxy budget and carrier
		// identity are per connection here
		ConnContext: func(ctx context.Context, quicConn *quic.Conn) context.Context {
			return newExtenderRequestContextWithCarrier(ctx, "", self.quicConnCarrier(quicConn))
		},
	}

	return self
}

const (
	ExtenderCarrierTcp443  = "tcp-443"
	ExtenderCarrierUdp443  = "udp-443"
	ExtenderCarrierUdp4053 = "udp-4053"
	ExtenderCarrierUdp53   = "udp-53"
)

// The webrtc carrier has no port. It is counted beside the four ports under
// its wire name, connect.ExtenderCarrierWebRtc.

const (
	extenderCarrierTcp443Index = iota
	extenderCarrierUdp443Index
	extenderCarrierUdp4053Index
	extenderCarrierUdp53Index
	extenderCarrierWebRtcIndex
	extenderCarrierPortCount
)

var extenderCarrierPortNames = [extenderCarrierPortCount]string{
	extenderCarrierTcp443Index:  ExtenderCarrierTcp443,
	extenderCarrierUdp443Index:  ExtenderCarrierUdp443,
	extenderCarrierUdp4053Index: ExtenderCarrierUdp4053,
	extenderCarrierUdp53Index:   ExtenderCarrierUdp53,
	extenderCarrierWebRtcIndex:  connect.ExtenderCarrierWebRtc,
}

// ExtenderCarrierPorts returns the labels of the counted carriers in canonical
// order: the four ports, then webrtc.
func ExtenderCarrierPorts() []string {
	return []string{
		ExtenderCarrierTcp443,
		ExtenderCarrierUdp443,
		ExtenderCarrierUdp4053,
		ExtenderCarrierUdp53,
		connect.ExtenderCarrierWebRtc,
	}
}

func extenderCarrierPortIndex(carrier string) (int, bool) {
	switch carrier {
	case ExtenderCarrierTcp443, connect.ExtenderCarrierTcp, "tcp 443", "tcp443":
		return extenderCarrierTcp443Index, true
	case ExtenderCarrierUdp443, connect.ExtenderCarrierQuic, "udp 443", "quic 443", "quic443", "udp443":
		return extenderCarrierUdp443Index, true
	case ExtenderCarrierUdp4053, connect.ExtenderCarrierDns, "dns 4053", "udp 4053", "dns4053", "udp4053":
		return extenderCarrierUdp4053Index, true
	case ExtenderCarrierUdp53, "dns 53", "udp 53", "dns53", "udp53":
		return extenderCarrierUdp53Index, true
	case connect.ExtenderCarrierWebRtc:
		return extenderCarrierWebRtcIndex, true
	default:
		return 0, false
	}
}

func extenderCarrierPortLabel(connectMode connect.ExtenderConnectMode, port int) string {
	switch connectMode {
	case connect.ExtenderConnectModeTcpTls:
		return ExtenderCarrierTcp443
	case connect.ExtenderConnectModeQuic:
		return ExtenderCarrierUdp443
	case connect.ExtenderConnectModeDns:
		if port == connect.DefaultDnsPort {
			return ExtenderCarrierUdp53
		}
		return ExtenderCarrierUdp4053
	default:
		return ""
	}
}

func (self *ExtenderServer) setQuicConnCarrier(quicConn *quic.Conn, carrier string) {
	if quicConn == nil || carrier == "" {
		return
	}
	self.stateLock.Lock()
	if self.quicConnCarriers == nil {
		self.quicConnCarriers = map[*quic.Conn]string{}
	}
	self.quicConnCarriers[quicConn] = carrier
	self.stateLock.Unlock()
}

func (self *ExtenderServer) clearQuicConnCarrier(quicConn *quic.Conn) {
	if quicConn == nil {
		return
	}
	self.stateLock.Lock()
	delete(self.quicConnCarriers, quicConn)
	self.stateLock.Unlock()
}

func (self *ExtenderServer) quicConnCarrier(quicConn *quic.Conn) string {
	if quicConn == nil {
		return ExtenderCarrierUdp443
	}
	self.stateLock.Lock()
	carrier := self.quicConnCarriers[quicConn]
	self.stateLock.Unlock()
	if carrier == "" {
		return ExtenderCarrierUdp443
	}
	return carrier
}

// The carrier names in wire order, which is the order Carriers reports (A4).
var extenderCarrierOrder = []string{
	connect.ExtenderCarrierTcp,
	connect.ExtenderCarrierQuic,
	connect.ExtenderCarrierDns,
	connect.ExtenderCarrierWebRtc,
}

// Begins one owned server operation unless shutdown has already started.
func (self *ExtenderServer) beginWorker() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closing {
		return false
	}
	self.workers.Add(1)
	return true
}

// Completes one owned server operation.
func (self *ExtenderServer) endWorker() {
	self.workers.Done()
}

// Adds a listener to the resources interrupted by Close.
func (self *ExtenderServer) addListener(listener net.Listener) (*extenderOwnedListener, bool) {
	ownedListener := &extenderOwnedListener{listener: listener}
	self.stateLock.Lock()
	if self.closing {
		self.stateLock.Unlock()
		listener.Close()
		return nil, false
	}
	self.listeners[ownedListener] = true
	self.stateLock.Unlock()
	return ownedListener, true
}

// Removes a listener after its serving operation has released it.
func (self *ExtenderServer) removeListener(ownedListener *extenderOwnedListener) {
	self.stateLock.Lock()
	delete(self.listeners, ownedListener)
	self.stateLock.Unlock()
}

// Adds an endpoint, transport, quic listener or quic connection to the
// resources interrupted by Close. A closer added during shutdown is released
// immediately.
func (self *ExtenderServer) addCloser(closeCloser func()) (*extenderOwnedCloser, bool) {
	ownedCloser := &extenderOwnedCloser{close: closeCloser}
	self.stateLock.Lock()
	if self.closing {
		self.stateLock.Unlock()
		closeCloser()
		return nil, false
	}
	self.closers[ownedCloser] = true
	self.stateLock.Unlock()
	return ownedCloser, true
}

// Removes a closer after its owner has released it.
func (self *ExtenderServer) removeCloser(ownedCloser *extenderOwnedCloser) {
	if ownedCloser == nil {
		return
	}
	self.stateLock.Lock()
	delete(self.closers, ownedCloser)
	self.stateLock.Unlock()
}

// Reserves one connection slot for a source address (A9). A refused
// connection is closed by the caller without a response, so a flood costs the
// extender only an accept, and is counted (ConnectionStats).
func (self *ExtenderServer) beginConnection(remoteAddr net.Addr) bool {
	source := connectionSource(remoteAddr)
	ok, refusedCount := func() (bool, *atomic.Int64) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closing {
			return false, nil
		}
		if 0 < self.settings.MaxConnectionCount && self.settings.MaxConnectionCount <= self.connectionCount {
			return false, &self.connectionRefusals.byTotalCount
		}
		if 0 < self.settings.MaxConnectionCountPerSource &&
			self.settings.MaxConnectionCountPerSource <= self.sourceConnectionCounts[source] {
			return false, &self.connectionRefusals.bySourceCount
		}
		self.connectionCount += 1
		self.sourceConnectionCounts[source] += 1
		return true, nil
	}()
	if refusedCount != nil {
		self.connectionRefused(refusedCount)
	}
	return ok
}

// Releases one connection slot.
func (self *ExtenderServer) endConnection(remoteAddr net.Addr) {
	source := connectionSource(remoteAddr)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.connectionCount -= 1
	if count := self.sourceConnectionCounts[source] - 1; 0 < count {
		self.sourceConnectionCounts[source] = count
	} else {
		delete(self.sourceConnectionCounts, source)
	}
}

// The address of a peer, or the empty string when there is none.
func remoteAddressString(remoteAddr net.Addr) string {
	if remoteAddr == nil {
		return ""
	}
	return remoteAddr.String()
}

// The prefix of an ipv6 source that counts as one. It is the least a network is
// given, so one host usually has all of it.
const extenderSourceIpv6PrefixBitCount = 64

// The limit key of a connection: the source without the port, so it cannot
// multiply its budget by using more ports.
func connectionSource(remoteAddr net.Addr) string {
	return connectionSourceAddress(remoteAddressString(remoteAddr))
}

// The limit key of an address in text form, which is how a request carries the
// peer it arrived from: an ipv4 address, or the /64 of an ipv6 one, so a source
// cannot multiply its budget by using more of its addresses either.
func connectionSourceAddress(address string) string {
	host := connectionHost(address)
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	addr = addr.Unmap().WithZone("")
	if addr.Is4() {
		return addr.String()
	}
	return netip.PrefixFrom(addr, extenderSourceIpv6PrefixBitCount).Masked().String()
}

// The whole address of a peer in text form, without its port. The admission
// limits judge this one, since they have prefixes of their own (A12).
func connectionHost(address string) string {
	if host, _, err := net.SplitHostPort(address); err == nil {
		return host
	}
	return address
}

// Runs a connection handler whose socket is interrupted and joined at Close.
func (self *ExtenderServer) startConnection(connection net.Conn) {
	if self.closedAtAccept(connection.RemoteAddr()) {
		// a subnet past its refusals is not worth a handshake (A12)
		connection.Close()
		return
	}
	if !self.beginConnection(connection.RemoteAddr()) {
		connection.Close()
		return
	}
	ownedConnection := &extenderOwnedConnection{connection: connection}
	self.stateLock.Lock()
	if self.closing {
		self.stateLock.Unlock()
		self.endConnection(connection.RemoteAddr())
		connection.Close()
		return
	}
	self.connections[ownedConnection] = true
	self.workers.Add(1)
	self.stateLock.Unlock()

	go func() {
		defer func() {
			self.stateLock.Lock()
			delete(self.connections, ownedConnection)
			self.stateLock.Unlock()
			self.endConnection(connection.RemoteAddr())
			self.workers.Done()
		}()
		self.HandleExtenderConnection(self.ctx, connection)
	}()
}

// ListenAndServe owns every accepted listener and connection until shutdown.
//
// Each carrier is bound independently (G2): a bind that fails is reported
// through ListenErrorHandler, disables that carrier, and leaves the others
// serving, because an extender that cannot take udp 443 is still a working
// extender on tcp 443. Only a failure of every carrier is an error. A
// configuration mistake -- two udp carriers on one port -- is not a bind
// failure and is reported before anything is bound.
//
// Nothing is served until every bind has been attempted, so a client that
// reaches the first carrier up can never be told a carrier list that is still
// being assembled. A Close that lands while a carrier is binding ends the call
// with no error, as a Close after the carriers are up does.
func (self *ExtenderServer) ListenAndServe() error {
	if !self.beginWorker() {
		// shutdown started before serving, which is not a bind failure
		self.markListening()
		return nil
	}
	defer self.endWorker()
	defer self.Close()
	// a caller waiting to report the carriers must be released on every exit,
	// including the failures below
	defer self.markListening()

	if self.certificatesErr != nil {
		return self.certificatesErr
	}

	ports := self.listenPorts()

	// one udp carrier per port: the two cannot share a socket, and binding
	// the port once and dropping a carrier silently would hide the mistake
	for port, connectModes := range ports {
		udpCarrierCount := 0
		for _, connectMode := range connectModes {
			switch connectMode {
			case connect.ExtenderConnectModeQuic, connect.ExtenderConnectModeDns:
				udpCarrierCount += 1
			}
		}
		if 1 < udpCarrierCount {
			return fmt.Errorf("port %d lists more than one udp carrier: %v", port, connectModes)
		}
	}

	// one bound tcp listener, accepted only after every carrier has bound
	type boundListener struct {
		port          int
		listener      net.Listener
		ownedListener *extenderOwnedListener
	}
	// one bound udp endpoint and the carrier it serves
	type boundPacketConn struct {
		connectMode connect.ExtenderConnectMode
		port        int
		packetConn  net.PacketConn
		ownedCloser *extenderOwnedCloser
	}

	boundListeners := []*boundListener{}
	boundPacketConns := []*boundPacketConn{}
	bindErrs := []error{}
	defer func() {
		for _, bound := range boundListeners {
			bound.listener.Close()
			self.removeListener(bound.ownedListener)
		}
		for _, bound := range boundPacketConns {
			bound.ownedCloser.close()
			self.removeCloser(bound.ownedCloser)
		}
	}()

	for port, connectModes := range ports {
		if !slices.Contains(connectModes, connect.ExtenderConnectModeTcpTls) {
			continue
		}

		listener, ownedListener, err := self.bindTcpCarrier(port)
		if errors.Is(err, errExtenderServerClosing) {
			// shutdown started while binding, which is not a bind failure
			return nil
		}
		if err != nil {
			self.reportListenError(connect.ExtenderCarrierTcp, err)
			bindErrs = append(bindErrs, err)
			continue
		}
		boundListeners = append(boundListeners, &boundListener{
			port:          port,
			listener:      listener,
			ownedListener: ownedListener,
		})
		self.addCarrier(connect.ExtenderCarrierTcp)
	}

	for port, connectModes := range ports {
		connectMode := connect.ExtenderConnectMode("")
		for _, portConnectMode := range connectModes {
			switch portConnectMode {
			case connect.ExtenderConnectModeQuic, connect.ExtenderConnectModeDns:
				connectMode = portConnectMode
			}
		}
		if connectMode == "" {
			continue
		}
		carrier := connect.ExtenderCarrierForConnectMode(connectMode)

		packetConn, ownedCloser, err := self.bindUdpCarrier(port, connectMode)
		if errors.Is(err, errExtenderServerClosing) {
			// shutdown started while binding, which is not a bind failure
			return nil
		}
		if err != nil {
			self.reportListenError(carrier, err)
			self.setUdpPortListenError(port, err)
			bindErrs = append(bindErrs, err)
			continue
		}
		self.setUdpPortListenError(port, nil)
		boundPacketConns = append(boundPacketConns, &boundPacketConn{
			connectMode: connectMode,
			port:        port,
			packetConn:  packetConn,
			ownedCloser: ownedCloser,
		})
		self.addCarrier(carrier)
		if connectMode == connect.ExtenderConnectModeDns {
			self.addDnsPort(port)
		}
	}

	if self.settings.WebRtcCarrier {
		// served through the carrier's signaling, nothing bound (S); an
		// extender with no socket carrier stays up on it alone (G2)
		self.addCarrier(connect.ExtenderCarrierWebRtc)
	}
	if len(boundListeners) == 0 && len(boundPacketConns) == 0 && !self.settings.WebRtcCarrier {
		if 0 < len(bindErrs) {
			return errors.Join(bindErrs...)
		}
		// nothing was configured to bind; there is nothing to serve
		return fmt.Errorf("extender has no carrier to listen on")
	}
	// a carrier that is serving has no standing bind failure, whichever order
	// its ports were bound in
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, carrier := range self.carriers {
			delete(self.carrierListenErrs, carrier)
		}
	}()
	// the carrier list is complete, so nothing served below can report a
	// partial one
	self.markListening()

	for _, bound := range boundListeners {
		if !self.beginWorker() {
			// shutdown started while binding, which is not a bind failure
			return nil
		}
		// a panic in a carrier or its owner's handler ends there (extender_carrier.go),
		// so one that gets this far is the supervision's own, which leaves that port
		// with nothing looking after it, and is for the owner to replace
		go connect.HandleError(func() {
			defer self.endWorker()
			self.superviseTcpCarrier(bound.port, bound.listener, bound.ownedListener)
		}, self.cancel)
	}

	for _, bound := range boundPacketConns {
		if !self.beginWorker() {
			// shutdown started while binding, which is not a bind failure
			return nil
		}
		go connect.HandleError(func() {
			defer self.endWorker()
			self.superviseUdpCarrier(bound.port, bound.connectMode, bound.packetConn, bound.ownedCloser)
		}, self.cancel)
	}

	select {
	case <-self.ctx.Done():
	}

	return nil
}

// Done closes when the server has ended: Close, the end of its context, or a
// ListenAndServe that could not start. Nothing else ends it (ListenAndServe), so
// an owner that did neither reads this as a server gone for good, which it
// replaces (G2).
func (self *ExtenderServer) Done() <-chan struct{} {
	return self.ctx.Done()
}

// Binds one TCP carrier port through the Listen seam or net.Listen.
func (self *ExtenderServer) listenTcp(address string) (net.Listener, error) {
	if self.settings.Listen != nil {
		return self.settings.Listen("tcp", address)
	}
	return net.Listen("tcp", address)
}

// Listening closes once every carrier bind has been attempted, and at the
// latest when serving ends. Carriers is complete from that point, so the
// activation loop waits here before it reports what this extender serves (G2,
// G3). A caller must also watch its own cancellation: an extender that is never
// served never binds.
func (self *ExtenderServer) Listening() <-chan struct{} {
	return self.listening
}

// Releases whoever waits on Listening. Idempotent, because both the successful
// bind path and every failure path reach it.
func (self *ExtenderServer) markListening() {
	self.listeningOnce.Do(func() {
		close(self.listening)
	})
}

// The ports to bind: the configured ones, plus 53 for the dns carrier under
// DnsPrivilegedPort (L2). The extra bind is additive -- the configured
// unprivileged port is bound either way -- and its failure is reported like
// any other carrier bind failure without ending the serve.
func (self *ExtenderServer) listenPorts() map[int][]connect.ExtenderConnectMode {
	ports := maps.Clone(self.ports)
	if ports == nil {
		ports = map[int][]connect.ExtenderConnectMode{}
	}
	if !self.settings.DnsPrivilegedPort {
		return ports
	}
	hasDns := false
	for _, connectModes := range ports {
		if slices.Contains(connectModes, connect.ExtenderConnectModeDns) {
			hasDns = true
			break
		}
	}
	if !hasDns {
		// nothing configured the dns carrier, so there is nothing to widen
		return ports
	}
	if slices.Contains(ports[connect.DefaultDnsPort], connect.ExtenderConnectModeDns) {
		return ports
	}
	// one udp carrier per port: if 53 already carries quic, adding dns there
	// would fail the whole listen instead of merely skipping the privileged
	// port. the dns carrier keeps serving on its default port
	if slices.ContainsFunc(ports[connect.DefaultDnsPort], func(mode connect.ExtenderConnectMode) bool {
		return mode == connect.ExtenderConnectModeQuic
	}) {
		return ports
	}
	ports[connect.DefaultDnsPort] = append(
		slices.Clone(ports[connect.DefaultDnsPort]),
		connect.ExtenderConnectModeDns,
	)
	return ports
}

// Adds one bound dns port, keeping the ascending dial order of L2. Only a bind
// that succeeded reaches this.
func (self *ExtenderServer) addDnsPort(port int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closing {
		return
	}
	self.addDnsPortWithLock(port)
}

func (self *ExtenderServer) addDnsPortWithLock(port int) {
	if slices.Contains(self.dnsPorts, port) {
		return
	}
	self.dnsPorts = append(self.dnsPorts, port)
	slices.Sort(self.dnsPorts)
}

// The dns ports this extender is listening on, ascending, which is the order a
// client dials the ports a record lists in, before whichever of 4053 and 53
// the record does not list (L2). Complete once Listening has closed, and what
// the activation advertises so the operator never probes a port that did not
// bind.
func (self *ExtenderServer) DnsPorts() []int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.dnsPorts)
}

// Adds one carrier to what this extender serves, keeping wire order (A4). Only
// a bind that succeeded reaches this.
func (self *ExtenderServer) addCarrier(carrier string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closing {
		return
	}
	self.addCarrierWithLock(carrier)
}

func (self *ExtenderServer) addCarrierWithLock(carrier string) {
	self.carrierPortCounts[carrier] += 1
	if slices.Contains(self.carriers, carrier) {
		return
	}
	self.carriers = append(self.carriers, carrier)
	slices.SortFunc(self.carriers, func(a string, b string) int {
		return slices.Index(extenderCarrierOrder, a) - slices.Index(extenderCarrierOrder, b)
	})
	// a carrier that is serving has no standing bind failure
	delete(self.carrierListenErrs, carrier)
}

// Reports one carrier bind failure (G2). The carrier is disabled; the log line
// is unconditional because a bind that failed is a configuration fact an
// operator needs, and the handler is what the sdk provider role reads.
func (self *ExtenderServer) reportListenError(carrier string, err error) {
	log.Printf("🌉 [extender] listen error (%s): %s", carrier, err)
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.carrierListenErrs[carrier] = err
	}()
	if self.settings.ListenErrorHandler != nil {
		self.settings.ListenErrorHandler(carrier, err)
	}
}

// Serves one udp carrier. The dns carrier is the same quic server over the
// decode53 packet translation, so both carriers share this loop (A1).
func (self *ExtenderServer) serveQuicCarrier(
	connectMode connect.ExtenderConnectMode,
	port int,
	packetConn net.PacketConn,
) error {
	carrier := extenderCarrierPortLabel(connectMode, port)
	carrierIndex, counted := extenderCarrierPortIndex(carrier)
	if counted {
		packetConn = self.countSocket(carrierIndex, packetConn)
	}
	carrierPacketConn := packetConn
	// what ended the carrier below its quic transport, which sees only a close
	endError := func() error { return nil }
	if connectMode == connect.ExtenderConnectModeDns {
		ptSettings := connect.DefaultPacketTranslationSettings()
		dnsTlds := [][]byte{}
		for _, dnsTld := range self.settings.DnsTlds {
			dnsTlds = append(dnsTlds, []byte(dnsTld))
		}
		if len(dnsTlds) == 0 {
			for _, dnsTld := range connect.ExtenderDnsTlds("") {
				dnsTlds = append(dnsTlds, []byte(dnsTld))
			}
		}
		ptSettings.DnsTlds = dnsTlds
		// every query that is not the translation is resolved and answered on
		// this same socket, so a prober of udp 53 gets a working resolver (A6)
		forwarder := newExtenderDnsForwarder(self, packetConn)
		defer forwarder.close()
		if counted {
			forwarder.byteCounter = &self.byteCounts.carriers[carrierIndex][extenderByteDns]
		}
		ptSettings.DnsOtherHandler = forwarder.handleQuery
		translation, err := connect.NewPacketTranslation(
			self.ctx,
			connect.PacketTranslationModeDecode53,
			packetConn,
			ptSettings,
		)
		if err != nil {
			return err
		}
		ownedCloser, ok := self.addCloser(func() { translation.Close() })
		if !ok {
			translation.Close()
			return self.ctx.Err()
		}
		defer func() {
			translation.Close()
			self.removeCloser(ownedCloser)
		}()
		carrierPacketConn = translation
		endError = translation.EndError
	}

	quicTransport := &quic.Transport{
		Conn: carrierPacketConn,
		// a handshake is bounded before it is a connection that beginConnection
		// can count (A9)
		VerifySourceAddress: self.quicHandshakes.needsAddressProof,
		ConnContext:         self.quicHandshakes.connContext,
	}
	transportCloser, ok := self.addCloser(func() { quicTransport.Close() })
	if !ok {
		quicTransport.Close()
		return self.ctx.Err()
	}
	defer func() {
		quicTransport.Close()
		self.removeCloser(transportCloser)
	}()

	tlsConfig := &tls.Config{
		// never an identity leaf for a measurement name (lag.dev/PLAN.md M1)
		GetCertificate: self.carrierCertificate,
		NextProtos:     []string{http3.NextProtoH3},
	}
	quicConfig := &quic.Config{
		MaxIdleTimeout: self.settings.QuicIdleTimeout,
		// accept the version 2 Initial a client past the filters sends first,
		// and version 1 from an older client (A13)
		Versions: self.settings.QuicVersionPolicy.Versions(),
		// the size every QUIC path carries: quic-go's own 1280 doesn't fit a
		// path with IPv6's least MTU, and the certificate flight is this size
		InitialPacketSize: connect.H3InitialPacketByteCount,
	}
	// a subnet past its refusals is refused on its Initial packet, before the
	// handshake (A12)
	quicConfig.GetConfigForClient = func(info *quic.ClientInfo) (*quic.Config, error) {
		if self.closedAtAccept(info.RemoteAddr) {
			return nil, extenderFixedError("the source is past its admission refusals")
		}
		return quicConfig, nil
	}
	listener, err := quicTransport.Listen(tlsConfig, quicConfig)
	if err != nil {
		return err
	}
	listenerCloser, ok := self.addCloser(func() { listener.Close() })
	if !ok {
		listener.Close()
		return self.ctx.Err()
	}
	defer func() {
		listener.Close()
		self.removeCloser(listenerCloser)
	}()

	for {
		quicConn, err := listener.Accept(self.ctx)
		if err != nil {
			if cause := endError(); cause != nil {
				return fmt.Errorf("%w: %w", err, cause)
			}
			return err
		}
		self.quicHandshakes.complete(quicConn)
		if !self.beginConnection(quicConn.RemoteAddr()) {
			quicConn.CloseWithError(0, "")
			continue
		}
		connCloser, ok := self.addCloser(func() { quicConn.CloseWithError(0, "") })
		if !ok {
			quicConn.CloseWithError(0, "")
			self.endConnection(quicConn.RemoteAddr())
			return self.ctx.Err()
		}
		if !self.beginWorker() {
			quicConn.CloseWithError(0, "")
			self.removeCloser(connCloser)
			self.endConnection(quicConn.RemoteAddr())
			return self.ctx.Err()
		}
		self.setQuicConnCarrier(quicConn, carrier)
		go func() {
			defer func() {
				self.clearQuicConnCarrier(quicConn)
				quicConn.CloseWithError(0, "")
				self.removeCloser(connCloser)
				self.endConnection(quicConn.RemoteAddr())
				self.endWorker()
			}()
			connect.HandleError(func() {
				if err := self.h3Server.ServeQUICConn(quicConn); err != nil {
					self.reportError("h3 serve", err)
				}
			})
		}()
	}
}

func (self *ExtenderServer) Close() {
	self.stateLock.Lock()
	if self.closing {
		self.stateLock.Unlock()
		return
	}
	self.closing = true
	self.cancel()
	// nothing serves from here, which is what a status or an activation that
	// reads the carriers after this must be told (G2)
	self.carriers = []string{}
	self.carrierPortCounts = map[string]int{}
	self.dnsPorts = []int{}
	listeners := make([]net.Listener, 0, len(self.listeners))
	for ownedListener := range self.listeners {
		listeners = append(listeners, ownedListener.listener)
	}
	connections := make([]net.Conn, 0, len(self.connections))
	for ownedConnection := range self.connections {
		connections = append(connections, ownedConnection.connection)
	}
	closers := make([]func(), 0, len(self.closers))
	for ownedCloser := range self.closers {
		closers = append(closers, ownedCloser.close)
	}
	self.stateLock.Unlock()

	for _, listener := range listeners {
		listener.Close()
	}
	for _, connection := range connections {
		connection.Close()
	}
	for _, closeCloser := range closers {
		closeCloser()
	}
	self.httpServer.Close()
	self.proxy.close()
	if self.camouflage != nil {
		self.camouflage.close()
	}
	self.lag.close()
}

// CloseAndWait interrupts and joins every listener and connection worker.
func (self *ExtenderServer) CloseAndWait() {
	self.Close()
	self.workers.Wait()
}

// An empty secret list is an open extender, which is what an operator
// activated extender is; a non-empty list requires the hmac over timestamp and
// nonce to match one entry, which is the private extender of a network space's
// manual configuration (A4).
func (self *ExtenderServer) IsAllowedSecret(header *protocol.ExtenderHeader) bool {
	if len(self.allowedSecrets) == 0 {
		return true
	}
	for _, secret := range self.allowedSecrets {
		mac := hmac.New(sha256.New, []byte(secret))
		timestampBytes := make([]byte, 8)
		binary.BigEndian.PutUint64(timestampBytes[0:8], header.Timestamp)
		mac.Write(timestampBytes)
		mac.Write(header.Nonce)
		signature := mac.Sum(nil)
		if hmac.Equal(signature, header.Signature) {
			return true
		}
	}
	return false
}

func (self *ExtenderServer) IsAllowedHost(host string) bool {
	_, err := idna.ToUnicode(host)
	if err != nil {
		// not a valid host
		return false
	}
	for _, allowedHost := range self.allowedHosts {
		if host == allowedHost {
			return true
		}
		if strings.HasPrefix(allowedHost, "*.") {
			if strings.HasSuffix(host, allowedHost[1:]) && isHostName(strings.ToLower(host)) {
				return true
			}
		}
	}
	return false
}

// The identity key this extender publishes in a response, or nil when it has
// none (B3).
func (self *ExtenderServer) PublicKey() []byte {
	if self.certificates == nil {
		return nil
	}
	return self.certificates.PublicKey()
}

// Signs a probe challenge with the identity key, or returns nil when the
// extender has none (A4).
func (self *ExtenderServer) SignChallenge(challenge []byte) []byte {
	if self.certificates == nil {
		return nil
	}
	return self.certificates.SignChallenge(challenge)
}

// Signs the co-signature of an accepted latency claim with the identity key,
// or returns nil when the extender has none or the bytes are not under the
// co-signature domain (GEOMAP §2.3).
func (self *ExtenderServer) SignProbeCosign(cosignBytes []byte) []byte {
	if self.certificates == nil {
		return nil
	}
	return self.certificates.SignProbeCosign(cosignBytes)
}

// The carrier names this extender is listening on (A4, G2). Empty until the
// binds have been attempted, which Listening reports.
func (self *ExtenderServer) Carriers() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.carriers)
}

// The last bind failure of each carrier that has one (G2). A carrier that bound
// has no entry, so an empty map with a full carrier list is a fully listening
// extender. The failures are kept rather than only handed to
// ListenErrorHandler because a status is read long after the bind.
func (self *ExtenderServer) ListenErrors() map[string]error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return maps.Clone(self.carrierListenErrs)
}

// The last bind failure of each udp port that has one. A port that bound has
// no entry. The errors keep their type, so a caller can tell an address already
// in use from a permission failure with ClassifyBindError.
func (self *ExtenderServer) UdpPortListenErrors() map[int]error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return maps.Clone(self.udpPortListenErrs)
}

func (self *ExtenderServer) setUdpPortListenError(port int, err error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if err == nil {
		delete(self.udpPortListenErrs, port)
		return
	}
	self.udpPortListenErrs[port] = err
}

// Bind failure classes reported by ClassifyBindError.
const (
	BindFailureAddressInUse     = "address_in_use"
	BindFailurePermissionDenied = "permission_denied"
	BindFailureUnknown          = "unknown"
)

// ClassifyBindError names the cause of a listen failure from its error type,
// never from its text. Windows reports its own socket error numbers, which
// differ from the syscall constants, so they are compared by value.
func ClassifyBindError(err error) string {
	if err == nil {
		return ""
	}
	var errno syscall.Errno
	if errors.As(err, &errno) && runtime.GOOS == "windows" {
		switch errno {
		case 10048: // WSAEADDRINUSE
			return BindFailureAddressInUse
		case 10013: // WSAEACCES
			return BindFailurePermissionDenied
		}
	}
	switch {
	case errors.Is(err, syscall.EADDRINUSE):
		return BindFailureAddressInUse
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM), errors.Is(err, os.ErrPermission):
		return BindFailurePermissionDenied
	}
	return BindFailureUnknown
}

// Connections open over every carrier right now, which is what the per-source
// and total caps of A9 are counted against.
func (self *ExtenderServer) ConnectionCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.connectionCount
}

// ExtenderStats is the traffic one extender has relayed, summed over every
// carrier and cumulative for the life of the server like the packet stats of a
// device (O1). It is operator-centric: ingress is what moves from a client
// toward the forward destination and egress what moves back from the
// destination toward the client. A read is one chunk the relay moved on one
// side, because a byte stream has no packet boundary in userspace.
// The services a request can ask for, in the order the metrics report them.
// Proxy is not an extender service: it is the camouflage answer an ordinary
// request gets, counted so the two can be told apart.
const (
	extenderUsageProxy = iota
	extenderUsageForward
	extenderUsageGossip
	extenderUsageFeed
	extenderUsageProbe
	extenderUsageOther
	extenderUsageCount
)

var extenderUsageServiceNames = [extenderUsageCount]string{
	extenderUsageProxy:   "proxy",
	extenderUsageForward: "forward",
	extenderUsageGossip:  "gossip",
	extenderUsageFeed:    "feed",
	extenderUsageProbe:   "probe",
	extenderUsageOther:   "other",
}

func extenderUsageServiceIndex(service uint32) int {
	switch service {
	case connect.ExtenderServiceForward:
		return extenderUsageForward
	case connect.ExtenderServiceGossip:
		return extenderUsageGossip
	case connect.ExtenderServiceFeed:
		return extenderUsageFeed
	case connect.ExtenderServiceProbe:
		return extenderUsageProbe
	}
	return extenderUsageOther
}

type extenderRefusalLogState struct {
	count   int
	lastLog time.Time
}

func formatCarrierRefusalLogLine(carrier string, stage string, count int, err error) string {
	if carrier != "" {
		if count == 1 {
			return fmt.Sprintf("🌉 [extender] refused a request at %s on %s: %v", stage, carrier, err)
		}
		return fmt.Sprintf("🌉 [extender] refused %d requests at %s on %s in the last minute; latest: %v", count, stage, carrier, err)
	}
	if count == 1 {
		return fmt.Sprintf("🌉 [extender] refused a request at %s: %v", stage, err)
	}
	return fmt.Sprintf("🌉 [extender] refused %d requests at %s in the last minute; latest: %v", count, stage, err)
}

func (self *ExtenderServer) refusalLogNow() time.Time {
	if self.settings != nil && self.settings.AdmissionNow != nil {
		return self.settings.AdmissionNow()
	}
	return time.Now()
}

// FlushCarrierSummaryLog returns the interval summary line for traffic since the
// previous interval, or the empty string when the interval had no traffic.
func (self *ExtenderServer) FlushCarrierSummaryLog(now time.Time) string {
	self.refusalLogLock.Lock()
	defer self.refusalLogLock.Unlock()
	return self.flushCarrierSummaryLocked(now)
}

func (self *ExtenderServer) flushCarrierSummaryLocked(now time.Time) string {
	self.carrierSummaryLastLog = now
	var parts [extenderCarrierPortCount]string
	var totalDelta uint64
	for cIdx, carrier := range extenderCarrierPortNames {
		served := self.usage.carrierServed[cIdx].Load()
		var refused uint64
		for sIdx := 0; sIdx < extenderRefusalStageCount; sIdx++ {
			refused += self.usage.carrierRefusals[cIdx][sIdx].Load()
		}
		servedDelta := served - self.carrierSummaryServed[cIdx]
		refusedDelta := refused - self.carrierSummaryRefused[cIdx]
		self.carrierSummaryServed[cIdx] = served
		self.carrierSummaryRefused[cIdx] = refused
		totalDelta += servedDelta + refusedDelta
		parts[cIdx] = fmt.Sprintf("%s served %d refused %d", carrier, servedDelta, refusedDelta)
	}
	if totalDelta == 0 {
		return ""
	}
	return "🌉 [extender] last minute: " + strings.Join(parts[:], " | ")
}

func (self *ExtenderServer) noteCarrierServed(carrier string) {
	now := self.refusalLogNow()
	var summaryLine string
	self.refusalLogLock.Lock()
	if self.carrierSummaryLastLog.IsZero() {
		self.carrierSummaryLastLog = now
	} else if time.Minute <= now.Sub(self.carrierSummaryLastLog) {
		summaryLine = self.flushCarrierSummaryLocked(now)
	}
	self.refusalLogLock.Unlock()
	if summaryLine != "" {
		log.Print(summaryLine)
	}
}

// noteRefusal logs a refusal at most once a minute per stage, with the number
// of refusals it stands for, so the operator sees why clients are being turned
// away without the log filling up under a bad deploy.
func (self *ExtenderServer) noteRefusal(stage string, err error) {
	self.noteCarrierRefusal("", stage, err)
}

func (self *ExtenderServer) noteCarrierRefusal(carrier string, stage string, err error) {
	now := self.refusalLogNow()
	sIdx := extenderRefusalStageIndex(stage)
	canonicalStage := extenderRefusalStageNames[sIdx]
	canonicalCarrier := ""
	cIdx, hasCarrier := extenderCarrierPortIndex(carrier)
	if hasCarrier {
		canonicalCarrier = extenderCarrierPortNames[cIdx]
	}

	var summaryLine string
	self.refusalLogLock.Lock()
	if self.carrierSummaryLastLog.IsZero() {
		self.carrierSummaryLastLog = now
	} else if time.Minute <= now.Sub(self.carrierSummaryLastLog) {
		summaryLine = self.flushCarrierSummaryLocked(now)
	}
	var state *extenderRefusalLogState
	if hasCarrier {
		state = &self.carrierRefusalLog[cIdx][sIdx]
	} else {
		state = &self.otherRefusalLog[sIdx]
	}
	state.count++
	emit := state.lastLog.IsZero() || time.Minute <= now.Sub(state.lastLog)
	count := state.count
	if emit {
		state.count = 0
		state.lastLog = now
	}
	self.refusalLogLock.Unlock()
	if summaryLine != "" {
		log.Print(summaryLine)
	}
	if !emit {
		return
	}
	log.Print(formatCarrierRefusalLogLine(canonicalCarrier, canonicalStage, count, err))
}

// extenderUsage counts requests by service and refusals by stage. Both are
// cumulative for the life of the server and safe to read while it serves.
type extenderUsage struct {
	services [extenderUsageCount]atomic.Uint64
	// served counts a request once it has passed authorization and admission and
	// the stream has been handed over. `services` cannot say that: it counts when
	// a header decodes, before the request is authorized or admitted, and its
	// `proxy` entry counts every ordinary non-extender http request.
	served          [extenderUsageCount]atomic.Uint64
	refusals        [extenderRefusalStageCount]atomic.Uint64
	carrierServed   [extenderCarrierPortCount]atomic.Uint64
	carrierRefusals [extenderCarrierPortCount][extenderRefusalStageCount]atomic.Uint64
}

func (self *extenderUsage) recordServed(index int) {
	if 0 <= index && index < extenderUsageCount {
		self.served[index].Add(1)
	}
}

func (self *extenderUsage) recordCarrierServed(carrier string) {
	if index, ok := extenderCarrierPortIndex(carrier); ok {
		self.carrierServed[index].Add(1)
	}
}

func (self *extenderUsage) recordService(index int) {
	if 0 <= index && index < extenderUsageCount {
		self.services[index].Add(1)
	}
}

// Refusal stages are bounded so a request does not allocate a counter.
var extenderRefusalStageNames = [...]string{
	"request", "header decode", "header authorization", "admission subnets",
	"admission source", "hop count", "destination authorization", "nlayer limited",
	"probe", "service", "response", "proxy name", "proxy limit", "proxy request",
	"proxy upstream", "other",
}

const extenderRefusalStageCount = 16

func extenderRefusalStageIndex(stage string) int {
	for i, name := range extenderRefusalStageNames {
		if stage == name {
			return i
		}
	}
	return extenderRefusalStageCount - 1
}

func (self *extenderUsage) recordRefusal(stage string) {
	self.refusals[extenderRefusalStageIndex(stage)].Add(1)
}

func (self *extenderUsage) recordCarrierRefusal(carrier string, stage string) {
	if cIdx, ok := extenderCarrierPortIndex(carrier); ok {
		self.carrierRefusals[cIdx][extenderRefusalStageIndex(stage)].Add(1)
	}
}

// ServiceCounts returns the per-service request counts by name.
func (self *ExtenderServer) ServiceCounts() map[string]uint64 {
	counts := map[string]uint64{}
	for index, name := range extenderUsageServiceNames {
		if count := self.usage.services[index].Load(); 0 < count {
			counts[name] = count
		}
	}
	return counts
}

// ServedCounts returns, by service name, the requests this server accepted and
// handed a stream to: authorized, admitted and answered. A request refused at any
// stage, and an ordinary web request answered by the decoy proxy, are not in it.
// It only grows, so a reader folding it into a total never sees it go down.
func (self *ExtenderServer) ServedCounts() map[string]uint64 {
	counts := map[string]uint64{}
	for index, name := range extenderUsageServiceNames {
		if count := self.usage.served[index].Load(); 0 < count {
			counts[name] = count
		}
	}
	return counts
}

// RefusalCounts returns the per-stage refusal counts by stage name.
func (self *ExtenderServer) RefusalCounts() map[string]uint64 {
	counts := map[string]uint64{}
	for index, name := range extenderRefusalStageNames {
		if count := self.usage.refusals[index].Load(); count > 0 {
			counts[name] = count
		}
	}
	return counts
}

// ExtenderCarrierStats holds cumulative served and refused request counts for one carrier.
type ExtenderCarrierStats struct {
	Served          uint64            `json:"served"`
	Refused         uint64            `json:"refused"`
	RefusalsByStage map[string]uint64 `json:"refusals_by_stage,omitempty"`
}

// CarrierServedCounts returns the cumulative served request counts by carrier name.
func (self *ExtenderServer) CarrierServedCounts() map[string]uint64 {
	counts := map[string]uint64{}
	for index, name := range extenderCarrierPortNames {
		if count := self.usage.carrierServed[index].Load(); count > 0 {
			counts[name] = count
		}
	}
	return counts
}

// CarrierRefusalCounts returns the cumulative per-stage refusal counts by carrier name.
func (self *ExtenderServer) CarrierRefusalCounts() map[string]map[string]uint64 {
	counts := map[string]map[string]uint64{}
	for cIdx, carrier := range extenderCarrierPortNames {
		var stageCounts map[string]uint64
		for sIdx, stage := range extenderRefusalStageNames {
			if count := self.usage.carrierRefusals[cIdx][sIdx].Load(); count > 0 {
				if stageCounts == nil {
					stageCounts = map[string]uint64{}
				}
				stageCounts[stage] = count
			}
		}
		if len(stageCounts) > 0 {
			counts[carrier] = stageCounts
		}
	}
	return counts
}

// CarrierStats returns the cumulative served and refused counts by carrier name.
func (self *ExtenderServer) CarrierStats() map[string]ExtenderCarrierStats {
	stats := map[string]ExtenderCarrierStats{}
	for cIdx, carrier := range extenderCarrierPortNames {
		served := self.usage.carrierServed[cIdx].Load()
		var refused uint64
		var byStage map[string]uint64
		for sIdx, stage := range extenderRefusalStageNames {
			if count := self.usage.carrierRefusals[cIdx][sIdx].Load(); count > 0 {
				refused += count
				if byStage == nil {
					byStage = map[string]uint64{}
				}
				byStage[stage] = count
			}
		}
		if served > 0 || refused > 0 {
			stats[carrier] = ExtenderCarrierStats{
				Served:          served,
				Refused:         refused,
				RefusalsByStage: byStage,
			}
		}
	}
	return stats
}

type ExtenderStats struct {
	IngressByteCount int64
	IngressReadCount int64
	EgressByteCount  int64
	EgressReadCount  int64
}

// ExtenderCarrierByteStats holds per-carrier relayed byte counters, rates and history.
type ExtenderCarrierByteStats struct {
	Carrier        string   `json:"carrier"`
	IngressBytes   uint64   `json:"ingress_bytes"`
	EgressBytes    uint64   `json:"egress_bytes"`
	RateInBps      uint64   `json:"rate_in_bps,omitempty"`
	RateOutBps     uint64   `json:"rate_out_bps,omitempty"`
	LiveConns      uint64   `json:"live_conns"`
	ConnsTotal     uint64   `json:"conns_total"`
	Minutes        []uint32 `json:"minutes"` // last 30 one-minute buckets, ingress+egress as KiB
	IngressBytesV4 uint64   `json:"ingress_bytes_v4,omitempty"`
	IngressBytesV6 uint64   `json:"ingress_bytes_v6,omitempty"`
	EgressBytesV4  uint64   `json:"egress_bytes_v4,omitempty"`
	EgressBytesV6  uint64   `json:"egress_bytes_v6,omitempty"`
	LiveConnsV4    uint64   `json:"live_conns_v4,omitempty"`
	LiveConnsV6    uint64   `json:"live_conns_v6,omitempty"`
	ConnsTotalV4   uint64   `json:"conns_total_v4,omitempty"`
	ConnsTotalV6   uint64   `json:"conns_total_v6,omitempty"`
}

// CarrierByteStats returns per-carrier byte stats for relayed traffic.
func (self *ExtenderServer) CarrierByteStats(now time.Time) map[string]ExtenderCarrierByteStats {
	stats := make(map[string]ExtenderCarrierByteStats)
	for idx, carrier := range extenderCarrierPortNames {
		ingressBytesV4 := self.ingressByteCountByCarrierV4[idx].Load()
		ingressBytesV6 := self.ingressByteCountByCarrierV6[idx].Load()
		egressBytesV4 := self.egressByteCountByCarrierV4[idx].Load()
		egressBytesV6 := self.egressByteCountByCarrierV6[idx].Load()
		liveConnsV4 := self.liveConnsByCarrierV4[idx].Load()
		liveConnsV6 := self.liveConnsByCarrierV6[idx].Load()
		connsTotalV4 := self.connsTotalByCarrierV4[idx].Load()
		connsTotalV6 := self.connsTotalByCarrierV6[idx].Load()
		// Every relayed byte and connection is counted in exactly one family, so
		// the totals are the family sums. Deriving them keeps one snapshot
		// consistent while a relay is between its aggregate and family updates.
		ingressBytes := ingressBytesV4 + ingressBytesV6 + self.ingressByteCountByCarrierUnknown[idx].Load()
		egressBytes := egressBytesV4 + egressBytesV6 + self.egressByteCountByCarrierUnknown[idx].Load()
		liveConns := liveConnsV4 + liveConnsV6 + self.liveConnsByCarrierUnknown[idx].Load()
		connsTotal := connsTotalV4 + connsTotalV6 + self.connsTotalByCarrierUnknown[idx].Load()
		carrierStats := ExtenderCarrierByteStats{
			Carrier:        carrier,
			IngressBytes:   ingressBytes,
			EgressBytes:    egressBytes,
			LiveConns:      uint64(max(0, liveConns)),
			ConnsTotal:     connsTotal,
			Minutes:        self.carrierRate.minutes(idx, extenderRateMinuteCount, now),
			IngressBytesV4: ingressBytesV4,
			IngressBytesV6: ingressBytesV6,
			EgressBytesV4:  egressBytesV4,
			EgressBytesV6:  egressBytesV6,
			LiveConnsV4:    uint64(max(0, liveConnsV4)),
			LiveConnsV6:    uint64(max(0, liveConnsV6)),
			ConnsTotalV4:   connsTotalV4,
			ConnsTotalV6:   connsTotalV6,
		}
		// fill rates using the tracker
		if self.carrierRate.haveSample {
			carrierStats.RateInBps = self.carrierRate.rateIn[idx]
			carrierStats.RateOutBps = self.carrierRate.rateOut[idx]
		}
		stats[carrier] = carrierStats
	}
	return stats
}

// SampleCarrierRates reads the cumulative per-carrier byte counters and folds
// them into the rates and the minute history. Call it on the periodic tick.
// now, when nil, is time.Now.
func (self *ExtenderServer) SampleCarrierRates(now time.Time) {
	if now.IsZero() {
		now = time.Now()
	}
	var ingress [extenderCarrierPortCount]uint64
	var egress [extenderCarrierPortCount]uint64
	for i := 0; i < extenderCarrierPortCount; i++ {
		ingress[i] = self.ingressByteCountByCarrier[i].Load()
		egress[i] = self.egressByteCountByCarrier[i].Load()
	}
	self.carrierRate.sample(now, ingress, egress)
}

// A snapshot of the relayed traffic (O1). The four counters are read
// independently, so a snapshot taken while a relay is running can hold a byte
// count of one direction from just after a read whose count it missed; the
// series that samples it reads deltas over a second and never a total that
// must agree across directions.
func (self *ExtenderServer) Stats() ExtenderStats {
	return ExtenderStats{
		IngressByteCount: self.ingressByteCount.Load(),
		IngressReadCount: self.ingressReadCount.Load(),
		EgressByteCount:  self.egressByteCount.Load(),
		EgressReadCount:  self.egressReadCount.Load(),
	}
}

// The classifications the camouflage gives a peeked ClientHello (P3).
// SpliceFallbackTerminated is the degraded tell of §3.3: splice was on but no
// borrowed target was reachable, so the connection ended without an answer. It
// is kept apart from Terminated, the Phase-A intended terminate, so a deployment
// in the degraded state is visible and never counted as camouflage coverage.
const (
	ExtenderCamouflageOutcomeAuthenticated            = "authenticated"
	ExtenderCamouflageOutcomeSpliced                  = "spliced"
	ExtenderCamouflageOutcomeTerminated               = "terminated"
	ExtenderCamouflageOutcomeSpliceFallbackTerminated = "splice_fallback_terminated"
)

// ExtenderCamouflageOutcome is what the CamouflageHandler seam reports for one
// peeked ClientHello: its sni, the alpn it offered on the wire, and how the
// camouflage classified it (P3, P4).
type ExtenderCamouflageOutcome struct {
	ServerName    string
	AlpnProtocols []string
	Outcome       string
}

// ExtenderCamouflageStats is the tcp carrier camouflage activity, cumulative
// for the life of the server and surfaced beside the admission counts (P7).
// AuthenticatedCount, SplicedCount and TerminatedCount partition the tcp
// connections the camouflage classified; the rest name the refusals and the
// failure paths. A spliced byte is never in the O1 relay counts (P10).
type ExtenderCamouflageStats struct {
	AuthenticatedCount    int64
	SplicedCount          int64
	TerminatedCount       int64
	ReplayRefusedCount    int64
	TimeWindowFailedCount int64
	SpliceDialFailedCount int64
	BorrowVerifyFailCount int64
	// splice on, no borrowed target reachable: the degraded state of §3.3, in
	// which a hello ends without an answer
	SpliceFallbackTerminatedCount int64
	// the per-borrowed-name splice load (§3.3): begins and relayed bytes since
	// the server started, so a fleet telemetry can sum one target's load across
	// extenders, which per-extender caps alone do not bound. Keyed on the
	// lower-cased borrowed name. Empty until a splice runs.
	TargetLoads map[string]ExtenderCamouflageTargetLoad
}

// ExtenderCamouflageTargetLoad is one borrowed site's cumulative splice load on
// this extender (§3.3): how many splices began to it and how many bytes were
// relayed through them, each way summed.
type ExtenderCamouflageTargetLoad struct {
	SpliceCount      int64
	RelayedByteCount int64
}

// A snapshot of the camouflage counts (P7). Each counter is read independently,
// as with Stats, so the series that samples them reads deltas and never a total
// that must agree across counters.
func (self *ExtenderServer) CamouflageStats() ExtenderCamouflageStats {
	return ExtenderCamouflageStats{
		AuthenticatedCount:    self.camouflageAuthenticatedCount.Load(),
		SplicedCount:          self.camouflageSplicedCount.Load(),
		TerminatedCount:       self.camouflageTerminatedCount.Load(),
		ReplayRefusedCount:    self.camouflageReplayRefusedCount.Load(),
		TimeWindowFailedCount: self.camouflageTimeWindowFailedCount.Load(),
		SpliceDialFailedCount: self.camouflageSpliceDialFailedCount.Load(),
		BorrowVerifyFailCount: self.camouflageBorrowVerifyFailCount.Load(),

		SpliceFallbackTerminatedCount: self.camouflageSpliceFallbackTerminatedCount.Load(),
		TargetLoads:                   self.camouflageTargetLoads(),
	}
}

// The per-borrowed-name splice load, empty when the server has no camouflage or
// nothing has been spliced yet.
func (self *ExtenderServer) camouflageTargetLoads() map[string]ExtenderCamouflageTargetLoad {
	if self.camouflage == nil {
		return map[string]ExtenderCamouflageTargetLoad{}
	}
	return self.camouflage.targetLoads()
}

// SetCamouflageSplice flips the runtime splice posture (EXTENDER-UPDATE2 §3.3):
// on moves the cohort to Phase B, off rolls it back to Phase A. It takes effect
// for connections accepted after it returns; splices already relaying keep
// running. It does nothing structural when camouflage is off — the posture is
// read only while CamouflageEnabled — but the value is retained. Once called,
// the posture no longer follows the ExtenderCamouflageSplice setting.
func (self *ExtenderServer) SetCamouflageSplice(on bool) {
	if on {
		self.camouflageSpliceOverride.Store(extenderCamouflageSpliceOverrideOn)
	} else {
		self.camouflageSpliceOverride.Store(extenderCamouflageSpliceOverrideOff)
	}
}

// The values of the runtime splice posture (camouflageSpliceOverride).
const (
	// follow the ExtenderCamouflageSplice setting
	extenderCamouflageSpliceFollowSetting int32 = iota
	extenderCamouflageSpliceOverrideOn
	extenderCamouflageSpliceOverrideOff
)

// CamouflageSplice reports the current runtime splice posture: the one
// SetCamouflageSplice set, else the ExtenderCamouflageSplice setting.
func (self *ExtenderServer) CamouflageSplice() bool {
	switch self.camouflageSpliceOverride.Load() {
	case extenderCamouflageSpliceOverrideOn:
		return true
	case extenderCamouflageSpliceOverrideOff:
		return false
	default:
		return self.settings.ExtenderCamouflageSplice
	}
}

// Whether the splice admits a hello now (EXTENDER-UPDATE2 §3.2, §3.3): the
// runtime posture is on and the optional record gate, when set, allows it.
func (self *ExtenderServer) camouflageSpliceEnabled() bool {
	if !self.CamouflageSplice() {
		return false
	}
	if gate := self.settings.CamouflageSpliceGate; gate != nil {
		return gate()
	}
	return true
}

// The phases of the camouflage a deployment is in (EXTENDER-UPDATE2 §3.2, §3.3).
const (
	// camouflage off, or no identity key: legacy posture, no authenticated path
	ExtenderCamouflagePhaseOff = "off"
	// authenticated hellos recognized, unauthenticated hellos terminated
	ExtenderCamouflagePhaseAuthenticatedRollout = "authenticated_rollout"
	// splicing unauthenticated hellos to borrowed sites
	ExtenderCamouflagePhaseSplicePilot = "splice_pilot"
)

// ExtenderCamouflageStatus is whether this extender actually provides camouflage
// coverage right now (EXTENDER-UPDATE2 §3.3). Covered is true only in the splice
// pilot with verified borrowed targets and no running degraded fallback; it is
// deliberately conservative, so a degraded deployment is never reported as
// successful coverage.
type ExtenderCamouflageStatus struct {
	// off, authenticated_rollout or splice_pilot
	Phase string
	// whether the server publishes a camouflage key and recognizes tags
	Enabled bool
	// the runtime splice posture
	SpliceOn bool
	// whether the record gate (CamouflageSpliceGate), if set, currently allows
	// the splice
	SpliceGateOpen bool
	// borrowed names verified and available to splice to
	VerifiedTargetCount int
	// splice was on but a hello found no reachable target and was ended
	SpliceFallbackTerminatedCount int64
	// splice-target dial failures
	SpliceDialFailedCount int64
	// the honest answer: does this extender currently present real-site
	// behavior to a prober. False whenever it is not in the splice pilot, has
	// no verified target, or has fallen back to terminate.
	Covered bool
	// why Covered is false, for status and telemetry
	DegradedReason string
}

// The degraded reasons of ExtenderCamouflageStatus.
const (
	ExtenderCamouflageDegradedNone             = ""
	ExtenderCamouflageDegradedCamouflageOff    = "camouflage_off"
	ExtenderCamouflageDegradedSpliceOff        = "splice_off"
	ExtenderCamouflageDegradedGateClosed       = "splice_gate_closed"
	ExtenderCamouflageDegradedNoVerifiedTarget = "no_verified_target"
	ExtenderCamouflageDegradedFallbackActive   = "splice_fallback_active"
	// the splice runs, but a role found a name this extender's supported
	// clients select that it did not verify, or a list that is unmeasured or
	// past its maximum age (connect.ExtenderCamouflageCoverage): a prober
	// replaying that name is substituted, which is degraded, not coverage
	ExtenderCamouflageDegradedCoverageIncomplete = "coverage_incomplete"
)

// CamouflageStatus reports whether this extender provides camouflage coverage
// now (§3.3). A deployment with splice on but no reachable target, which ends
// its hellos without an answer, is reported degraded, never as coverage. An
// enabled extender with no verified name says so in every posture: that is what
// stands between it and coverage whatever the posture and the gate say, and a
// role's gate is closed because of it (it publishes no key without a name).
func (self *ExtenderServer) CamouflageStatus() ExtenderCamouflageStatus {
	enabled := self.camouflage != nil && self.settings.CamouflageEnabled && self.camouflage.staticPrivateKey != nil
	spliceOn := self.CamouflageSplice()
	gateOpen := true
	if gate := self.settings.CamouflageSpliceGate; gate != nil {
		gateOpen = gate()
	}
	status := ExtenderCamouflageStatus{
		Enabled:                       enabled,
		SpliceOn:                      spliceOn,
		SpliceGateOpen:                gateOpen,
		SpliceFallbackTerminatedCount: self.camouflageSpliceFallbackTerminatedCount.Load(),
		SpliceDialFailedCount:         self.camouflageSpliceDialFailedCount.Load(),
	}
	coverageIncomplete := false
	if self.camouflage != nil {
		status.VerifiedTargetCount = self.camouflage.verifiedTargetCount()
		coverageIncomplete = self.camouflage.isCoverageIncomplete()
	}
	switch {
	case !enabled:
		status.Phase = ExtenderCamouflagePhaseOff
	case !spliceOn || !gateOpen:
		status.Phase = ExtenderCamouflagePhaseAuthenticatedRollout
	default:
		status.Phase = ExtenderCamouflagePhaseSplicePilot
	}
	switch {
	case !enabled:
		status.DegradedReason = ExtenderCamouflageDegradedCamouflageOff
	case status.VerifiedTargetCount == 0:
		status.DegradedReason = ExtenderCamouflageDegradedNoVerifiedTarget
	case !spliceOn:
		status.DegradedReason = ExtenderCamouflageDegradedSpliceOff
	case !gateOpen:
		status.DegradedReason = ExtenderCamouflageDegradedGateClosed
	case 0 < status.SpliceFallbackTerminatedCount:
		status.DegradedReason = ExtenderCamouflageDegradedFallbackActive
	case coverageIncomplete:
		status.DegradedReason = ExtenderCamouflageDegradedCoverageIncomplete
	default:
		status.Covered = true
	}
	return status
}

// RealityPublicKey is the 32-byte X25519 static public key the record publishes
// (P1, P6), derived from the identity seed, or nil when the extender has no
// identity key or camouflage is off. The record builder and the activation read
// it from here so the published key always matches the key the server opens
// tags under.
func (self *ExtenderServer) RealityPublicKey() []byte {
	if self.camouflage == nil || !self.settings.CamouflageEnabled {
		return nil
	}
	return self.camouflage.StaticPublicKey()
}

func (self *ExtenderServer) refuseV1(ctx context.Context, stage string, err error) {
	carrier := extenderContextCarrier(ctx)
	if carrier == "" {
		carrier = ExtenderCarrierTcp443
	}
	self.usage.recordRefusal(stage)
	self.usage.recordCarrierRefusal(carrier, stage)
	self.noteCarrierRefusal(carrier, stage, extenderErrorClass(err))
	self.reportError(stage, err)
}

// HandleExtenderConnection terminates the outer tls of one tcp connection and
// serves whatever is inside: the v1 framing, or an http request that carries
// the extender header. The connection is closed when this returns.
func (self *ExtenderServer) HandleExtenderConnection(ctx context.Context, conn net.Conn) {
	if extenderContextCarrier(ctx) == "" {
		ctx = withExtenderCarrier(ctx, ExtenderCarrierTcp443)
	}
	handleCtx, handleCancel := context.WithCancel(ctx)
	defer handleCancel()

	defer conn.Close()
	handleCtx, conn = self.countClientConn(handleCtx, conn)

	if self.certificatesErr != nil {
		self.reportError("certificates", self.certificatesErr)
		return
	}

	// the camouflage peek classifies the raw ClientHello in front of tls.Server
	// (P3): an authenticated hello is terminated with http/1.1 alone (P4), an
	// unauthenticated hello is spliced to the real borrowed site in splice mode
	// (and the connection is then already handled) or terminated as today. With
	// camouflage off it returns the connection unchanged.
	headerDeadline := time.Now().Add(self.settings.HeaderTimeout)
	termConn, authenticated, handled := self.camouflageDemultiplex(handleCtx, conn, &headerDeadline)
	if handled {
		return
	}

	tlsConfig := &tls.Config{
		// never an identity leaf for a measurement name, even for a hello the
		// peek could not read (lag.dev/PLAN.md M1)
		GetCertificate: self.carrierCertificate,
		// a prober that asks for h2 gets it (A3); the extender's own client
		// offers no alpn, so it negotiates http/1.1
		NextProtos: []string{"h2", "http/1.1"},
	}
	if authenticated {
		// the authenticated path offers http/1.1 alone, so a faithful Chrome
		// hello that offered {h2,http/1.1} negotiates http/1.1 and the choice is
		// not on the wire (P4)
		tlsConfig.NextProtos = []string{"http/1.1"}
	}
	clientConn := tls.Server(termConn, tlsConfig)
	defer clientConn.Close()

	// one budget covers the hello, the handshake and the request that follows (A9)
	clientConn.SetDeadline(headerDeadline)
	err := clientConn.HandshakeContext(handleCtx)
	if err != nil {
		self.reportError("outer TLS handshake", err)
		return
	}

	// the terminated connection is the only place the requested name survives:
	// what the http server serves from here is no longer a *tls.Conn (A3, A5)
	connectionState := clientConn.ConnectionState()
	self.serveTerminatedConnection(
		handleCtx,
		handleCancel,
		clientConn,
		connectionState.ServerName,
		connectionState.NegotiatedProtocol,
	)
}

// HandleWebRtcExtenderStream serves one stream of the peer-to-peer webrtc
// carrier (EXTENDER.md S), which is connect.WebRtcExtenderStreamHandler. The
// data channel is already authenticated dtls, so there is no outer handshake:
// the stream is served exactly as a terminated tcp connection is, from the
// first bytes, under the same connection accounting, admission and
// interruption at Close (A9, A12). Synchronous: the carrier owns the
// goroutine and releases the peer connection when this returns.
func (self *ExtenderServer) HandleWebRtcExtenderStream(ctx context.Context, conn net.Conn) {
	if self.closedAtAccept(conn.RemoteAddr()) {
		// a subnet past its refusals is not worth serving (A12)
		conn.Close()
		return
	}
	if !self.beginConnection(conn.RemoteAddr()) {
		conn.Close()
		return
	}
	ownedConnection := &extenderOwnedConnection{connection: conn}
	self.stateLock.Lock()
	if self.closing {
		self.stateLock.Unlock()
		self.endConnection(conn.RemoteAddr())
		conn.Close()
		return
	}
	self.connections[ownedConnection] = true
	self.workers.Add(1)
	self.stateLock.Unlock()
	defer func() {
		self.stateLock.Lock()
		delete(self.connections, ownedConnection)
		self.stateLock.Unlock()
		self.endConnection(conn.RemoteAddr())
		self.workers.Done()
	}()

	// named so the carrier counters count the stream as webrtc
	handleCtx, handleCancel := context.WithCancel(withExtenderCarrier(ctx, connect.ExtenderCarrierWebRtc))
	defer handleCancel()
	defer conn.Close()
	handleCtx, conn = self.countClientConn(handleCtx, conn)
	// the carrier has no name and negotiates no protocol: http/1.1, the one
	// the extender's own client speaks (A3)
	conn.SetDeadline(time.Now().Add(self.settings.HeaderTimeout))
	self.serveTerminatedConnection(handleCtx, handleCancel, conn, "", "")
}

// Serves one terminated stream from its first bytes: a v1 length-prefixed
// header, else the http server (A3). The stream's deadline is the header
// budget on entry (A9) and is cleared once the request is known to be http,
// whose server keeps its own. serverName is the requested name of a tls
// carrier, empty on the webrtc carrier; negotiatedProtocol selects h2.
func (self *ExtenderServer) serveTerminatedConnection(
	ctx context.Context,
	cancel context.CancelFunc,
	clientConn net.Conn,
	serverName string,
	negotiatedProtocol string,
) {
	initialBytes := make([]byte, 4)
	for i := 0; i < len(initialBytes); {
		n, err := clientConn.Read(initialBytes[i:])
		i += n
		if err != nil {
			self.reportError("header length", err)
			return
		}
	}

	headerByteCount := int(binary.BigEndian.Uint32(initialBytes))
	if headerByteCount <= connect.ExtenderMaxHeaderByteCount {
		// v1: a length-prefixed header and no response frame. No http method
		// and no tls record begins with such a length.
		self.handleV1Connection(ctx, cancel, clientConn, headerByteCount)
		return
	}

	if err := clientConn.SetDeadline(time.Time{}); err != nil {
		self.reportError("header length", err)
		return
	}
	requestConn := newConnWithInitialBytesAndCarrier(clientConn, initialBytes, serverName, extenderContextCarrier(ctx))
	requestConn.clientBytes = extenderContextClientBytes(ctx)
	self.serveHttpConnection(ctx, requestConn, negotiatedProtocol)
}

// Serves one terminated connection with the http server. h2 is dispatched
// directly because the connection is no longer the *tls.Conn the alpn hook of
// net/http requires: the carrier has already read its first bytes.
func (self *ExtenderServer) serveHttpConnection(
	ctx context.Context,
	requestConn *connWithInitialBytes,
	negotiatedProtocol string,
) {
	if negotiatedProtocol == http2.NextProtoTLS {
		// h2 never reaches the ConnContext of the http server, so the request
		// context is built here instead
		self.http2Server.ServeConn(requestConn, &http2.ServeConnOpts{
			Context:    newExtenderRequestContextWithCarrier(ctx, requestConn.serverName, requestConn.carrier),
			BaseConfig: self.httpServer,
			Handler:    self.httpServer.Handler,
		})
		return
	}

	listener := newSingleConnListener(requestConn, requestConn.LocalAddr())
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		self.httpServer.Serve(listener)
	}()
	select {
	case <-requestConn.Closed():
	case <-ctx.Done():
	}
	listener.Close()
	<-serveDone
}

// The v1 path: the header length has already been read. There is no response
// frame and no service, exactly as the first release. The header is read under
// the header budget the connection already has (A9): a deadline set per read
// would let a client that sends one byte at a time hold the connection.
func (self *ExtenderServer) handleV1Connection(
	ctx context.Context,
	cancel context.CancelFunc,
	clientConn net.Conn,
	headerByteCount int,
) {
	headerBytes := make([]byte, headerByteCount)
	for i := 0; i < headerByteCount; {
		n, err := clientConn.Read(headerBytes[i:headerByteCount])
		i += n
		if err != nil {
			self.reportError("header body", err)
			return
		}
	}

	header := &protocol.ExtenderHeader{}
	if err := proto.Unmarshal(headerBytes, header); err != nil {
		self.refuseV1(ctx, "header decode", extenderFixedError("the extender header does not parse"))
		return
	}
	// a v1 header is always a forward
	extenderContextClientBytes(ctx).setService(self.byteService(connect.ExtenderServiceForward))

	if !self.IsAllowedSecret(header) {
		self.refuseV1(ctx, "header authorization", extenderFixedError("secret signature is not allowed"))
		return
	}
	// a v1 header is an action like any other (A12), refused by the close
	// since v1 has no status to answer with
	if limit, _ := self.admitAction(remoteAddressString(clientConn.RemoteAddr()), 0 < len(self.allowedSecrets)); limit != extenderAdmitted {
		self.refuseV1(ctx, extenderAdmissionStage(limit), extenderFixedError("the source is over its admission limit"))
		return
	}
	// v1 has no refusal but the close, and a v1 header is always a forward
	if err := self.checkNLayerDepth(header); err != nil {
		self.refuseV1(ctx, "hop count", err)
		return
	}
	if !self.IsAllowedHost(header.DestinationHost) {
		self.refuseV1(ctx, "destination authorization", extenderFixedError("the destination host is not allowed"))
		return
	}
	if self.settings.HeaderHandler != nil {
		self.settings.HeaderHandler(header)
	}
	// authorized, admitted and allowed: a v1 forward counts as served here
	// v1 has no service field that means anything: every accepted header is a forward
	self.usage.recordServed(extenderUsageForward)
	carrier := extenderContextCarrier(ctx)
	if carrier == "" {
		carrier = ExtenderCarrierTcp443
	}
	self.usage.recordCarrierServed(carrier)
	self.noteCarrierServed(carrier)

	if 0 < len(self.nlayerHops) {
		// an NLayer extender relays the inner stream to another extender,
		// datagram framing and all (A11)
		if err := clientConn.SetDeadline(time.Time{}); err != nil {
			self.reportError("relay", err)
			return
		}
		self.serveNLayer(ctx, cancel, clientConn, remoteAddressString(clientConn.RemoteAddr()), header)
		return
	}

	if header.Datagram {
		// The carrier stays one reliable byte stream; the datagrams framed on
		// it become real udp packets here. This is the only way quic reaches a
		// destination through an extender: the inner tls is opaque to us, so
		// there is nothing to reframe and the boundaries have to be carried
		// explicitly.
		if err := clientConn.SetDeadline(time.Time{}); err != nil {
			self.reportError("relay", err)
			return
		}
		self.relayDatagram(ctx, cancel, clientConn, header)
		return
	}

	forwardConn, err := self.dialForward(ctx, remoteAddressString(clientConn.RemoteAddr()), header)
	if err != nil {
		return
	}
	defer forwardConn.Close()

	if err := clientConn.SetDeadline(time.Time{}); err != nil {
		self.reportError("relay", err)
		return
	}
	self.relay(ctx, cancel, clientConn, forwardConn)
}

// Dials the destination on the family of the client's outer socket (A7), so
// name resolution yields only that family and a destination without an
// address of it fails here rather than crossing families.
func (self *ExtenderServer) dialForward(
	ctx context.Context,
	clientAddress string,
	header *protocol.ExtenderHeader,
) (net.Conn, error) {
	forwardConn, err := self.dialContext()(ctx, forwardNetwork(clientAddress), net.JoinHostPort(
		header.DestinationHost,
		fmt.Sprintf("%d", header.DestinationPort),
	))
	if err != nil {
		// Ownership transfers for every non-nil callback result, even when
		// the callback also returns an error.
		if forwardConn != nil {
			forwardConn.Close()
		}
		self.reportError(ExtenderErrorStageForwardDial, err)
		return nil, err
	}
	if forwardConn == nil {
		err = fmt.Errorf("forward dial returned nil connection")
		self.reportError(ExtenderErrorStageForwardDial, err)
		return nil, err
	}
	return self.countOutboundConn(extenderByteForward, forwardConn), nil
}

// The egress of this extender: the configured seam, or the forward dialer.
// The forward and the reverse proxy share it, so a test that injects one
// observes both (A5, A7).
func (self *ExtenderServer) dialContext() connect.DialContextFunction {
	if self.settings.DialContext != nil {
		return self.settings.DialContext
	}
	return self.forwardDialer.DialContext
}

// The dial network of the family of the client's outer socket. An address with
// no family, such as an in-memory pipe, keeps the unnarrowed network.
func forwardNetwork(clientAddress string) string {
	host := clientAddress
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return "tcp"
	}
	if addr.Is4() || addr.Is4In6() {
		return "tcp4"
	}
	return "tcp6"
}

// clientAddressFamily returns "v4" or "v6" for the given client address.
func clientAddressFamily(clientAddress string) string {
	host := clientAddress
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return "v4"
	}
	if addr.Is4() || addr.Is4In6() {
		return "v4"
	}
	return "v6"
}

// Copies both directions until either ends, then releases both connections.
func (self *ExtenderServer) relay(
	ctx context.Context,
	cancel context.CancelFunc,
	clientConn net.Conn,
	forwardConn net.Conn,
) {
	family := relayFamily(ctx, remoteAddressString(clientConn.RemoteAddr()))
	self.noteRelayedConnOpen(ctx, family)
	defer self.noteRelayedConnClose(ctx, family)

	var relayWorkers sync.WaitGroup
	relayWorkers.Add(2)
	go connect.HandleError(func() {
		defer relayWorkers.Done()
		// read packet from clientConn, write to forwardConn
		defer cancel()

		buffer := make([]byte, 4096)

		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			clientConn.SetReadDeadline(time.Now().Add(self.settings.ReadTimeout))
			n, err := clientConn.Read(buffer)
			if n > 0 {
				// the ingress of O1, counted before the write so a client that
				// has seen the round trip has seen the count
				self.ingressByteCount.Add(int64(n))
				self.ingressReadCount.Add(1)

				self.noteRelayedIngress(ctx, family, n)

				forwardConn.SetWriteDeadline(time.Now().Add(self.settings.WriteTimeout))
				toWrite := buffer[0:n]
				for len(toWrite) > 0 {
					nw, werr := forwardConn.Write(toWrite)
					if nw > 0 {
						toWrite = toWrite[nw:]
					}
					if werr != nil {
						return
					}
				}
			}
			if err != nil {
				return
			}
		}
	}, cancel)

	go connect.HandleError(func() {
		defer relayWorkers.Done()
		// read packet from forwardConn, write to clientConn
		defer cancel()

		buffer := make([]byte, 4096)

		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			forwardConn.SetReadDeadline(time.Now().Add(self.settings.ReadTimeout))
			n, err := forwardConn.Read(buffer)
			if n > 0 {
				// the egress of O1
				self.egressByteCount.Add(int64(n))
				self.egressReadCount.Add(1)

				self.noteRelayedEgress(ctx, family, n)

				clientConn.SetWriteDeadline(time.Now().Add(self.settings.WriteTimeout))
				toWrite := buffer[0:n]
				for len(toWrite) > 0 {
					nw, werr := clientConn.Write(toWrite)
					if nw > 0 {
						toWrite = toWrite[nw:]
					}
					if werr != nil {
						return
					}
				}
			}
			if err != nil {
				return
			}
		}
	}, cancel)

	select {
	case <-ctx.Done():
	}
	clientConn.Close()
	forwardConn.Close()
	relayWorkers.Wait()
}

func guessOrganizationName(host string) string {

	// FIXME bringyour api for organization name
	/* For the following hostname, tell me your best guess at the organization name. Only list the full organization name and nothing else. The hostname: yandex.ru
	 */

	// FIXME
	return host
}

// https://github.com/AGWA/tlshacks/blob/main/client_hello.go
// https://pkg.go.dev/crypto/tls#ClientHelloInfo
// https://www.agwa.name/blog/post/parsing_tls_client_hello_with_cryptobyte

// client issues tls connect to for a spoof name and ip:port, and does not check the tls cert
// on top of that connection, sends a header (protocol/extender) that lists the upstream host
// and then makes a tls connection through that
