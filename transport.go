package connect

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	// "runtime/debug"

	"maps"

	"github.com/gorilla/websocket"
	quic "github.com/quic-go/quic-go"

	"github.com/urnetwork/connect/protocol"
)

// note that it is possible to have multiple transports for the same client destination
// e.g. platform, p2p, and a bunch of extenders

// extenders are identified and credited with the platform by ip address
// they forward to a special port, 8443, that whitelists their ip without rate limiting
// when an extender gets an http message from a client, it always connects tcp to connect.bringyour.com:8443
// appends the proxy protocol headers, and then forwards the bytes from the client
// https://docs.nginx.com/nginx/admin-guide/load-balancer/using-proxy-protocol/
// rate limit using $proxy_protocol_addr https://www.nginx.com/blog/rate-limiting-nginx/
// add the source ip as the X-Extender header

// the transport attempts to upgrade from http1 to http3
// versus the h1 transport, h3 is:
// - more cpu efficient.
//   The quic stream does not need to mask/unmask each byte before TLS.
// - better throughput on poor networks.
//   quic optimizes congestion control to better handle poor network conditions.
// However, h3 is not available in all locations due to dpi/filtering.
// When available, it takes precedence over the default transport.

// packet translation mode gives options for how udp packets are formed on the wire
// We include options here that are known to help with availability

// When packet translation is set, the upgrade mode must be h3 only

// 1: initial version
// 2: latency and speed test support
const TransportVersion = 2

// turn this on to be extra careful about returning all messages
// note we don't run this because it's most efficient to let the gc handle some infrequent orphaned messages
const DebugCloseSend = false

// The platform WebSocket writer combines only messages already waiting on its
// bounded route. ACK-sized traffic may drain thirty-two at once; ordinary data
// stops once the batch has reached 12 KiB, so one complete ordinary <=4-KiB H1
// data message fits the existing 16-KiB coalescer. A larger handshake carrier
// may make the bounded wrapper flush its prefix before the batch ends. A
// dedicated ACK lane may consume at most eight ready slots before one ready
// ordinary packet gets a turn. The writer then starts another ACK burst and
// repeats both bursts inside the same nonblocking physical flush. If either
// lane is empty, the other drains without an artificial flush boundary. This
// changes neither storage nor sparse latency and prevents Transfer feedback
// from starving inner TCP ACKs or request data during a sustained download.
const platformWebSocketWriteBatchMaxMessages = 32
const platformWebSocketWriteBatchDrainByteCount = 12 * 1024
const platformWebSocketAckPriorityBurstMaxMessages = 8

func platformWebSocketWriteBatchCanDrain(
	messageCount int,
	messageByteCount int,
) bool {
	return messageCount < platformWebSocketWriteBatchMaxMessages &&
		messageByteCount < platformWebSocketWriteBatchDrainByteCount
}

func platformWebSocketWriteBatchNextReady(
	ackPrioritySend <-chan []byte,
	send <-chan []byte,
	priorityMessageCount int,
) (
	message []byte,
	priority bool,
	sendOpen bool,
	ready bool,
) {
	// Once the ACK quantum is consumed, give already-ready ordinary work the
	// first look. If none exists, keep draining ready ACKs into this same
	// physical write rather than flushing a partial batch. The caller resets
	// priorityMessageCount after an ordinary selection, producing repeated
	// <=8 ACK / 1 ordinary-packet bursts while both sources remain continuously
	// ready. The enclosing writer keeps those bursts in one bulk flush.
	if platformWebSocketAckPriorityBurstMaxMessages <= priorityMessageCount {
		select {
		case message, sendOpen = <-send:
			return message, false, sendOpen, true
		default:
		}
	}
	if ackPrioritySend != nil {
		select {
		case message = <-ackPrioritySend:
			return message, true, true, true
		default:
		}
	}
	select {
	case message, sendOpen = <-send:
		return message, false, sendOpen, true
	default:
		return nil, false, true, false
	}
}

const (
	platformH3WriteBatchMaxMessageCount = 16
	platformH3WriteBatchMaxByteCount    = 64 * 1024
	// The pump host of every build before WhodisDnsPumpHost.
	LegacyDnsPumpHost = "whodis.bringyour.com"
	// The whodis domain's pump host.
	WhodisDnsPumpHost = "whodis.ww.dev"
	// The pump host clients dial. Staged on LegacyDnsPumpHost with
	// DefaultDnsTld (whodis deploy order, step 1).
	DefaultDnsPumpHost = LegacyDnsPumpHost
)

// Whether the host is one of the operator's live public pump hosts.
func publicDnsPumpHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	return host == LegacyDnsPumpHost || host == WhodisDnsPumpHost
}

func transportTypeFromMode(mode TransportMode) TransportType {
	switch mode {
	case TransportModeH3:
		return TransportTypeH3
	case TransportModeH1:
		return TransportTypeH1
	case TransportModeH3Dns:
		return TransportTypeH3Dns
	case TransportModeH3DnsPump:
		return TransportTypeH3DnsPump
	default:
		return TransportTypeUnknown
	}
}

type TransportControl = byte

const (
	TransportControlSpeedStart TransportControl = 1
	TransportControlSpeedStop  TransportControl = 2
	// the platform is closing the connection: the 5-byte h1 control carries a
	// big-endian uint32 close reason (transport_client_limit.go)
	TransportControlClose TransportControl = 3
)

type TransportMode string

// in order of increasing preference
const (
	// start all modes in skewed parallel and choose the best one
	TransportModeAuto      TransportMode = "auto"
	TransportModeH3DnsPump TransportMode = "h3dnspump"
	TransportModeH3Dns     TransportMode = "h3dns"
	TransportModeH3        TransportMode = "h3"
	TransportModeH1        TransportMode = "h1"
	TransportModeNone      TransportMode = ""
)

// DefaultTransportModePreferences returns the production Auto policy. Lower
// numbers are preferred. H1 is deliberately the primary carrier while H3
// remains a direct fallback for paths where H1 is unavailable. Explicit H3
// selection bypasses this Auto ordering. DNS and DNS pump are progressively
// lower availability fallbacks.
func DefaultTransportModePreferences() map[TransportMode]int {
	return map[TransportMode]int{
		TransportModeH1: 1,
		TransportModeH3: 2,

		TransportModeH3Dns:     3,
		TransportModeH3DnsPump: 4,
	}
}

func normalizeTransportModePreferences(preferences map[TransportMode]int) map[TransportMode]int {
	if preferences == nil {
		return DefaultTransportModePreferences()
	}
	normalized := map[TransportMode]int{}
	for mode, priority := range preferences {
		switch mode {
		case TransportModeH3, TransportModeH1, TransportModeH3Dns, TransportModeH3DnsPump:
			if 0 < priority {
				normalized[mode] = priority
			}
		}
	}
	if len(normalized) == 0 {
		return DefaultTransportModePreferences()
	}
	return normalized
}

// PlatformTransportReceiveModeStatsSnapshot is one lock-free view of complete
// Transfer-frame messages encountering a full platform receive route. Bytes
// are the complete message bytes read from the carrier. QueueDrop is
// application-level loss returned to Transfer recovery; QueueBackpressure is
// reliable-carrier ownership retained while waiting for bounded route space.
type PlatformTransportReceiveModeStatsSnapshot struct {
	QueueDropMessageCount         uint64
	QueueDropByteCount            uint64
	QueueBackpressureMessageCount uint64
	QueueBackpressureByteCount    uint64
}

// PlatformTransportReceiveStatsSnapshot keeps the carrier mode visible: DNS
// translation and direct QUIC can behave very differently on a constrained
// cellular path even though both ultimately use the H3 reader.
type PlatformTransportReceiveStatsSnapshot struct {
	H1                    PlatformTransportReceiveModeStatsSnapshot
	H3                    PlatformTransportReceiveModeStatsSnapshot
	H3Dns                 PlatformTransportReceiveModeStatsSnapshot
	H3DnsPump             PlatformTransportReceiveModeStatsSnapshot
	H1ControlRefusalCount uint64
	H1ControlRefusalBytes uint64
}

type platformTransportReceiveModeStats struct {
	queueDropMessageCount         atomic.Uint64
	queueDropByteCount            atomic.Uint64
	queueBackpressureMessageCount atomic.Uint64
	queueBackpressureByteCount    atomic.Uint64
}

func (self *platformTransportReceiveModeStats) snapshot() PlatformTransportReceiveModeStatsSnapshot {
	return PlatformTransportReceiveModeStatsSnapshot{
		QueueDropMessageCount:         self.queueDropMessageCount.Load(),
		QueueDropByteCount:            self.queueDropByteCount.Load(),
		QueueBackpressureMessageCount: self.queueBackpressureMessageCount.Load(),
		QueueBackpressureByteCount:    self.queueBackpressureByteCount.Load(),
	}
}

// PlatformTransportReceiveStats is shared by every reconnect generation of
// one PlatformTransport. All counters are monotonic and add no receive-path
// lock or observer callback.
type PlatformTransportReceiveStats struct {
	h1                    platformTransportReceiveModeStats
	h3                    platformTransportReceiveModeStats
	h3Dns                 platformTransportReceiveModeStats
	h3DnsPump             platformTransportReceiveModeStats
	h1ControlRefusalCount atomic.Uint64
	h1ControlRefusalBytes atomic.Uint64
}

func (self *PlatformTransportReceiveStats) mode(mode TransportMode) *platformTransportReceiveModeStats {
	if self == nil {
		return nil
	}
	switch mode {
	case TransportModeH1:
		return &self.h1
	case TransportModeH3:
		return &self.h3
	case TransportModeH3Dns:
		return &self.h3Dns
	case TransportModeH3DnsPump:
		return &self.h3DnsPump
	default:
		return nil
	}
}

func (self *PlatformTransportReceiveStats) recordQueueDrop(mode TransportMode, byteCount int) {
	if counters := self.mode(mode); counters != nil {
		counters.queueDropMessageCount.Add(1)
		counters.queueDropByteCount.Add(uint64(max(0, byteCount)))
	}
}

func (self *PlatformTransportReceiveStats) recordQueueBackpressure(
	mode TransportMode,
	byteCount int,
) {
	if counters := self.mode(mode); counters != nil {
		counters.queueBackpressureMessageCount.Add(1)
		counters.queueBackpressureByteCount.Add(uint64(max(0, byteCount)))
	}
}

func (self *PlatformTransportReceiveStats) recordH1ControlRefusal(byteCount int) {
	if self == nil {
		return
	}
	self.h1ControlRefusalCount.Add(1)
	self.h1ControlRefusalBytes.Add(uint64(max(0, byteCount)))
}

func (self *PlatformTransportReceiveStats) Snapshot() PlatformTransportReceiveStatsSnapshot {
	if self == nil {
		return PlatformTransportReceiveStatsSnapshot{}
	}
	return PlatformTransportReceiveStatsSnapshot{
		H1:                    self.h1.snapshot(),
		H3:                    self.h3.snapshot(),
		H3Dns:                 self.h3Dns.snapshot(),
		H3DnsPump:             self.h3DnsPump.snapshot(),
		H1ControlRefusalCount: self.h1ControlRefusalCount.Load(),
		H1ControlRefusalBytes: self.h1ControlRefusalBytes.Load(),
	}
}

type pooledReceiveOfferResult uint8

const (
	pooledReceiveOfferDelivered pooledReceiveOfferResult = iota
	pooledReceiveOfferFull
	pooledReceiveOfferDone
)

// tryOfferPooledReceive is the common carrier-reader handoff. It never waits;
// the caller retains ownership unless delivery succeeds.
func tryOfferPooledReceive(
	done <-chan struct{},
	destination chan<- []byte,
	message []byte,
) pooledReceiveOfferResult {
	select {
	case <-done:
		return pooledReceiveOfferDone
	default:
	}
	select {
	case <-done:
		return pooledReceiveOfferDone
	case destination <- message:
		return pooledReceiveOfferDelivered
	default:
		return pooledReceiveOfferFull
	}
}

type ClientAuth struct {
	ClientInfo         ClientInfo
	StreamLeaseVersion uint32
	ByJwt              string
	// ClientId Id
	InstanceId Id
	AppVersion string
	// ProvideIntent declares that the client intends to provide publicly, so
	// the platform judges it as a provider instead of counting it toward the
	// network's client limit (transport_provide_intent.go). A connection
	// carries the value of the auth generation it dialed with.
	ProvideIntent bool
}

func (self *ClientAuth) ClientId() (Id, error) {
	byJwt, err := ParseByJwtUnverified(self.ByJwt)
	if err != nil {
		return Id{}, err
	}
	return byJwt.ClientId, nil
}

// Throttles for the log lines that flood during a control-API outage. Each is
// package-level because the flood is across every transport and sequence at
// once, not within one of them — a per-instance limiter would still emit once
// per client per interval, which on a provider with thousands of clients is not
// a limit at all. See logThrottle in log_throttle.go.
var (
	authErrThrottle  = newLogThrottle(time.Minute)
	writeErrThrottle = newLogThrottle(time.Minute)
)

// shouldLogAuthErr reports whether an authentication error should be logged and returns the throttle state.
func shouldLogAuthErr() (bool, int64) { return authErrThrottle.Allow(time.Now()) }

// logAuthError logs a failed dial of one of this transport's modes, throttled
// at INFO across every transport (shouldLogAuthErr) and every attempt at
// V(1). The line names the mode and a pinned transport's family, and the
// causes an exhausted strategy retained (httpRequestErrorWithCauses), which
// its own message does not: which leg failed, and why.
func (self *PlatformTransport) logAuthError(clientId Id, mode TransportMode, err error) {
	leg := string(mode)
	if self.pinned() {
		leg = fmt.Sprintf("%s ipv%d", mode, self.ipFamily)
	}
	// the cause chain can carry the proxy URL a CONNECT used: the address
	// stays and any credential in it goes
	causes := RedactProxyCredentials(httpRequestErrorWithCauses(err))
	if ok, suppressed := shouldLogAuthErr(); ok {
		if suppressed > 0 {
			self.log.Infof("[t]auth error %s (%s) = %s (%d suppressed)\n", clientId, leg, causes, suppressed)
		} else {
			self.log.Infof("[t]auth error %s (%s) = %s\n", clientId, leg, causes)
		}
	} else if v := self.log.V(1); v.Enabled() {
		// throttled at INFO; -v=1 still shows every attempt
		v.Infof("[t]auth error %s (%s) = %s\n", clientId, leg, causes)
	}
}

// shouldLogWriteErr reports whether a write error should be logged and returns the associated throttle value.
func shouldLogWriteErr() (bool, int64) { return writeErrThrottle.Allow(time.Now()) }

// backendFailureState is published as one immutable snapshot so readers cannot
// combine a failure count with a timestamp from another transition. The signal
// is shared across clients and platform URLs; an outage on one can gate another.
type backendFailureState struct {
	count int64
	stamp int64
}

var backendFailures atomic.Pointer[backendFailureState]

func loadBackendFailureState() backendFailureState {
	if state := backendFailures.Load(); state != nil {
		return *state
	}
	return backendFailureState{}
}

// backendDegradedFailThreshold is how many consecutive backend failures (with
// no intervening success) are required before the backend is treated as
// degraded. Set above the level of normal transient churn so a stray timeout on
// a busy provider is never mistaken for an outage.
const backendDegradedFailThreshold = 3

// backendDegradedWindow is how recent the last failure must be for the counter
// to be trusted. Comfortably larger than the 60s reconnect-backoff cap, so a
// real outage's retries always read as recent.
const backendDegradedWindow = 2 * time.Minute

// isBackendDegraded reports whether backend failures have accumulated past the
// threshold with no intervening success, and the last one is recent. It
// distinguishes a sustained outage (every attempt failing) from the isolated
// single-connection timeouts that are normal churn.
//
// Callers use it to avoid queueing work that cannot complete: with the control
// API unreachable, no client can authorize a contract, so contract creation,
// contract retry pacing, and window expansion are all spending bandwidth on
// data that has nowhere to go.
//
// During an outage where the transport stays connected (the control API down,
// the websocket alive), auth never re-runs and the gated CreateContract is the
// only other success source -- so nothing can SUCCEED to clear the state.
// Recovery then rides the recency window instead: after backendDegradedWindow
// without failures this reads false, the sequences that tick before three
// fresh failures land probe the backend, and either one succeeds (clearing the
// state) or the gate re-trips. The steady state of a long OOB-only outage is
// therefore a bounded probe burst every ~backendDegradedWindow, not a latched
// stop -- which is also what makes recovery need no timer of its own.
func isBackendDegraded() bool {
	state := loadBackendFailureState()
	if state.count < backendDegradedFailThreshold {
		return false
	}
	// Read the clock after the snapshot.
	return backendFailureStateDegraded(state, time.Now().UnixNano())
}

func backendFailureStateDegraded(state backendFailureState, now int64) bool {
	return state.count >= backendDegradedFailThreshold && backendFailRecent(now, state.stamp)
}

// backendFailRecent reports whether a failure stamped lastNanos is within
// backendDegradedWindow before nowNanos. A stamp after now is not recent: the
// clock stepped back since it was taken (a synctest bubble's clock starts in
// 2000), so its age is unknown, and an unknown age must not latch "degraded",
// which only ever stops work.
func backendFailRecent(nowNanos int64, lastNanos int64) bool {
	age := nowNanos - lastNanos
	return 0 <= age && age < int64(backendDegradedWindow)
}

// backendFailMu serializes writers while readers load immutable snapshots.
var backendFailMu sync.Mutex

// noteBackendFailure records a failed backend round-trip (auth or contract OOB).
//
// A streak older than backendDegradedWindow, or stamped after now (see
// backendFailRecent), is discarded rather than extended. Without that, an idle provider that saw a few failures long ago and simply
// stopped retrying would carry the old count forward: the next single failure
// would push the total past the threshold with a fresh timestamp, and the
// backend would read as degraded on the strength of one recent failure. The
// threshold means "consecutive failures within the window", so a gap that
// invalidates the streak for isBackendDegraded must also reset it here.
func noteBackendFailure() {
	backendFailMu.Lock()
	defer backendFailMu.Unlock()

	// the clock under the lock: concurrent failures then stamp in the order
	// they record, so none finds the stamp before it after its now and
	// restarts the streak
	now := time.Now().UnixNano()
	state := loadBackendFailureState()
	if state.stamp != 0 && !backendFailRecent(now, state.stamp) {
		state.count = 1
	} else {
		state.count++
	}
	state.stamp = now
	backendFailures.Store(&state)
}

// noteBackendSuccess clears the recorded backend failure state after a
// successful auth or OOB round-trip, serialized with concurrent failures.
// lastPlatformSuccessNano is the time of the last success of any platform dial
// or backend call in this process. See platformReachedRecently.
var lastPlatformSuccessNano atomic.Int64

// platformReachableWindow is how recent that success must be for a dial failure
// to count as being about its own path, not about the platform.
const platformReachableWindow = 2 * time.Minute

func platformReachedRecently() bool {
	last := lastPlatformSuccessNano.Load()
	return last != 0 && time.Since(time.Unix(0, last)) < platformReachableWindow
}

func noteBackendSuccess() {
	lastPlatformSuccessNano.Store(time.Now().UnixNano())
	backendFailMu.Lock()
	defer backendFailMu.Unlock()

	backendFailures.Store(nil)
}

// (ctx, network, address)
// type DialContextFunc func(ctx context.Context, network string, address string) (net.Conn, error)

type PlatformTransportSettings struct {
	// fork: OwnClientStrategy hands this transport the client strategy it was
	// built with: Close releases it (idle connections and the internal DoH
	// resolver). It is OFF by default because most transports share their
	// strategy with the caller (the smart dialer probes, a family group's other
	// transports), and closing a shared strategy would break those users. Only a
	// caller that builds one strategy per transport sets it, as the proxied IPv6
	// builder does.
	OwnClientStrategy bool

	// fork: EnableH3 makes this identity eligible for an H3 (QUIC) transport
	// beside H1 in Auto mode. It is OFF by default and is meant for an identity
	// that reaches the platform from the host's own address (the direct
	// identity): H3 opens a host UDP socket, so a proxied identity must never
	// enable it without a socket that goes through its proxy. Eligible is not
	// running: H3 only dials while the runtime gate is on (SetH3Enabled). While
	// H3 runs in Auto mode it is an auxiliary transport: H1 stays the
	// authoritative health signal, so an H3 connect failure is "mode
	// unavailable" and is NOT a backend failure or a proxy auth failure. See
	// h3Auxiliary.
	EnableH3 bool

	// fork: FamilyEvents marks the native identity's platform transports (each
	// pinned transport, the standby, or the single legacy transport). They keep
	// per-family counters and write one log line per connect, failure and session
	// end (transport_family_stats.go). Proxied identities leave it off.
	FamilyEvents bool

	// fork: FlapStableAfter is how long a platform session must live before the
	// next reconnect is treated as a fresh start; a session that dies sooner holds
	// the reconnect (transport_flap_guard.go). Zero uses the default.
	FlapStableAfter time.Duration
	// fork: FlapBackoffMax caps the extra reconnect wait for a proxy that has
	// never held a stable session and keeps flapping. Proxies that were stable
	// before, the direct path and a platform-wide failure stay at the 60 second
	// ceiling. Zero uses the 15 minute default.
	FlapBackoffMax time.Duration

	// Nonblocking notification. Only a subsequent confirmed API rejection logs out.
	AuthorizationClosed func(AuthorizationCloseCause)
	// Log, when set, is used by the platform transport and its framer
	// (used for the framer when `FramerSettings.Log` is nil, via a private
	// copy — the caller's `FramerSettings` is never mutated).
	// nil resolves to `DefaultLogger()`.
	Log Logger

	HttpConnectTimeout   time.Duration
	WsHandshakeTimeout   time.Duration
	QuicConnectTimeout   time.Duration
	QuicHandshakeTimeout time.Duration
	QuicTlsConfig        *tls.Config
	AuthTimeout          time.Duration
	ReconnectTimeout     time.Duration
	PingTimeout          time.Duration
	WriteTimeout         time.Duration
	ReadTimeout          time.Duration
	TransportGenerator   func() (sendTransport Transport, receiveTransport Transport)
	// SendRouteObserver exposes route ownership to deterministic integration
	// harnesses. It must not block. Nil retains normal production behavior.
	SendRouteObserver func(transport Transport, route Route, connected bool)
	// ProgressObserver is opt-in bounded, nonblocking H1 physical-I/O metadata.
	// Nil performs no hashing, clock reads, or diagnostic allocation.
	ProgressObserver func(TransferProgressEvent)
	// ReceiveStats, when non-nil, aggregates carrier-to-route admission loss and
	// reliable-H1 backpressure across every reconnect generation. The
	// constructor uses a private counter set when it is nil.
	ReceiveStats *PlatformTransportReceiveStats
	// AuthFrameObserver borrows the exact pooled authentication frame before
	// transport I/O. Tests may retain it to prove lifecycle ownership. It must
	// not block; nil retains normal production behavior.
	AuthFrameObserver   func(authFrameBytes []byte)
	TransportBufferSize int
	// H1AckPriorityBufferSize enables a separate bounded writer lane used only
	// by Transfer acknowledgements. Zero (the server/default policy) leaves the
	// lane absent. Mobile embedders can spend a handful of channel slots so ACK
	// feedback cannot sit behind a full bulk route and trigger resend storms.
	H1AckPriorityBufferSize int
	InactiveDrainTimeout    time.Duration
	// InactiveDrainMaxTimeout is the absolute lifetime of a carrier after a
	// strictly better mode supersedes it. Payload activity may extend the quiet
	// drain, but never beyond this bound. A non-positive value uses twice
	// InactiveDrainTimeout.
	InactiveDrainMaxTimeout time.Duration
	// H1MaxMessageByteCount caps each complete WebSocket message before it can
	// grow a pooled buffer. A non-positive value resolves to the framer limit.
	H1MaxMessageByteCount int64
	// EnableH1Plus lets native, header-authenticated H1 connections try the
	// compact custom upgrade, with a fresh WebSocket fallback. On in the
	// default settings; false opts out to ordinary WebSocket.
	EnableH1Plus bool
	H1PlusStats  *H1PlusStats
	// Bounds each h1+ upgrade of this transport's dials, and so how long a
	// dial waits for the platform's answer before it falls back to WebSocket
	// (H1UpgradeSettings). Nil uses DefaultH1UpgradeSettings.
	H1Upgrade *H1UpgradeSettings
	// H1ConnectionStats reports the currently negotiated H1 carriers. Unlike
	// H1PlusStats, these are live gauges, scoped by the owner of this collector.
	H1ConnectionStats *H1ConnectionStats
	// PlatformTransportBudget is shared across window transports. Reservations
	// remain held through reconnects so socket churn cannot escape the cap.
	PlatformTransportBudget *PlatformTransportBudget
	// Non-positive carrier/socket values resolve to the memory-scaled defaults.
	// H3BudgetByteCount covers the inner carrier; admission also reserves any
	// required DNS translation and selected outer extender as one complete graph.
	H1BudgetByteCount                         ByteCount
	H3BudgetByteCount                         ByteCount
	H3SocketReadBufferByteCount               ByteCount
	H3SocketWriteBufferByteCount              ByteCount
	H3InitialStreamReceiveWindowByteCount     ByteCount
	H3MaxStreamReceiveWindowByteCount         ByteCount
	H3InitialConnectionReceiveWindowByteCount ByteCount
	H3MaxConnectionReceiveWindowByteCount     ByteCount
	// PlatformTransportBudgetPriority orders optional Auto-H3 leases when the
	// aggregate budget cannot hold every caller. Foreground client windows use
	// the zero value; background/provider transports use the background value.
	// Explicit H3 ignores this value and always outranks optional Auto H3.
	PlatformTransportBudgetPriority int
	// it smoothes out the h3 transition to not start/stop h1 if h3 connects in this time
	ModeInitialDelay time.Duration
	// ModePreferences configures the enabled Auto modes and their priorities.
	// Lower values are preferred and every healthy mode tied at the best live
	// priority remains active. Nil selects DefaultTransportModePreferences.
	ModePreferences map[TransportMode]int
	// IpFamily pins the transport to one address family: 4, 6, or 0 for the
	// family-agnostic transport this has always been. A pinned transport
	// dials only its family, declares it to the platform, and never counts
	// its dial failures against the backend. See transport_family.go.
	IpFamily int
	// StartDisabled constructs the transport held (see SetEnabled): it dials
	// nothing until its owner enables it. The provider group's standby uses it.
	StartDisabled bool
	// Whether a transport constructed disabled (StartDisabled) acquires its
	// required h1 claim as it starts, before it is ever released to dial.
	// Default false: the claim waits until the transport is first released,
	// enabled and not held by its family.
	AcquireH1ClaimWhileDisabled bool
	// Whether an Auto transport holds its optional h3 lease while every one of
	// its h3 modes stands down for a strictly better active mode (an h1 ranked
	// above them that connected). Default false: once no superseded h3
	// connection is left to drain, the group stops its h3 runners and yields
	// the lease, and acquires it again once a mode no longer stands down.
	HoldAutoH3LeaseWhileStoodDown bool
	// PinnedReconnectMaxTimeout caps a pinned transport's own exponential
	// dial backoff. Non-positive resolves to five minutes.
	PinnedReconnectMaxTimeout time.Duration
	// PinnedNoRouteHoldTimeout is how long a pinned transport sleeps after a
	// dial in which the routing refused every attempt with no route
	// (EHOSTUNREACH, ENETUNREACH): a host with only ULA or link-local
	// addresses of the family, or whose default route of the family is scoped
	// to a vpn's tunnel, which the address probe counts as a path. Each such
	// dial after a hold ran out doubles the next hold, up to
	// PinnedNoRouteHoldMaxTimeout; a connection or a network change ends the
	// hold and forgets the doubling (pinnedRouteHold). Five minutes, the first
	// sentence of a demoted family (control_family.go). Non-positive holds
	// nothing, and the pinned backoff alone paces such a transport.
	PinnedNoRouteHoldTimeout time.Duration
	// PinnedNoRouteHoldMaxTimeout caps the doubling of
	// PinnedNoRouteHoldTimeout. One hour: a host that never reports a network
	// change, such as a headless provider, still tries the family once an hour
	// and finds a route that came back within the hour. At or below
	// PinnedNoRouteHoldTimeout the hold does not grow.
	PinnedNoRouteHoldMaxTimeout time.Duration
	// ReconnectMaxTimeout caps a family-agnostic transport's exponential
	// backoff after consecutive failed dials (see dialRetryDelay).
	// Non-positive resolves to one minute.
	ReconnectMaxTimeout time.Duration
	// ReconnectLongAfter and ReconnectLongMaxTimeout add a second tier to that
	// backoff: after this many consecutive failed dials while the platform was
	// reachable (some other dial succeeded within platformReachableWindow), the
	// wait may grow past ReconnectMaxTimeout up to ReconnectLongMaxTimeout. A
	// success, a network change or a platform outage resets or never enters it,
	// so a provider with many dead proxy identities stops redialing each of them
	// every minute without slowing recovery. Zero ReconnectLongAfter disables it
	// (the library default; the provider enables it).
	ReconnectLongAfter      int
	ReconnectLongMaxTimeout time.Duration

	// MinConnectDelay time.Duration
	// MaxConnectDelay time.Duration

	ProtocolVersion int

	H3Port  int
	DnsPort int
	// DnsPumpHost is only the public UDP/53 destination for H3DnsPump. QUIC
	// authentication and TLS SNI continue to use the platform URL's hostname.
	// Keeping this explicit avoids deriving an infrastructure hostname from the
	// packet codec's canonical TLD representation. Empty derives the pump host
	// from AltUrl instead (L3), since the pump destination is only where the
	// client's own packets go.
	DnsPumpHost string
	// AltUrl, when set, is where the H3, h3dns and h3dnspump carriers send
	// their packets (L4): the alt url's host replaces the platform url's host
	// for the dial only, and a port on it pins the carrier. The sni and the
	// quic authentication stay the platform url's host, which is the connect
	// name alt serves, and H1 keeps the platform url entirely. Empty keeps
	// every carrier on the platform host, which is the behavior of every
	// space with no alt deployment.
	AltUrl string

	// FIXME
	DnsTlds        [][]byte
	V2H1Auth       bool
	FramerSettings *FramerSettings

	PtDnsSlowMultiple int

	// H3PacketConnFactory, when set, creates the raw UDP endpoint for any H3
	// mode; DNS modes then apply their admitted packet translation. Tests use
	// it to place QUIC below a userspace network model, while
	// headless multi-provider hosts use it to preserve distinct source
	// identities. Nil retains the host UDP socket and physical-egress binding
	// path. The platform transport owns and closes every returned endpoint.
	H3PacketConnFactory func(context.Context) (net.PacketConn, error)
	// H3ProxyUDPAllowed checks the current verdict of the slot that owns the
	// proxy packet factory. A missing check never authorizes proxied H3.
	H3ProxyUDPAllowed func() bool
	// H3ProxyUDPChanged is closed on an admission change. An absent notifier
	// leaves the H3 retry schedule in charge of rechecking the verdict.
	H3ProxyUDPChanged func() <-chan struct{}
	// H3ProxyRefused receives only bounded refusal reasons.
	H3ProxyRefused func(string)
	// Enables the RFC 9221 Transfer carrier only when the server accepts the
	// same version on the authenticated control stream. A legacy peer retains
	// the existing reliable-stream path on this same connection.
	EnableH3Datagrams bool
	// The QUIC versions the h3 carriers offer (EXTENDER.md A13,
	// net_quic_version.go). The zero value and an unknown value offer version
	// 2 first with version 1 behind it.
	QuicVersionPolicy QuicVersionPolicy
	// Nil selects conservative bounded defaults. Callers may inject a stats
	// collector to aggregate reconnect generations in a larger measurement.
	H3DatagramSettings *H3DatagramSettings
	H3DatagramStats    *H3DatagramStats
	// H3QuicPacketStats, when non-nil, enables packet-level qlog reduction. The
	// default collector makes PTO and sent-with-zero-response handshakes visible
	// in production and also distinguishes SendDatagram queue admission from
	// actual QUIC DATAGRAM frame emission and application dequeue. Set nil on a
	// custom settings value only when tracing overhead is intentionally disabled.
	H3QuicPacketStats *H3QuicPacketStats
	// Borrows one complete routed Transfer message after its successful H3
	// carrier write. datagram distinguishes the packet lane from the reliable
	// stream lane. The callback must not retain the bytes or block.
	H3SendLaneObserver func(message []byte, datagram bool)

	// ExtenderIpsMonitor, when set, replaces the transport's own change
	// counter for its live extender addresses (K1). An owner that replaces
	// transports across generations -- the window's migration -- supplies one
	// counter so a watcher never has to re-subscribe to a new transport's
	// monitor, and so the departure of the old transport's addresses wakes it.
	// Nil gives the transport a counter of its own.
	ExtenderIpsMonitor *MonitorValue[uint64]

	// ClientLimitBackoff, when set, is the client limit hold this transport
	// shares with the other transports of its client: a provider's transport
	// group and every generation an owner migrates to pass the same one, so a
	// client limit close on any of them holds the dials of all of them
	// (transport_client_limit.go). Nil gives the transport a hold of its own.
	ClientLimitBackoff *ClientLimitBackoff

	// Nil outside package tests. A barrier here can hold the exact seam after
	// logical route removal and before connection and writer cleanup.
	afterRoutesRemovedForTest func()
	// Nil outside package tests. A barrier here can hold a receive worker before
	// it releases channel and pooled-message ownership.
	beforeReceiveWorkerCleanupForTest func()
	// Nil outside package tests. A barrier here holds a routed hybrid stream
	// write after lane dispatch so DATAGRAM progress can be verified
	// independently of the reliable writer.
	beforeH3StreamWriteForTest func()
	// Nil outside package tests. The observer borrows one H3 receive message
	// after the channel accepts its ownership.
	afterH3ReceiveEnqueueForTest func([]byte)
	// Nil outside package tests. Replaces one H3 carrier runner so budget lease
	// preemption can hold its exact teardown boundary without opening a socket.
	runH3ModeForTest func(context.Context, TransportMode, time.Duration)
	// Nil outside package tests. Replaces plain-H3 name resolution so the
	// family race can be driven against chosen addresses.
	resolveH3AddrsForTest func(ctx context.Context, address string, ipFamily int) ([]*net.UDPAddr, error)
	listenH3UDPForTest    func(string, *net.UDPAddr) (*net.UDPConn, error)
	// Nil outside package tests. Called each time a mode runner parks on a
	// client limit hold, right before it waits, so a test can hold the exact
	// point after which no dial can happen until the hold changes.
	clientLimitHoldForTest func()
	// Nil outside package tests. Replaces time.After for the end of a pinned
	// transport's no-route hold (runFamilyHoldWatcher), given the hold, so a
	// test decides when the hold runs out.
	routeHoldAfterForTest func(hold time.Duration) <-chan time.Time
	// Nil outside package tests. Replaces the transport's own credential
	// refusal hold, so a test can drive its clock.
	credentialRefusalHold *credentialRefusalHold
	// Nil outside package tests. Called each time a mode runner parks on a
	// credential refusal hold, right before it waits, so a test can hold the
	// exact point after which no dial with the refused credential can happen.
	credentialRefusalHoldForTest func()
	// Nil outside package tests. Called when a transport constructed disabled
	// parks its h1 claim until its first release to dial, right before it
	// waits (AcquireH1ClaimWhileDisabled).
	firstReleaseWaitForTest func()
	// The constrained mobile policy composes receive, send, socket, and queue
	// ownership inside one carrier claim. H1 keeps its independent queue depth.
	h3RetainedByteAccounting bool
}

// Shared with MultiClient's fallback no-send-ACK liveness bound. Retry/RTO and
// logical Transfer ACK lifetimes are independent settings, not this interval.
const defaultPlatformTransportReadTimeout = 30 * time.Second

func DefaultPlatformTransportSettings() *PlatformTransportSettings {
	tlsConfig, err := DefaultTlsConfig()
	if err != nil {
		panic(err)
	}
	settings := &PlatformTransportSettings{
		HttpConnectTimeout:      15 * time.Second,
		WsHandshakeTimeout:      15 * time.Second,
		QuicConnectTimeout:      15 * time.Second,
		QuicHandshakeTimeout:    15 * time.Second,
		QuicTlsConfig:           tlsConfig,
		AuthTimeout:             5 * time.Second,
		ReconnectTimeout:        5 * time.Second,
		PingTimeout:             5 * time.Second,
		WriteTimeout:            10 * time.Second,
		ReadTimeout:             defaultPlatformTransportReadTimeout,
		TransportBufferSize:     16,
		InactiveDrainTimeout:    30 * time.Second,
		InactiveDrainMaxTimeout: 60 * time.Second,
		ModeInitialDelay:        2 * time.Second,
		// fork: nil resolves per identity in forkModePreferences (H1, plus H3 only
		// for an EnableH3 identity; the dns carriers stay off), not to the
		// upstream default policy.
		ModePreferences:           nil,
		PinnedReconnectMaxTimeout: 5 * time.Minute,
		// a family with no route sleeps 5, 10, 20, 40 minutes, then hourly,
		// instead of a dial of every mode every few minutes
		PinnedNoRouteHoldTimeout:    5 * time.Minute,
		PinnedNoRouteHoldMaxTimeout: 1 * time.Hour,
		ReconnectMaxTimeout:         60 * time.Second,
		// MinConnectDelay:      0,
		// MaxConnectDelay:      1 * time.Second,
		ProtocolVersion: DefaultProtocolVersion,
		H3Port:          443,
		DnsPort:         DefaultDnsPort,
		DnsPumpHost:     DefaultDnsPumpHost,
		DnsTlds:         DefaultDnsTlds(),
		// servers are migrated on 2025-06-12. We can remove this and always use true.
		V2H1Auth: true,
		// H1+ is opt-out (H1PLUS.md). Each dial tries the authenticated custom
		// upgrade first and falls back to a plain websocket on a capability miss;
		// a miss is remembered per address for five minutes. fork: the provider
		// can switch it off live (control key h1_plus) and exports its counters.
		EnableH1Plus: true,
		H1Upgrade:    DefaultH1UpgradeSettings(),
		// the platform transport must carry the per-peer encryption handshake,
		// so its framer max is the connect runtime minimum message length
		FramerSettings: DefaultFramerSettings(int(DefaultClientSettings().MinimumMessageLenLimit())),
		// fork: 64 KiB - 1. The native identity receives messages larger than 4 KiB
		// from the platform: the per-peer TLS handshake flights are 4.9 KB in the
		// lab and 9,124 bytes in a production capture (see MinimumMessageLenLimit,
		// now 16 KiB as upstream). A 4 KiB read limit ended its sessions with
		// "websocket: read limit exceeded" seconds after connecting. 65535 is the compact framer's hard ceiling (uint16 length) and
		// the largest value for which H1+ stays eligible; the old fork limit was 1
		// MiB. urnet_h1_max_message_bytes records the largest message seen so this
		// can change on evidence.
		H1MaxMessageByteCount:                     math.MaxUint16,
		PlatformTransportBudget:                   DefaultPlatformTransportBudget(),
		H1BudgetByteCount:                         MemoryScaledByteCount(kib(512), kib(256)),
		H3BudgetByteCount:                         defaultH3BudgetByteCount(),
		H3SocketReadBufferByteCount:               MemoryScaledByteCount(mib(1), kib(256)),
		H3SocketWriteBufferByteCount:              MemoryScaledByteCount(mib(1), kib(256)),
		H3InitialStreamReceiveWindowByteCount:     kib(256),
		H3MaxStreamReceiveWindowByteCount:         defaultH3MaxStreamReceiveWindowByteCount(),
		H3InitialConnectionReceiveWindowByteCount: kib(512),
		H3MaxConnectionReceiveWindowByteCount:     defaultH3MaxConnectionReceiveWindowByteCount(),
		PtDnsSlowMultiple:                         4,
		EnableH3Datagrams:                         true, // as upstream: every H3 dial offers QUIC DATAGRAM
		QuicVersionPolicy:                         QuicVersionPolicyPreferV2,
		H3DatagramSettings:                        DefaultH3DatagramSettings(),
		H3QuicPacketStats:                         &H3QuicPacketStats{},
		AcquireH1ClaimWhileDisabled:               false,
		HoldAutoH3LeaseWhileStoodDown:             false,
	}
	applyPlatformH3MemoryPolicy(settings, MemoryBudget())
	return settings
}

// DefaultPlatformTransportSettingsWithMemoryTarget returns platform carrier
// settings whose admission, socket buffers, QUIC receive windows, and
// datagram reassembly state derive from one explicit owner memory target. Each
// call owns a private carrier budget. A nonpositive target retains the legacy
// process-global defaults.
func DefaultPlatformTransportSettingsWithMemoryTarget(
	memoryTargetByteCount ByteCount,
) *PlatformTransportSettings {
	settings := DefaultPlatformTransportSettings()
	if memoryTargetByteCount <= 0 {
		return settings
	}
	settings.PlatformTransportBudget =
		NewPlatformTransportBudgetForMemoryTarget(memoryTargetByteCount)
	settings.H1BudgetByteCount = MemoryTargetScaledByteCount(
		memoryTargetByteCount,
		kib(512),
		kib(256),
	)
	settings.H3BudgetByteCount = h3BudgetByteCountForMemoryTarget(memoryTargetByteCount)
	settings.H3SocketReadBufferByteCount = MemoryTargetScaledByteCount(
		memoryTargetByteCount,
		mib(1),
		kib(256),
	)
	settings.H3SocketWriteBufferByteCount = MemoryTargetScaledByteCount(
		memoryTargetByteCount,
		mib(1),
		kib(256),
	)
	settings.H3MaxStreamReceiveWindowByteCount =
		h3MaxStreamReceiveWindowByteCountForMemoryTarget(memoryTargetByteCount)
	settings.H3MaxConnectionReceiveWindowByteCount =
		h3MaxConnectionReceiveWindowByteCountForMemoryTarget(memoryTargetByteCount)
	// DefaultPlatformTransportSettings may already have applied a constrained
	// process policy. Initial credit belongs to the explicit owner too: reset
	// the base values before applying that owner's policy below.
	settings.H3InitialStreamReceiveWindowByteCount = kib(256)
	settings.H3InitialConnectionReceiveWindowByteCount = kib(512)
	if settings.H3DatagramSettings != nil {
		settings.H3DatagramSettings.ProcessReassemblyByteCount = int64(
			MemoryTargetScaledByteCount(
				memoryTargetByteCount,
				mib(8),
				kib(512),
			),
		)
	}
	applyPlatformH3MemoryPolicy(settings, memoryTargetByteCount)
	return settings
}

// The base H3 draw and receive-window fractions. The unbudgeted/server policy
// retains these historical values. Finite targets through 32 MiB additionally
// applyPlatformH3MemoryPolicy: receive credit and retained send/socket/queue
// ownership are additive, so the base draw is not the whole mobile ledger.
//
// One eighth is 8 MiB at the 64 MiB reference.
// The stream window takes six eighths of that draw and the connection window
// the whole of it, keeping the 3:4 ratio the two have always had.
//
// These are upstream connect THROUGHPUTFIX §43.2's receive-credit fractions. Its old assertion
// that connection credit must equal the entire reservation did not account
// for concurrently retained non-receive owners. MEMSTEADY supersedes that
// assertion on the constrained mobile surface: at a 20 MiB owner target the
// 3 MiB claim covers 1472 KiB connection credit plus 1600 KiB of fixed owners,
// with 1104 KiB of stream credit. Larger/server targets keep the base formula.
//
// Each window keeps its own floor rather than inheriting the reservation's, so
// the raise reaches no small host (§44.2's third constraint, and the floor case
// of `TestTheH3ReceiveWindowsAreADrawOnTheBudget`).
//
// It must never be a memory-scaled constant, and that distinction is the whole
// finding (upstream connect THROUGHPUTFIX §37.22, §42.1, §44.2 constraint 1). `memoryTargetScale`
// returns one at or above the reference and a fraction below it, so every
// window in this file was sized for a 64 MiB device and could only shrink from
// there: a desktop with a 256 MiB budget ran a 64 MiB device's window, which is
// why no amount of memory has ever made the download path faster.
// `MemoryScaledByteCount` and `MemoryTargetScaledByteCount` share that scale --
// they differ in which budget they read, not in whether they can grow -- so
// neither is a way to write this. Every adjacent line in this file scales a
// constant, so copying one is the natural way to write a share and is the trap;
// `TestTheH3ReceiveWindowsAreADrawOnTheBudget` fails at the 64-to-256 MiB step
// if this is ever rewritten in the local idiom.
const h3BudgetShareDivisor = 8

const (
	h3StreamReceiveWindowShareNumerator     = 6
	h3ConnectionReceiveWindowShareNumerator = 8
	h3ReceiveWindowShareDenominator         = 8
)

// h3BudgetShareByteCount is the carrier's draw on one memory target. It takes
// the target rather than reading the process budget, as
// `transferBudgetShareByteCount` does, because this layer also has a per-owner
// target surface (`DefaultPlatformTransportSettingsWithMemoryTarget`) that
// carries the same defect and needs the same draw.
//
// Zero means there is no budget. That is the absence of the surface rather than
// a small share, and every caller below keeps today's constant in that case:
// falling to a floor would make every unbudgeted process -- which is what a
// provider was until its flow caps were decoupled from the budget (§37.22,
// `DefaultProviderLocalUserNatSettings`) -- slower the moment this lands.
func h3BudgetShareByteCount(memoryTargetByteCount ByteCount) ByteCount {
	if memoryTargetByteCount <= 0 {
		return 0
	}
	return memoryTargetByteCount / h3BudgetShareDivisor
}

// h3BudgetByteCountForMemoryTarget is the base reservation against the
// aggregate transport budget: the draw, floored at the working minimum that
// lets one explicitly selected H3 carrier fit the smallest supported host (see
// `newDefaultPlatformTransportBudget`). applyPlatformH3MemoryPolicy composes
// the additional mobile owners before the settings are returned to a caller.
func h3BudgetByteCountForMemoryTarget(memoryTargetByteCount ByteCount) ByteCount {
	share := h3BudgetShareByteCount(memoryTargetByteCount)
	if share <= 0 {
		return MemoryTargetScaledByteCount(memoryTargetByteCount, mib(8), mib(3))
	}
	return max(mib(3), share)
}

func defaultH3BudgetByteCount() ByteCount {
	return h3BudgetByteCountForMemoryTarget(MemoryBudget())
}

// The receive windows are fractions of the draw itself, each with its own
// working floor, and deliberately not fractions of the floored reservation
// above. The reservation's 3 MiB floor is an admission minimum -- it exists so
// one explicitly selected H3 carrier fits the 8 MiB legacy host's aggregate
// budget -- and inheriting it into the windows would advertise 2.25 MiB of
// stream credit on a host whose whole budget is 8 MiB, and more than the entire
// budget at 1 MiB (§44.2, constraint 3: the floors are the one place the table
// can lie).
//
// Until §43.2 these fractions made the draw bit-identical to the scaled
// constant it replaced at and below the reference -- three eighths of `M/8` is
// `3M/64`, which is `MemoryScaledByteCount(mib(3), kib(384))` exactly -- and
// the change was inert on every shipped device, all of whose targets are below
// the reference (§48.2). At six eighths the base window is twice that constant
// above its floor. Constrained mobile constructors then apply the composed
// ownership ledger; these helpers alone are not their final advertised credit.
func h3MaxStreamReceiveWindowByteCountForMemoryTarget(
	memoryTargetByteCount ByteCount,
) ByteCount {
	share := h3BudgetShareByteCount(memoryTargetByteCount)
	if share <= 0 {
		return MemoryTargetScaledByteCount(memoryTargetByteCount, mib(3), kib(384))
	}
	return max(
		kib(384),
		share*h3StreamReceiveWindowShareNumerator/h3ReceiveWindowShareDenominator,
	)
}

func defaultH3MaxStreamReceiveWindowByteCount() ByteCount {
	return h3MaxStreamReceiveWindowByteCountForMemoryTarget(MemoryBudget())
}

func h3MaxConnectionReceiveWindowByteCountForMemoryTarget(
	memoryTargetByteCount ByteCount,
) ByteCount {
	share := h3BudgetShareByteCount(memoryTargetByteCount)
	if share <= 0 {
		return MemoryTargetScaledByteCount(memoryTargetByteCount, mib(4), kib(512))
	}
	return max(
		kib(512),
		share*h3ConnectionReceiveWindowShareNumerator/h3ReceiveWindowShareDenominator,
	)
}

func defaultH3MaxConnectionReceiveWindowByteCount() ByteCount {
	return h3MaxConnectionReceiveWindowByteCountForMemoryTarget(MemoryBudget())
}

type PlatformTransport struct {
	// fork: clientLimitCloseCount counts closes the platform made for the client
	// limit, so the flap guard can tell a limit close from a real flap.
	clientLimitCloseCount atomic.Int64

	ctx    context.Context
	cancel context.CancelFunc
	log    Logger
	// done closes after run joins every mode runner and its connection workers.
	done chan struct{}

	// runWaitGroup owns the mode runners started synchronously by run.
	runWaitGroup sync.WaitGroup

	clientStrategy *ClientStrategy
	routeManager   *RouteManager

	platformUrl string
	// auth is an immutable clone guarded by stateLock. Each connection
	// generation takes one value snapshot so its JWT, instance, app version,
	// and JWT-derived client/device identity can never come from mixed updates.
	auth *ClientAuth

	settings *PlatformTransportSettings
	// receiveStats is always non-nil, including when the settings did not expose
	// an aggregate collector.
	receiveStats *PlatformTransportReceiveStats
	// the effective framer settings: `settings.FramerSettings`, or a private
	// copy of it when the transport log is propagated into a nil
	// `FramerSettings.Log`. The caller's settings are never mutated — they
	// may be shared with concurrent framer users (see
	// NewPlatformTransportWithTargetMode).
	framerSettings *FramerSettings
	// One process budget spans every H3 mode and reconnect generation owned by
	// this transport. Each live connection adds its smaller peer-local bound.
	h3DatagramSettings         *H3DatagramSettings
	h3DatagramStats            *H3DatagramStats
	h3DatagramReassemblyBudget *H3DatagramReassemblyBudget
	// Claims register synchronously in the constructor, before carrier
	// goroutines start, so pending H1 demand is visible to every H3 admission.
	h1BudgetReservation *platformTransportBudgetReservation
	h3BudgetReservation *platformTransportBudgetReservation
	// DNS translation and a selected outer extender draw from this bounded
	// subdivision of h3BudgetReservation, never from unreserved process space.
	h3NestedBudget  *PlatformTransportBudget
	h3Gate          *platformH3Gate
	proxyH3Resolver *proxyH3Resolver

	stateLock sync.Mutex
	// notified when availableModes changes. availableModes is a map, so it
	// cannot be a MonitorValue; the notify is issued inside the same locked
	// scope as the mutation (see setModeAvailable)
	availableModeMonitor *Monitor
	availableModes       map[TransportMode]bool
	// immutable after construction; normalized and cloned from settings so a
	// caller can reuse or mutate its settings without racing the run loop
	modePreferences map[TransportMode]int
	targetMode      TransportMode
	// the elected active mode, watched by every transport's mode gate and
	// inactive-drain watchdog. a MonitorValue so the mutation cannot be
	// separated from its notification, and so re-electing the same mode does
	// not wake the election loop's own watchers
	mode *MonitorValue[TransportMode]

	// the number of connections with routes currently registered on the route
	// manager. 0 < count means the transport is carrying (or able to carry)
	// traffic. Used by make-before-break migration to wait for a replacement
	// transport to come up before closing the old one (CONNECTDRAIN2.md §3.3)
	registeredCount  atomic.Int64
	connectedMonitor *Monitor

	// The extender address of each live H1 connection, counted so two
	// connections through one extender (a make-before-break generation) are
	// one entry (K1). A direct connection and every H3 connection contribute
	// nothing. Guarded by stateLock; `extenderIpsMonitor` is a change counter
	// rather than the set itself, because a slice is not comparable, and it is
	// bumped inside the same locked scope as the mutation. The counter is
	// incremented from whatever it holds rather than from a count of this
	// transport's own changes, because an owner may share one counter across
	// transport generations and two transports counting independently would
	// write the same value twice -- a change that notifies nobody.
	extenderIpCounts   map[netip.Addr]int
	extenderIpsMonitor *MonitorValue[uint64]

	// kickMonitor closes the live connection (if any) so the run loop
	// re-dials immediately — fired on a host network path change
	// (NetworkChanged), where the current socket is likely bound to a dead
	// path and would otherwise linger until a ping/write timeout notices.
	// Ported from upstream main e05ecee, merged with our reconnect fast
	// path: the kicked re-dial goes through NextReconnectTime (small
	// independent jitter, capped concurrency) rather than the serialized
	// NextConnectTime staircase, since a network change is a legitimate
	// fresh start.
	kickMonitor *Monitor
	// unsubNetworkChange removes this transport from the process
	// network-change listeners when the run loop exits.
	unsubNetworkChange func()
	// unsubAlwaysUseExtenders removes it from its strategy's always use
	// extenders listeners, at the same points. Never nil once constructed.
	unsubAlwaysUseExtenders func()
	// h3ExtenderWaiters counts the h3 runners parked in waitH3ExtenderPath.
	h3ExtenderWaiters atomic.Int32

	// ipFamily is the pin: 4, 6, or 0. Immutable after construction.
	ipFamily int
	// enabled is the owner's switch (SetEnabled). familyHold is a pinned
	// transport's own reason not to dial, a PlatformTransportState, with
	// PlatformTransportStateConnecting meaning none. held derives from both
	// and is what the mode runners wait on. See transport_family.go.
	enabled    atomic.Bool
	familyHold atomic.Int32
	// makes each evaluation of familyHold and its swap one step
	// (refreshFamilyHold)
	familyHoldLock sync.Mutex
	held           *MonitorValue[bool]
	// whether the h1 claim waits for the transport's first release to dial
	// (AcquireH1ClaimWhileDisabled): true from a disabled construction until
	// then
	h1ClaimDeferred atomic.Bool
	pinnedBackoff   *pinnedDialBackoff
	// a pinned transport's no-route hold, which puts it to sleep while the
	// routing refuses its family. Nil for a family-agnostic transport, which
	// holds nothing.
	routeHold *pinnedRouteHold
	// failBackoff paces a family-agnostic transport's retries after
	// consecutive failed dials. See dialRetryAfter.
	failBackoff *pinnedDialBackoff
	// unresolvable is a pinned transport's mark that its most recent dial
	// attempt failed because the hostname does not resolve; the group reads
	// it to release the standby early. See noteDialError.
	unresolvable atomic.Bool
	// clientLimitBackoff holds every mode runner's dials after a client limit
	// close, shared with the client's other transports when the settings
	// carry one. The constructor always sets it; read it through
	// clientLimitHold, which tolerates a fixture that skipped the
	// constructor. See transport_client_limit.go.
	clientLimitBackoff *ClientLimitBackoff
	// credentialRefusalHold holds every mode runner's dials on a credential
	// the platform definitively refused. The constructor always sets it; read
	// it through credentialRefused. See transport_credential_refusal.go.
	credentialRefusalHold *credentialRefusalHold
}

// newPlatformQuicConfig keeps H3's memory and path-MTU behavior explicit and
// testable. DPLPMTUD remains enabled so a validated path can grow beyond the
// conservative initial packet and adapt after migration without fragmentation.
func newPlatformQuicConfig(
	settings *PlatformTransportSettings,
	slowMultiple int,
) *quic.Config {
	initialStreamReceiveWindow := settings.H3InitialStreamReceiveWindowByteCount
	if initialStreamReceiveWindow <= 0 {
		initialStreamReceiveWindow = kib(256)
	}
	maxStreamReceiveWindow := settings.H3MaxStreamReceiveWindowByteCount
	if maxStreamReceiveWindow <= 0 {
		maxStreamReceiveWindow = defaultH3MaxStreamReceiveWindowByteCount()
	}
	initialConnectionReceiveWindow := settings.H3InitialConnectionReceiveWindowByteCount
	if initialConnectionReceiveWindow <= 0 {
		initialConnectionReceiveWindow = kib(512)
	}
	maxConnectionReceiveWindow := settings.H3MaxConnectionReceiveWindowByteCount
	if maxConnectionReceiveWindow <= 0 {
		maxConnectionReceiveWindow = defaultH3MaxConnectionReceiveWindowByteCount()
	}
	config := &quic.Config{
		HandshakeIdleTimeout: time.Duration(slowMultiple) *
			(settings.QuicConnectTimeout + settings.QuicHandshakeTimeout),
		MaxIdleTimeout: settings.PingTimeout * 4,
		// QUIC owns hybrid-carrier liveness. Its keepalive loop is independent
		// of the application writer, which can legitimately wait behind
		// quic-go's bounded DATAGRAM queue on a constrained uplink.
		KeepAlivePeriod:   settings.PingTimeout,
		Allow0RTT:         !settings.h3RetainedByteAccounting,
		InitialPacketSize: H3InitialPacketByteCount,
		// Pin the receive windows and stream counts. The platform transport
		// uses one bidirectional stream; the stream counts bound abuse.
		InitialStreamReceiveWindow:     uint64(initialStreamReceiveWindow),
		MaxStreamReceiveWindow:         uint64(maxStreamReceiveWindow),
		InitialConnectionReceiveWindow: uint64(initialConnectionReceiveWindow),
		MaxConnectionReceiveWindow:     uint64(maxConnectionReceiveWindow),
		MaxIncomingStreams:             8,
		MaxIncomingUniStreams:          8,
		EnableDatagrams:                settings.EnableH3Datagrams,
		// version 2 first, so the Initial is not the one the filters decrypt
		// for its sni (A13)
		Versions: settings.QuicVersionPolicy.Versions(),
	}
	if settings.H3QuicPacketStats != nil {
		config.Tracer = settings.H3QuicPacketStats.Tracer
	}
	return config
}

// Waits while the transport's strategy dials only extenders and names none for
// the h3 carrier (EXTENDER.md E9): every h3 mode, direct h3 and the dns
// carriers, leaves from this host to the platform, which always use extenders
// rules out, so the mode dials nothing and h1 carries the transport through an
// extender. A strategy that names an extender for the carrier (H3ExtenderConfig)
// keeps h3 through it. Returns whether it waited, and false for ok when ctx
// ended.
func (self *PlatformTransport) waitH3ExtenderPath(ctx context.Context, mode TransportMode) (waited bool, ok bool) {
	if self.clientStrategy == nil {
		return false, true
	}
	for {
		alwaysUseExtenders, notify := self.clientStrategy.alwaysUseExtendersNotify()
		if !alwaysUseExtenders || self.clientStrategy.H3ExtenderConfig() != nil {
			return waited, true
		}
		if !waited {
			waited = true
			if self.log.V(1).Enabled() {
				self.log.Infof("[t]%s waits: every dial goes through an extender\n", mode)
			}
		}
		self.h3ExtenderWaiters.Add(1)
		select {
		case <-ctx.Done():
			self.h3ExtenderWaiters.Add(-1)
			return waited, false
		case <-notify:
			self.h3ExtenderWaiters.Add(-1)
		}
	}
}

// Whether the strategy rules out a direct h3 path now: it dials only extenders
// and names none for the carrier. The same test waitH3ExtenderPath waits on.
func (self *PlatformTransport) h3DirectPathRuledOut() bool {
	if self.clientStrategy == nil {
		return false
	}
	alwaysUseExtenders, _ := self.clientStrategy.alwaysUseExtendersNotify()
	return alwaysUseExtenders && self.clientStrategy.H3ExtenderConfig() == nil
}

// Kick closes the transport's live connection (if any) and skips any pending
// reconnect backoff so the run loop re-dials immediately over the new path.
// The transport itself stays up; an in-flight dial is unaffected. A pinned
// transport's no-route hold ends too: the refusals were the old path's. Safe
// to call at any time.
func (self *PlatformTransport) Kick() {
	// before the notify, so the hold watcher's refresh reads the new path's
	// evidence
	self.routeHold.reset()
	self.kickMonitor.NotifyAll()
}

// IsConnected reports whether the transport has a connection with routes
// registered on the route manager
func (self *PlatformTransport) IsConnected() bool {
	return 0 < self.registeredCount.Load()
}

// IsWaitingForBudget reports whether the reservation required by the selected
// target mode is currently blocked. Auto's H3 reservation is optional and is
// therefore not reported once its required H1 path can run. It is diagnostic;
// policy migration uses CanMakeBeforeBreakFrom for its terminal decision.
func (self *PlatformTransport) IsWaitingForBudget() bool {
	if self.h1ClaimDeferred.Load() {
		return false
	}
	switch self.targetMode {
	case TransportModeH1:
		return self.h1BudgetReservation.IsWaiting()
	case TransportModeH3, TransportModeH3Dns, TransportModeH3DnsPump:
		return self.h3BudgetReservation.IsWaiting()
	case TransportModeAuto:
		return self.h1BudgetReservation.IsWaiting()
	default:
		return false
	}
}

// AllowBudgetHandoffFrom pairs the reservation needed to activate this
// transport with one acquired reservation on previous. It is deliberately
// limited to transitions with H1 on at least one side: H1 -> H3 is bounded by
// old H1, and H3 -> H1 is bounded by new H1. Two full H3 claims never bypass
// the memory cap. The caller still closes previous only after this transport
// reports connected.
func (self *PlatformTransport) AllowBudgetHandoffFrom(previous *PlatformTransport) bool {
	if self == nil || previous == nil {
		return false
	}
	replacement := self.h1BudgetReservation
	if replacement == nil {
		replacement = self.h3BudgetReservation
	}
	if replacement == nil {
		return false
	}
	// Prefer the previous H1 claim. This keeps Auto's optional H3 lease
	// independently preemptible while its usable H1 route survives the handoff.
	if replacement.AllowHandoffFrom(previous.h1BudgetReservation) {
		return true
	}
	return replacement.AllowHandoffFrom(previous.h3BudgetReservation)
}

// CanMakeBeforeBreakFrom prepares the bounded budget handoff and reports
// whether previous can remain alive until this transport connects. If normal
// capacity already fits, no loan is needed. A budget-blocked H3 -> H3-family
// replacement returns false rather than temporarily allocating a second full
// H3 working set; callers may then release the old H3 to guarantee progress.
func (self *PlatformTransport) CanMakeBeforeBreakFrom(previous *PlatformTransport) bool {
	if self == nil || previous == nil {
		return true
	}
	if self.AllowBudgetHandoffFrom(previous) {
		return true
	}
	return !self.IsWaitingForBudget()
}

// ConnectedNotify returns a channel that closes on the next connect state
// change. Capture the channel before checking `IsConnected`.
func (self *PlatformTransport) ConnectedNotify() <-chan struct{} {
	return self.connectedMonitor.NotifyChannel()
}

// ExtenderIps are the extender addresses carrying this transport's live
// connections right now, deduplicated and sorted (K1). Empty means every live
// connection is direct, which is also what an H3-only transport reports: H3
// never runs through an extender.
func (self *PlatformTransport) ExtenderIps() []netip.Addr {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	ips := make([]netip.Addr, 0, len(self.extenderIpCounts))
	for ip := range self.extenderIpCounts {
		ips = append(ips, ip)
	}
	slices.SortFunc(ips, func(a netip.Addr, b netip.Addr) int {
		return a.Compare(b)
	})
	return ips
}

// ExtenderIpsMonitor counts changes of the set above. A consumer subscribes to
// it and then reads `ExtenderIps`; the counter exists because the set itself is
// a slice and cannot ride a MonitorValue.
func (self *PlatformTransport) ExtenderIpsMonitor() *MonitorValue[uint64] {
	return self.extenderIpsMonitor
}

// holdExtenderIp publishes one live H1 connection through an extender and
// returns the release for when that connection ends (K1, K4). The strategy's
// directory counts the same connection as in use, so the app's active extender
// count is exactly the extenders carrying traffic right now; an api pooled
// connection through the same address is not counted. A direct connection
// (the zero address) holds nothing and releases nothing.
func (self *PlatformTransport) holdExtenderIp(ip netip.Addr) func() {
	if !ip.IsValid() {
		return func() {}
	}
	ip = ip.Unmap()
	directory := self.clientStrategy.ExtenderDirectory()
	// Complete the directory hold before waking extender-set observers on
	// either edge, so a published set never leads its in-use accounting.
	if directory != nil {
		directory.SetInUse(ip, 1)
	}
	self.changeExtenderIp(ip, 1)
	return func() {
		if directory != nil {
			directory.SetInUse(ip, -1)
		}
		self.changeExtenderIp(ip, -1)
	}
}

// Adjusts the live connection count of one extender address. The change
// counter is bumped, inside the same locked scope, only when the published set
// actually changed, so a second connection through an address that is already
// carrying one wakes nobody.
func (self *PlatformTransport) changeExtenderIp(ip netip.Addr, delta int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	count := self.extenderIpCounts[ip] + delta
	changed := false
	if count <= 0 {
		if _, ok := self.extenderIpCounts[ip]; ok {
			delete(self.extenderIpCounts, ip)
			changed = true
		}
	} else {
		if _, ok := self.extenderIpCounts[ip]; !ok {
			changed = true
		}
		self.extenderIpCounts[ip] = count
	}
	if changed {
		self.extenderIpsMonitor.Update(func(count uint64) uint64 {
			return count + 1
		})
	}
}

// ReceiveStats returns a lock-free lifetime snapshot for this transport. It
// includes all reconnect generations and every mode runner owned by Auto.
func (self *PlatformTransport) ReceiveStats() PlatformTransportReceiveStatsSnapshot {
	return self.receiveStats.Snapshot()
}

// DatagramStats returns lifetime candidate-carrier counters across every H3
// mode and reconnect generation owned by this transport.
func (self *PlatformTransport) DatagramStats() H3DatagramStatsSnapshot {
	return self.h3DatagramStats.Snapshot()
}

// Splitting hybrid receive-lane metadata must not duplicate the payload queue.
// DATAGRAM retains the historical bounded queue while the reliable stream uses
// an unbuffered route and may retain only its one already-read frame.
func platformH3ReceiveRouteBufferSizes(
	transportBufferSize int,
	useH3Datagrams bool,
) (reliable int, unreliable int) {
	if useH3Datagrams {
		return 0, transportBufferSize
	}
	return transportBufferSize, 0
}

// offerReceive transfers one complete carrier message to a lane-specific
// Client route. Dropping after a reliable WebSocket, QUIC-stream, or other
// stream read manufactures a Transfer hole and defeats the carrier's own
// backpressure. A reliable reader therefore retains exactly its already-read
// message until route capacity or cancellation. Unreliable DATAGRAM lanes keep
// zero-wait admission and Transfer recovery. False means the connection
// generation ended and its reader should exit.
func (self *PlatformTransport) offerReceive(
	done <-chan struct{},
	mode TransportMode,
	reliability CarrierReliability,
	receive chan<- []byte,
	message []byte,
) (open bool, delivered bool) {
	switch tryOfferPooledReceive(done, receive, message) {
	case pooledReceiveOfferDelivered:
		return true, true
	case pooledReceiveOfferFull:
		if reliability == CarrierReliabilityReliable {
			self.receiveStats.recordQueueBackpressure(mode, len(message))
			select {
			case <-done:
				MessagePoolReturn(message)
				return false, false
			case receive <- message:
				return true, true
			}
		}
		self.receiveStats.recordQueueDrop(mode, len(message))
		MessagePoolReturn(message)
		return true, false
	default:
		MessagePoolReturn(message)
		return false, false
	}
}

// offerH1Control hands a speed-test/latency control echo to the writer. fork:
// the echo is NEVER dropped or refused. A test that never comes back is retried
// by the server, many times over, so upstream's "refuse a saturated queue and
// close the websocket" costs more than waiting for the writer (see
// transport_speed_echo.go). It blocks until the writer takes the message or the
// connection generation ends; false means the generation ended.
func (self *PlatformTransport) offerH1Control(
	done <-chan struct{},
	controlSend chan<- []byte,
	message []byte,
) bool {
	select {
	case <-done:
		MessagePoolReturn(message)
		return false
	case controlSend <- message:
		return true
	}
}

func (self *PlatformTransport) setRegistered(registered bool) {
	if registered {
		self.registeredCount.Add(1)
	} else {
		self.registeredCount.Add(-1)
	}
	self.connectedMonitor.NotifyAll()
}

func NewPlatformTransportWithDefaults(
	ctx context.Context,
	clientStrategy *ClientStrategy,
	routeManager *RouteManager,
	platformUrl string,
	auth *ClientAuth,
) *PlatformTransport {
	return NewPlatformTransport(
		ctx,
		clientStrategy,
		routeManager,
		platformUrl,
		auth,
		DefaultPlatformTransportSettings(),
	)
}

func NewPlatformTransport(
	ctx context.Context,
	clientStrategy *ClientStrategy,
	routeManager *RouteManager,
	platformUrl string,
	auth *ClientAuth,
	settings *PlatformTransportSettings,
) *PlatformTransport {
	return NewPlatformTransportWithTargetMode(
		ctx,
		clientStrategy,
		routeManager,
		platformUrl,
		auth,
		TransportModeAuto,
		settings,
	)
}

func NewPlatformTransportWithTargetMode(
	ctx context.Context,
	clientStrategy *ClientStrategy,
	routeManager *RouteManager,
	platformUrl string,
	auth *ClientAuth,
	targetMode TransportMode,
	settings *PlatformTransportSettings,
) *PlatformTransport {
	cancelCtx, cancel := context.WithCancel(ctx)
	log := loggerOrDefault(settings.Log)
	// propagate so a transport-level logger covers the framer. Copy instead
	// of writing through the caller's settings: the caller may share the
	// framer settings with concurrently running framers (racing this write).
	framerSettings := settings.FramerSettings
	if framerSettings != nil && framerSettings.Log == nil {
		copied := *framerSettings
		copied.Log = log
		framerSettings = &copied
	}
	receiveStats := settings.ReceiveStats
	if receiveStats == nil {
		receiveStats = &PlatformTransportReceiveStats{}
	}
	h3DatagramSettings := settings.H3DatagramSettings
	if h3DatagramSettings == nil {
		h3DatagramSettings = DefaultH3DatagramSettings()
	}
	if err := h3DatagramSettings.Validate(); err != nil {
		panic(err)
	}
	h3DatagramStats := settings.H3DatagramStats
	if h3DatagramStats == nil {
		// fork: one process-wide collector, so the [health] suffix and /metrics
		// read what every transport's DATAGRAM layer carried
		h3DatagramStats = processH3DatagramStats()
	}
	transport := &PlatformTransport{
		ctx:    cancelCtx,
		cancel: cancel,
		log:    log,
		done:   make(chan struct{}),
		// cancel: func() {
		// 	select {
		// 	case <- ctx.Done():
		// 	default:
		// 		debug.PrintStack()
		// 		cancel()
		// 	}
		// },
		clientStrategy:     clientStrategy,
		routeManager:       routeManager,
		platformUrl:        platformUrl,
		auth:               cloneClientAuth(auth),
		settings:           settings,
		receiveStats:       receiveStats,
		framerSettings:     framerSettings,
		h3DatagramSettings: h3DatagramSettings,
		h3DatagramStats:    h3DatagramStats,
		h3DatagramReassemblyBudget: NewH3DatagramReassemblyBudget(
			h3DatagramSettings.ProcessReassemblyByteCount,
		),
		availableModeMonitor: NewMonitor(),
		availableModes:       map[TransportMode]bool{},
		modePreferences:      forkModePreferences(settings),
		targetMode:           targetMode,
		mode:                 NewMonitorValue(TransportModeNone),
		connectedMonitor:     NewMonitor(),
		kickMonitor:          NewMonitor(),
		extenderIpCounts:     map[netip.Addr]int{},
		extenderIpsMonitor:   settings.ExtenderIpsMonitor,
	}
	if transport.extenderIpsMonitor == nil {
		transport.extenderIpsMonitor = NewMonitorValue[uint64](0)
	}
	transport.clientLimitBackoff = settings.ClientLimitBackoff
	if transport.clientLimitBackoff == nil {
		transport.clientLimitBackoff = NewClientLimitBackoff()
	}
	transport.credentialRefusalHold = settings.credentialRefusalHold
	if transport.credentialRefusalHold == nil {
		transport.credentialRefusalHold = newCredentialRefusalHold()
	}
	transport.ipFamily = normalizeIpFamily(settings.IpFamily)
	transport.enabled.Store(!settings.StartDisabled)
	transport.held = NewMonitorValue(settings.StartDisabled)
	pinnedReconnectMaxTimeout := settings.PinnedReconnectMaxTimeout
	if pinnedReconnectMaxTimeout <= 0 {
		pinnedReconnectMaxTimeout = 5 * time.Minute
	}
	transport.pinnedBackoff = newPinnedDialBackoff(settings.ReconnectTimeout, pinnedReconnectMaxTimeout)
	reconnectMaxTimeout := settings.ReconnectMaxTimeout
	if reconnectMaxTimeout <= 0 {
		reconnectMaxTimeout = 60 * time.Second
	}
	transport.failBackoff = newDialFailureBackoff(settings.ReconnectTimeout, reconnectMaxTimeout)
	transport.failBackoff.setLongTier(settings.ReconnectLongAfter, settings.ReconnectLongMaxTimeout)
	if transport.pinned() {
		transport.routeHold = newPinnedRouteHold(settings.PinnedNoRouteHoldTimeout, settings.PinnedNoRouteHoldMaxTimeout)
	}
	if transport.ipFamily == 6 {
		// the dns pump host publishes no AAAA record: the mode cannot work
		// over a v6 pin, so it is not offered rather than left to fail
		delete(transport.modePreferences, TransportModeH3DnsPump)
		if targetMode == TransportModeH3DnsPump {
			log.Infof("[t]h3dnspump is not available over ipv6; using h3dns\n")
			targetMode = TransportModeH3Dns
			transport.targetMode = targetMode
		}
	}
	if transport.usesProxyH3() {
		transport.configureProxyH3()
	}
	if transport.usesProxyH3() && transport.proxyH3Resolver == nil {
		// Without all three proxy capabilities, retain the H1-only policy.
		for _, h3Mode := range []TransportMode{TransportModeH3, TransportModeH3Dns, TransportModeH3DnsPump} {
			delete(transport.modePreferences, h3Mode)
		}
		if len(transport.modePreferences) == 0 {
			transport.modePreferences[TransportModeH1] = DefaultTransportModePreferences()[TransportModeH1]
		}
		switch targetMode {
		case TransportModeH3, TransportModeH3Dns, TransportModeH3DnsPump:
			log.Infof("[t]%s is not available through a proxy; using h1\n", targetMode)
			targetMode = TransportModeH1
			transport.targetMode = targetMode
		}
	}
	transport.h3Gate = newPlatformH3Gate(transport)
	h1Enabled := targetMode == TransportModeH1 ||
		(targetMode == TransportModeAuto &&
			transport.modePreference(TransportModeH1) != modePreferenceNone)
	h3Enabled := targetMode == TransportModeH3 || targetMode == TransportModeH3Dns ||
		targetMode == TransportModeH3DnsPump ||
		(targetMode == TransportModeAuto &&
			(transport.modePreference(TransportModeH3) != modePreferenceNone ||
				transport.modePreference(TransportModeH3Dns) != modePreferenceNone ||
				transport.modePreference(TransportModeH3DnsPump) != modePreferenceNone))
	if settings.PlatformTransportBudget != nil {
		if h1Enabled {
			transport.h1BudgetReservation = settings.PlatformTransportBudget.register(
				platformTransportBudgetH1,
				transport.h1BudgetByteCount(),
				true,
			)
		}
		// registered now, acquired once the transport is first released
		transport.h1ClaimDeferred.Store(
			transport.h1BudgetReservation != nil && settings.StartDisabled && !settings.AcquireH1ClaimWhileDisabled,
		)
		if h3Enabled {
			nestedByteCount := transport.h3NestedMemoryByteCount()
			if 0 < nestedByteCount {
				transport.h3NestedBudget = NewPlatformTransportBudget(nestedByteCount, 0)
			}
			h3BudgetClass := platformTransportBudgetH3Explicit
			if targetMode == TransportModeAuto {
				h3BudgetClass = platformTransportBudgetH3Auto
			}
			transport.h3BudgetReservation = settings.PlatformTransportBudget.registerWithPriority(
				h3BudgetClass,
				transport.h3BudgetByteCount()+nestedByteCount,
				!h1Enabled,
				settings.PlatformTransportBudgetPriority,
			)
		}
	}
	// a host network path change kicks the live connection so the re-dial
	// happens now instead of after a ping/write timeout notices the dead path.
	// unsubscribe rides the run loop exit (ctx cancel), not just Close — most
	// owners tear transports down by canceling the client ctx.
	transport.unsubNetworkChange = AddNetworkChangeListener(transport.Kick)
	// turning always use extenders on re-dials the live connection now, so a
	// direct one does not outlive the change
	transport.unsubAlwaysUseExtenders = func() {}
	if clientStrategy != nil {
		transport.unsubAlwaysUseExtenders = clientStrategy.addAlwaysUseExtendersListener(transport.Kick)
	}
	if transport.pinned() {
		// the initial hold is in place before any runner can dial, so a
		// pinned transport on a device without its family never dials once
		transport.refreshFamilyHold()
		go HandleError(transport.runFamilyHoldWatcher, cancel)
	}
	go HandleError(func() {
		defer close(transport.done)
		defer transport.unsubNetworkChange()
		defer transport.unsubAlwaysUseExtenders()
		if transport.proxyH3Resolver != nil {
			defer transport.proxyH3Resolver.close()
		}
		transport.run()
	}, cancel)
	return transport
}

// cloneClientAuth transfers a caller-owned auth value into transport ownership.
// PlatformTransport historically requires non-nil auth and intentionally keeps
// that fail-fast contract.
func cloneClientAuth(auth *ClientAuth) *ClientAuth {
	cloned := *auth
	return &cloned
}

// authSnapshot returns one coherent auth generation for a connection attempt.
func (self *PlatformTransport) authSnapshot() ClientAuth {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return *self.auth
}

// SetAuth installs an immutable snapshot for future connections. An existing
// authenticated connection keeps its generation until it reconnects. A
// different credential ends the hold on a refused one
// (transport_credential_refusal.go).
func (self *PlatformTransport) SetAuth(auth *ClientAuth) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()

		self.auth = cloneClientAuth(auth)
	}()
	if self.credentialRefusalHold != nil {
		self.credentialRefusalHold.release(auth.ByJwt)
	}
}

// setModeAvailable records whether a mode has a live connection, waking the
// election loop (`run`) when that changes. The notify is issued in the same
// locked scope as the mutation, and only on an actual change: an unconditional
// notify would wake the loop on every reconnect churn for no new decision.
func (self *PlatformTransport) setModeAvailable(mode TransportMode, available bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if self.availableModes[mode] == available {
		return
	}
	self.availableModes[mode] = available
	self.availableModeMonitor.NotifyAll()
}

func (self *PlatformTransport) modesAvailable() (map[TransportMode]bool, chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	return maps.Clone(self.availableModes), self.availableModeMonitor.NotifyChannel()
}

// setActiveMode publishes the elected mode. It notifies the mode gates and the
// inactive-drain watchdogs — but deliberately not the election loop, which is
// the caller: watching what it writes would wake it in a cycle.
func (self *PlatformTransport) setActiveMode(mode TransportMode) {
	self.mode.Set(mode)
}

func (self *PlatformTransport) activeMode() (TransportMode, chan struct{}) {
	return self.mode.Get()
}

// transportModePreferences ranks the default real transport modes. LOWER IS BETTER (see
// isBetterMode). TransportModeNone is deliberately NOT a key: modePreference
// ranks it, and any unknown mode, worse than every real mode. Leaving it out of
// the table and reading the map directly scored it 0 — better than everything —
// which is why no mode gate ever parked and the election could not distinguish
// "no transport" from "the best transport".
//
// Four strict production tiers: H1, direct H3, H3-over-DNS, then DNS-pump.
// Custom policies may still tie modes; the election is sticky among equals.
//
// This table previously had the tiers inverted — it made h3dnspump the most
// preferred mode — contradicting the mode constants, which are declared "in
// order of increasing preference". Nothing enforced the ordering then (the mode
// was never elected at all), so the inversion was inert; the gates enforce it now.
var transportModePreferences = DefaultTransportModePreferences()

// modePreferenceNone ranks TransportModeNone — the absence of a transport — and
// any mode missing from the table as worse than every real mode.
const modePreferenceNone = math.MaxInt

func modePreference(mode TransportMode) int {
	if preference, ok := transportModePreferences[mode]; ok {
		return preference
	}
	return modePreferenceNone
}

func (self *PlatformTransport) modePreference(mode TransportMode) int {
	preferences := self.modePreferences
	if preferences == nil {
		preferences = transportModePreferences
	}
	if preference, ok := preferences[mode]; ok {
		return preference
	}
	return modePreferenceNone
}

func (self *PlatformTransport) orderedModes() []TransportMode {
	preferences := self.modePreferences
	if preferences == nil {
		preferences = transportModePreferences
	}
	orderedModes := slices.Collect(maps.Keys(preferences))
	slices.SortFunc(orderedModes, func(a TransportMode, b TransportMode) int {
		preferenceA := self.modePreference(a)
		preferenceB := self.modePreference(b)
		if preferenceA < preferenceB {
			return -1
		} else if preferenceB < preferenceA {
			return 1
		}
		return strings.Compare(string(a), string(b))
	})
	return orderedModes
}

// modeInitialDelay returns one ModeInitialDelay per distinct preference tier,
// not per numeric gap. Custom priorities 10 and 100 therefore remain a one-step
// fallback rather than accidentally waiting 90 intervals.
func (self *PlatformTransport) modeInitialDelay(mode TransportMode) time.Duration {
	priority := self.modePreference(mode)
	if priority == modePreferenceNone {
		return 0
	}
	preferences := self.modePreferences
	if preferences == nil {
		preferences = transportModePreferences
	}
	tiers := []int{}
	for _, candidatePriority := range preferences {
		if !slices.Contains(tiers, candidatePriority) {
			tiers = append(tiers, candidatePriority)
		}
	}
	slices.Sort(tiers)
	return time.Duration(slices.Index(tiers, priority)) * self.settings.ModeInitialDelay
}

func (self *PlatformTransport) runMode(mode TransportMode, initialDelay time.Duration) {
	switch mode {
	case TransportModeH1:
		self.runH1(initialDelay)
	case TransportModeH3:
		self.runH3(self.ctx, TransportModeH3, initialDelay, 1)
	case TransportModeH3Dns:
		self.runH3(self.ctx, TransportModeH3Dns, initialDelay, self.settings.PtDnsSlowMultiple)
	case TransportModeH3DnsPump:
		self.runH3(self.ctx, TransportModeH3DnsPump, initialDelay, self.settings.PtDnsSlowMultiple)
	}
}

func (self *PlatformTransport) runH3Mode(
	ctx context.Context,
	mode TransportMode,
	initialDelay time.Duration,
) {
	if self.settings.runH3ModeForTest != nil {
		self.settings.runH3ModeForTest(ctx, mode, initialDelay)
		return
	}
	switch mode {
	case TransportModeH3:
		self.runH3(ctx, TransportModeH3, initialDelay, 1)
	case TransportModeH3Dns:
		self.runH3(ctx, TransportModeH3Dns, initialDelay, self.settings.PtDnsSlowMultiple)
	case TransportModeH3DnsPump:
		self.runH3(ctx, TransportModeH3DnsPump, initialDelay, self.settings.PtDnsSlowMultiple)
	}
}

func isH3TransportMode(mode TransportMode) bool {
	switch mode {
	case TransportModeH3, TransportModeH3Dns, TransportModeH3DnsPump:
		return true
	default:
		return false
	}
}

func (self *PlatformTransport) startH3ModeGroup(modes []TransportMode, auto bool) {
	if len(modes) == 0 {
		return
	}
	self.startModeRunner(func() {
		reservation := self.h3BudgetReservation
		if reservation != nil {
			defer reservation.Release()
		}
		// an Auto group holds its optional lease only while one of its modes
		// would dial: while every mode stands down for a better active mode,
		// the lease stays with the budget (HoldAutoH3LeaseWhileStoodDown)
		standDownYields := auto && reservation != nil && !self.settings.HoldAutoH3LeaseWhileStoodDown
		for self.ctx.Err() == nil {
			// a held transport neither dials nor holds an optional lease
			if !self.waitDialAdmission(self.ctx) {
				return
			}
			// fork: a gated auxiliary H3 holds no budget reservation and opens no
			// socket until the runtime gate is switched on
			if self.h3GroupGated(modes) && !self.waitH3EnabledFor(TransportModeH3) {
				return
			}
			proxyChanged, ready := self.waitProxyH3UDP(self.ctx)
			if !ready {
				return
			}
			if standDownYields && !self.waitH3ModesWouldDial(self.ctx, modes) {
				return
			}
			if reservation != nil && !reservation.Acquire(self.ctx) {
				return
			}

			groupCtx, cancelGroup := context.WithCancel(self.ctx)
			if self.h3NestedBudget != nil {
				groupCtx = context.WithValue(groupCtx, platformTransportNestedBudgetContextKey{}, self.h3NestedBudget)
			}
			var waitGroup sync.WaitGroup
			for _, mode := range modes {
				mode := mode
				initialDelay := time.Duration(0)
				if auto {
					initialDelay = self.modeInitialDelay(mode)
				}
				waitGroup.Add(1)
				go HandleError(func() {
					defer waitGroup.Done()
					self.runH3Mode(groupCtx, mode, initialDelay)
					// A carrier runner is normally process-lifetime. Preserve the old
					// fail-closed behavior for an unexpected return, but not for an
					// intentional budget preemption of this H3 group.
					if groupCtx.Err() == nil {
						self.cancel()
					}
				}, self.cancel)
			}
			groupDone := make(chan struct{})
			go func() {
				waitGroup.Wait()
				close(groupDone)
			}()

			var preempt <-chan struct{}
			if reservation != nil {
				preempt = reservation.PreemptNotify()
			}
			// a hold (the owner disabled the transport, or a pinned family
			// went away) stops the runners and yields the optional lease
			// exactly like a preemption, so a parked transport retains no H3
			// working set. The runners restart when the hold lifts.
			held, holdNotify := self.heldNotify()
			if held {
				closed := make(chan struct{})
				close(closed)
				holdNotify = closed
			}
			preempted := false
			heldNow := false
			proxyRevoked := false
			stoodDown := false
		watch:
			for {
				// every mode standing down for a better active mode, with no
				// connection left to drain, stops the runners and yields the
				// lease as a hold does; a mode that would dial again acquires
				// it again
				var modeNotify chan struct{}
				var availableNotify chan struct{}
				if standDownYields {
					var standDown bool
					standDown, modeNotify, availableNotify = self.h3ModesStoodDown(modes)
					if standDown {
						stoodDown = true
						break watch
					}
				}
				select {
				case <-self.ctx.Done():
					break watch
				case <-groupDone:
					break watch
				case <-preempt:
					preempted = true
					break watch
				case <-holdNotify:
					heldNow = true
					break watch
				case <-proxyChanged:
					proxyRevoked = true
					break watch
				case <-modeNotify:
				case <-availableNotify:
				}
			}
			cancelGroup()
			waitGroup.Wait()
			if proxyRevoked {
				self.proxyH3Resolver.closeIdleConnections()
			}
			if self.ctx.Err() != nil || (!preempted && !heldNow && !proxyRevoked && !stoodDown) {
				return
			}
			// Routes and sockets are gone before the accounting lease is
			// yielded. The pending reservation will reacquire when the higher-
			// precedence claimant leaves, or when the hold lifts. An explicit
			// H3 claim cannot yield and simply stays acquired across a hold.
			if reservation != nil {
				yielded := reservation.Yield()
				if preempted && !yielded {
					return
				}
			}
		}
	})
}

// electAvailableMode is the pure Auto transition decision. Keeping the
// decision separate from runner startup and notifications gives policy
// transitions one deterministic module: retain an available current mode
// unless a strictly higher-priority mode is available, otherwise fall back to
// the best live mode (or None). Equal custom priorities remain sticky.
func (self *PlatformTransport) electAvailableMode(
	activeMode TransportMode,
	available map[TransportMode]bool,
) TransportMode {
	bestMode := TransportModeNone
	for _, mode := range self.orderedModes() {
		if available[mode] {
			bestMode = mode
			break
		}
	}
	if !available[activeMode] || self.isBetterMode(bestMode, activeMode) {
		return bestMode
	}
	return activeMode
}

// runModeElection owns Auto promotion/fallback. setModeAvailable notifies this
// loop; setActiveMode intentionally notifies only carrier gates so the loop
// cannot wake itself and spin.
func (self *PlatformTransport) runModeElection(ctx context.Context) {
	for {
		available, notify := self.modesAvailable()
		self.setActiveMode(self.electAvailableMode(self.mode.Value(), available))
		select {
		case <-notify:
		case <-ctx.Done():
			return
		}
	}
}

func (self *PlatformTransport) run() {
	defer func() {
		self.cancel()
		self.runWaitGroup.Wait()
		// Keep H1 admission until every mode has closed its native graph.
		// A separate later defer would release it before this join.
		self.h1BudgetReservation.Release()
		// H3 may never start when required H1 admission is canceled.
		self.h3BudgetReservation.Release()
	}()
	if self.h1BudgetReservation != nil {
		if self.h1ClaimDeferred.Load() {
			if !self.waitFirstRelease(self.ctx) {
				return
			}
			self.h1ClaimDeferred.Store(false)
		}
		if !self.h1BudgetReservation.Acquire(self.ctx) {
			return
		}
	}

	switch self.targetMode {
	case TransportModeAuto:
		h3Modes := []TransportMode{}
		for _, mode := range self.orderedModes() {
			mode := mode
			if isH3TransportMode(mode) && self.h3BudgetReservation != nil {
				h3Modes = append(h3Modes, mode)
				continue
			}
			initialDelay := self.modeInitialDelay(mode)
			self.startModeRunner(func() {
				self.runMode(mode, initialDelay)
			})
		}
		self.startH3ModeGroup(h3Modes, true)
	case TransportModeH3, TransportModeH1, TransportModeH3Dns, TransportModeH3DnsPump:
		if isH3TransportMode(self.targetMode) && self.h3BudgetReservation != nil {
			self.startH3ModeGroup([]TransportMode{self.targetMode}, false)
		} else {
			self.startModeRunner(func() {
				self.runMode(self.targetMode, 0)
			})
		}
	}

	self.runModeElection(self.ctx)
}

// Waits until the transport is first released to dial: neither its owner nor
// its family holds it. A transport constructed disabled defers its required h1
// claim until then (AcquireH1ClaimWhileDisabled). False means the transport is
// closing.
func (self *PlatformTransport) waitFirstRelease(ctx context.Context) bool {
	for {
		held, notify := self.held.Get()
		if !held {
			return true
		}
		if self.settings.firstReleaseWaitForTest != nil {
			self.settings.firstReleaseWaitForTest()
		}
		select {
		case <-ctx.Done():
			return false
		case <-notify:
		}
	}
}

// Whether every one of the h3 modes stands down for a strictly better active
// mode, and the channel that closes when the active mode changes. An Auto
// group whose modes all stand down dials nothing on its optional lease
// (HoldAutoH3LeaseWhileStoodDown).
func (self *PlatformTransport) h3ModesStandDown(modes []TransportMode) (bool, chan struct{}) {
	activeMode, notify := self.activeMode()
	for _, mode := range modes {
		if !self.isBetterMode(activeMode, mode) {
			return false, notify
		}
	}
	return true, notify
}

// Whether every one of the h3 modes stands down and none of them still has a
// connection: a superseded carrier keeps its connection until the inactive
// drain ends it, and carries what is in flight meanwhile. The channels close
// when the active mode and when the available modes change.
func (self *PlatformTransport) h3ModesStoodDown(modes []TransportMode) (bool, chan struct{}, chan struct{}) {
	available, availableNotify := self.modesAvailable()
	standDown, modeNotify := self.h3ModesStandDown(modes)
	if standDown {
		for _, mode := range modes {
			if available[mode] {
				standDown = false
				break
			}
		}
	}
	return standDown, modeNotify, availableNotify
}

// Waits until one of the h3 modes no longer stands down, so an Auto group
// acquires its optional lease only for a mode that would dial
// (HoldAutoH3LeaseWhileStoodDown). False means the transport is closing.
func (self *PlatformTransport) waitH3ModesWouldDial(ctx context.Context, modes []TransportMode) bool {
	for {
		standDown, notify := self.h3ModesStandDown(modes)
		if !standDown {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-notify:
		}
	}
}

// Starts one owned mode runner. All runners are registered before run can
// reach its cancellation wait, so Wait never races a later Add.
func (self *PlatformTransport) startModeRunner(run func()) {
	self.runWaitGroup.Add(1)
	go HandleError(func() {
		defer self.runWaitGroup.Done()
		run()
	}, self.cancel)
}

// returns true is other is better than current
// isBetterMode reports whether mode is strictly preferred over other. Lower
// preference values are better; TransportModeNone is worse than everything.
func isBetterMode(mode TransportMode, other TransportMode) bool {
	return modePreference(mode) < modePreference(other)
}

func (self *PlatformTransport) isBetterMode(mode TransportMode, other TransportMode) bool {
	return self.modePreference(mode) < self.modePreference(other)
}

// standDown reports whether a transport running mode should stand down because a
// strictly better mode is currently active, along with the channel that closes
// when the active mode changes. A transport runs when it is the active mode, or
// when nothing better than it is active — including at startup, where the active
// mode is TransportModeNone (worse than every real mode) precisely so that the
// first transport is admitted and can make itself available.
//
// The gates previously asked isBetterMode(myMode, activeMode) — standing down
// when the transport was BETTER than what was active, exactly backwards. It was
// masked because TransportModeNone scored best, so the predicate was always
// false and no transport ever stood down.
func (self *PlatformTransport) standDown(mode TransportMode) (bool, chan struct{}) {
	activeMode, notify := self.activeMode()
	return self.isBetterMode(activeMode, mode), notify
}

func (self *PlatformTransport) h1MaxMessageByteCount() int64 {
	if 0 < self.settings.H1MaxMessageByteCount {
		return self.settings.H1MaxMessageByteCount
	}
	if self.framerSettings != nil && 0 < self.framerSettings.MaxMessageLen {
		return int64(self.framerSettings.MaxMessageLen)
	}
	return DefaultClientSettings().MinimumMessageLenLimit()
}

func (self *PlatformTransport) h1BudgetByteCount() ByteCount {
	if 0 < self.settings.H1BudgetByteCount {
		return self.settings.H1BudgetByteCount
	}
	return MemoryScaledByteCount(kib(512), kib(256))
}

func (self *PlatformTransport) h3BudgetByteCount() ByteCount {
	if 0 < self.settings.H3BudgetByteCount {
		return self.settings.H3BudgetByteCount
	}
	return defaultH3BudgetByteCount()
}

func (self *PlatformTransport) h3SocketReadBufferByteCount() ByteCount {
	if 0 < self.settings.H3SocketReadBufferByteCount {
		return self.settings.H3SocketReadBufferByteCount
	}
	return MemoryScaledByteCount(mib(1), kib(256))
}

func (self *PlatformTransport) h3SocketWriteBufferByteCount() ByteCount {
	if 0 < self.settings.H3SocketWriteBufferByteCount {
		return self.settings.H3SocketWriteBufferByteCount
	}
	return MemoryScaledByteCount(mib(1), kib(256))
}

// runInactiveDrain bounds a carrier only after a strictly better mode has
// superseded it. Control frames and keepalives never reset the quiet interval;
// callers increment the counters only for routed payload. Even continuous
// payload cannot retain the fallback beyond the absolute deadline.
func (self *PlatformTransport) runInactiveDrain(
	ctx context.Context,
	mode TransportMode,
	slowMultiple int,
	readCounter *atomic.Uint64,
	writeCounter *atomic.Uint64,
	cancel context.CancelFunc,
) {
	quietTimeout := time.Duration(slowMultiple) * self.settings.InactiveDrainTimeout
	if quietTimeout <= 0 {
		quietTimeout = time.Millisecond
	}
	maxTimeout := time.Duration(slowMultiple) * self.settings.InactiveDrainMaxTimeout
	if maxTimeout <= 0 {
		maxTimeout = 2 * quietTimeout
	}

	var supersededSince time.Time
	var startReadCount uint64
	var startWriteCount uint64
	for {
		activeMode, notify := self.activeMode()
		if !self.isBetterMode(activeMode, mode) {
			supersededSince = time.Time{}
			select {
			case <-ctx.Done():
				return
			case <-notify:
			}
			continue
		}

		if supersededSince.IsZero() {
			supersededSince = time.Now()
			startReadCount = readCounter.Load()
			startWriteCount = writeCounter.Load()
		}
		remaining := maxTimeout - time.Since(supersededSince)
		if remaining <= 0 {
			cancel()
			return
		}
		wait := min(quietTimeout, remaining)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-notify:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			continue
		case <-timer.C:
		}

		if maxTimeout <= time.Since(supersededSince) ||
			(readCounter.Load() == startReadCount && writeCounter.Load() == startWriteCount) {
			cancel()
			return
		}
		startReadCount = readCounter.Load()
		startWriteCount = writeCounter.Load()
	}
}

func (self *PlatformTransport) runH1(initialTimeout time.Duration) {
	// connect and update route manager for this transport
	defer self.cancel()

	if 0 < initialTimeout {
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(initialTimeout):
		}
	}

	// hadConnection marks the iteration immediately after a connection ran and
	// died: only that first re-dial takes the reconnect fast path
	// (NextReconnectTime); a failed re-dial clears it, so retries fall back to
	// the serialized NextConnectTime pacing.
	hadConnection := false
	// fork: a platform that accepts the connection and then drops it must not make
	// this transport redial the moment it ends (transport_flap_guard.go)
	flaps := newFlapGuard(self.settings.FlapStableAfter, self.settings.ReconnectTimeout, self.settings.FlapBackoffMax, self.proxySourceLabel() != "direct")

	for {
		// stand down while a strictly better mode is active
		func() {
			for {
				standDown, notify := self.standDown(TransportModeH1)
				if !standDown {
					return
				}
				select {
				case <-self.ctx.Done():
					return
				case <-notify:
				}
			}
		}()
		if !self.waitDialAdmission(self.ctx) {
			return
		}
		auth := self.authSnapshot()
		// read after the auth snapshot (transport_client_limit.go)
		clientLimitResetGeneration := self.clientLimitResetGeneration()
		clientId, _ := auth.ClientId()
		// taken before the dial (runPlatformAuthWatch)
		platformAuthRefusalChanged := self.clientStrategy.PlatformAuthPolicy().refusalChanged()

		reconnect := NewReconnect(self.settings.ReconnectTimeout)
		// the extender the winning dialer used, zero for a direct dial (K1).
		// Written by the single dial below and read by the connection it
		// produced, both on this goroutine.
		var dialExtenderIp netip.Addr
		// fork: what this attempt cost (dial fan-out, handshake bytes), fed to the
		// connect governor after the dial (reconnect_governor.go)
		attemptStats := &attemptStats{}
		connect := func() (H1MessageConn, error) {
			header := http.Header{}
			applyEgressProxyHeader(header, self.clientStrategy)
			if self.settings.V2H1Auth {
				header.Add("Authorization", fmt.Sprintf("Bearer %s", auth.ByJwt))
				header.Add("X-UR-AppVersion", auth.AppVersion)
				header.Set(ClientInfoHeader, auth.ClientInfo.Json())
				header.Set("X-UR-StreamLeaseVersion", "1")
				header.Add("X-UR-InstanceId", auth.InstanceId.String())
				header.Add("X-UR-TransportVersion", fmt.Sprintf("%d", TransportVersion))
				self.applyIntentHeader(header)
				applyProvideIntentHeader(header, auth)
			}

			ws, dialerInfo, err := self.clientStrategy.H1DialContextWithDialer(
				withAttemptStats(self.dialContext(self.ctx), attemptStats),
				self.platformUrl,
				header,
				int(self.h1MaxMessageByteCount()),
				self.settings.EnableH1Plus && self.settings.V2H1Auth && self.h1MaxMessageByteCount() <= math.MaxUint16,
				self.settings.H1PlusStats,
			)
			if err != nil {
				return nil, err
			}
			if dialerInfo != nil {
				dialExtenderIp = dialerInfo.ExtenderIp
			}
			ws.SetReadLimit(self.h1MaxMessageByteCount())

			success := false
			defer func() {
				if !success {
					ws.Close()
				}
			}()

			if !self.settings.V2H1Auth {
				authBytes, err := EncodeFrame(&protocol.Auth{
					ByJwt:              auth.ByJwt,
					AppVersion:         auth.AppVersion,
					ClientInfo:         auth.ClientInfo.Json(),
					StreamLeaseVersion: 1,
					InstanceId:         auth.InstanceId.Bytes(),
					IpFamily:           self.authIntent(),
					ProvideIntent:      auth.ProvideIntent,
				}, self.settings.ProtocolVersion)
				if err != nil {
					return nil, err
				}
				defer MessagePoolReturn(authBytes)
				if self.settings.AuthFrameObserver != nil {
					self.settings.AuthFrameObserver(authBytes)
				}

				if err := ws.SetWriteDeadline(time.Now().Add(self.settings.AuthTimeout)); err != nil {
					return nil, err
				}
				if err := ws.WriteMessage(websocket.BinaryMessage, authBytes); err != nil {
					return nil, err
				}
				if err := ws.SetReadDeadline(time.Now().Add(self.settings.AuthTimeout)); err != nil {
					return nil, err
				}
				if messageType, message, err := ws.ReadMessage(); err != nil {
					return nil, err
				} else {
					// verify the auth echo
					switch messageType {
					case websocket.BinaryMessage:
						if reason, ok := transportCloseReason(message); ok {
							// the platform refused the credential instead of
							// echoing it (transport_credential_refusal.go)
							if cause := validAuthorizationClose(int(reason) + 4000); definitiveAuthorizationClose(cause) {
								return nil, &transportAuthorizationRefusal{cause: cause}
							}
						}
						if !bytes.Equal(authBytes, message) {
							return nil, fmt.Errorf("Auth response error: bad bytes.")
						}
					default:
						return nil, fmt.Errorf("Auth response error.")
					}
				}
			}

			success = true
			return ws, nil
		}

		// a transport that was connected and just died takes the reconnect
		// fast path (small independent jitter, capped concurrency) instead of
		// the shared serializing staircase; see NextReconnectTime. The release
		// frees the fast-path slot as soon as the dial attempt completes, on
		// every exit path.
		// cancelConnect gives the staircase reservation back if this wait is
		// cancelled before the dial happens; it must NOT be called once the
		// dial proceeds — see NextConnectTime. A pinned transport paces
		// itself and returns no-ops for both.
		connectTime, releaseReconnect, cancelConnect := self.nextDialTime(hadConnection)
		hadConnection = false
		if connectDelay := connectTime.Sub(time.Now()); 0 < connectDelay {
			finishRetry := func() {}
			if self.pinned() {
				finishRetry = self.settings.H1ConnectionStats.trackRetry(connectDelay)
			}
			select {
			case <-self.ctx.Done():
				finishRetry()
				releaseReconnect()
				cancelConnect()
				return
			case <-self.kickMonitor.NotifyChannel():
				// network changed while waiting to dial: any pacing computed
				// for the old path is meaningless — dial now over the new one
			case <-time.After(connectDelay):
			}
			finishRetry()
		}

		// fork: while the backend is failing, a disconnected proxy waits its turn
		// under the shared attempt budget; the direct path never waits
		// (a family-pinned transport paces itself and is no evidence about the
		// backend, so it neither waits on nor feeds the shared budget)
		if !self.pinned() {
			proxyIndex, proxied := self.proxyIndex()
			if !admitConnect(self.ctx, !proxied || proxyIndex == 0, proxyIndex) {
				releaseReconnect()
				cancelConnect()
				return
			}
		}

		var ws H1MessageConn
		var err error
		dialStart := time.Now()
		self.familyNoteAttempt(TransportModeH1)
		if self.log.V(2).Enabled() {
			ws, err = TraceWithReturnError(fmt.Sprintf("[t]connect %s", clientId), connect)
		} else {
			ws, err = connect()
		}
		releaseReconnect()
		if err != nil {
			self.familyNoteConnectFailed(TransportModeH1, err, time.Since(dialStart))
		}
		// fork: governor feed for every attempt, success or failure. Local
		// teardown is not a backend outcome, and a canceled dial's error can
		// miss context.Canceled when it was snapshotted before the cancel.
		if !self.pinned() && (err == nil || self.ctx.Err() == nil) {
			connectGov.recordAttempt(classifyConnectError(err, attemptStats), attemptStats)
		}
		if err != nil {
			// a definitive refusal of the credential holds it before the next
			// dial; the backend answered, so it is no dial failure either
			// (transport_credential_refusal.go)
			refusal := credentialRefusalCause(err)
			if refusal != 0 {
				self.noteCredentialRefusal(TransportModeH1, auth.ByJwt, refusal)
				// fork: a refusal is not an auth failure, but the revoked
				// identity safety net must still see it
				if idx, ok := self.proxyIndex(); ok && !self.pinned() {
					RecordProxyCredentialRefusal(idx)
				}
			}
			// a canceled dial is local teardown -- this transport or its owner
			// shutting down mid-connect -- not a backend signal. Without this
			// carve-out, closing a multi-client window cancels many transports
			// at once and the burst of canceled dials trips the degraded
			// threshold with fresh timestamps, so the NEXT session starts
			// gated. The contract OOB path makes the same carve-out on
			// client.Done.
			if self.ctx.Err() == nil && refusal == 0 {
				self.noteDialFailure(err)
				// fork: the proxy health record (identity eviction, reaper); a
				// pinned transport's failure is about one family, not the identity
				if idx, ok := self.proxyIndex(); ok && !self.pinned() {
					RecordProxyAuthFailure(idx, err)
				}
			}
			// err here is the strategy's exhaustion, whose own message names
			// no cause; a pinned transport also classified each dialer
			// attempt's typed error through the observer in dialContext
			// (noteDialError)
			self.logAuthError(clientId, TransportModeH1, err)
			var pulse <-chan struct{}
			if platformDialRefusalWait(err, nil) <= 0 {
				pulse = Pulse()
			}
			retryDelay := self.dialRetryDelay(reconnect, err)
			finishRetry := self.settings.H1ConnectionStats.trackRetry(retryDelay)
			select {
			case <-self.ctx.Done():
				finishRetry()
				return
			case <-self.kickMonitor.NotifyChannel():
				finishRetry()
				// network changed: the failed dial was likely on the dead
				// path — retry now over the new one instead of waiting out
				// the backoff, and take the reconnect fast path (a network
				// change is a legitimate fresh start, not staircase churn)
				self.noteKick()
				hadConnection = true
				continue
			case <-afterDelay(retryDelay):
				finishRetry()
				continue
			case <-pulse:
				finishRetry()
				// fork: every backing-off transport hears the pulse at the same
				// instant; spread the retries so the hour does not begin with a herd
				if !waitPulseJitter(self.ctx) {
					return
				}
				self.noteKick()
				self.clientStrategy.ResetHealth()
				continue
			}
		}

		// auth succeeded: the backend is reachable
		carrier := "websocket"
		if _, framed := unobservedH1MessageConn(ws).(*FramedMessageConn); framed {
			carrier = "h1plus"
		}
		familySessionH1 := self.familyNoteConnected(TransportModeH1, carrier, ws.UnderlyingConn().LocalAddr(), ws.UnderlyingConn().RemoteAddr(), time.Since(dialStart))
		var endCause familyEndCause
		self.noteDialSuccess()

		c := func() {
			defer ws.Close()

			self.setModeAvailable(TransportModeH1, true)
			defer self.setModeAvailable(TransportModeH1, false)

			handleCtx, handleCancel := context.WithCancel(self.ctx)
			defer handleCancel()

			// The connection owns every worker it starts. Registration happens
			// synchronously before cleanup can Wait, and the outer wrapper keeps
			// panic rescue handlers inside the owned lifetime.
			var connectionWaitGroup sync.WaitGroup
			startConnectionWorker := func(run func(), handlers ...any) {
				connectionWaitGroup.Add(1)
				go func() {
					defer connectionWaitGroup.Done()
					HandleError(run, handlers...)
				}()
			}

			// a network-change kick closes this connection so the loop
			// re-dials over the new path immediately (see Kick), and a client
			// limit hold closes it with the rest of the client
			// (transport_client_limit.go). the ws.Close is what unblocks a
			// reader/writer parked in a socket call that handleCancel alone
			// cannot wake.
			kick := self.kickMonitor.NotifyChannel()
			if alwaysUseExtenders, _ := self.clientStrategy.alwaysUseExtendersNotify(); alwaysUseExtenders && !dialExtenderIp.IsValid() {
				// The setting turned on while this H1 dial was in flight, before
				// this connection subscribed to the kick notice.
				handleCancel()
				ws.Close()
			}
			startConnectionWorker(func() {
				self.runConnectionWatch(handleCtx, kick, func(reason string) {
					handleCancel()
					ws.Close()
				})
			})

			startConnectionWorker(func() {
				self.runPlatformAuthWatch(handleCtx, platformAuthRefusalChanged, ws.UnderlyingConn(), func() {
					handleCancel()
					ws.Close()
				})
			})

			var readCounter atomic.Uint64
			var writeCounter atomic.Uint64
			send := make(chan []byte, self.settings.TransportBufferSize)
			receive := make(chan []byte, self.settings.TransportBufferSize)
			controlSend := make(chan []byte, self.settings.TransportBufferSize)
			var ackPrioritySend chan []byte
			ackPriorityBufferSize := min(
				max(0, self.settings.H1AckPriorityBufferSize),
				max(0, self.settings.TransportBufferSize),
			)
			if 0 < ackPriorityBufferSize {
				ackPrioritySend = make(chan []byte, ackPriorityBufferSize)
			}

			drain := func(c chan []byte) {
				for {
					select {
					case message, ok := <-c:
						if !ok {
							return
						}
						MessagePoolReturn(message)
					default:
						return
					}
				}
			}

			var exportedSend chan []byte
			// note: this should be false in production
			//       it seems better to potentially leak messages than to
			//       have an extra inefficiency on the packet path
			if DebugCloseSend {
				// use zero buffer here so that the transport can stop accepting and not drop messages
				exportedSend = make(chan []byte)
				startConnectionWorker(func() {
					defer func() {
						handleCancel()
						close(send)
						drain(send)
					}()
					for {
						select {
						case <-handleCtx.Done():
							return
						case message, ok := <-exportedSend:
							if !ok {
								return
							}
							select {
							case <-handleCtx.Done():
								MessagePoolReturn(message)
								return
							case send <- message:
							}
						}
					}
				}, func() {
					handleCancel()
					close(send)
					drain(send)
				})
			} else {
				exportedSend = send
			}
			if ackPrioritySend != nil {
				registerH1AckPriorityRoute(exportedSend, ackPrioritySend)
			}

			// the platform can route any destination,
			// since every client has a platform transport
			var sendTransport Transport
			var receiveTransport Transport
			if self.settings.TransportGenerator != nil {
				sendTransport, receiveTransport = self.settings.TransportGenerator()
			} else {
				sendTransport = NewSendGatewayTransportWithType(TransportTypeH1)
				receiveTransport = NewReceiveGatewayTransportWithType(TransportTypeH1)
			}

			self.routeManager.UpdateTransport(sendTransport, []Route{exportedSend})
			if self.settings.SendRouteObserver != nil {
				self.settings.SendRouteObserver(sendTransport, exportedSend, true)
			}
			self.routeManager.UpdateTransportWithProperties(
				receiveTransport,
				[]Route{receive},
				TransferCarrierProperties{
					ReceiveReliability: CarrierReliabilityReliable,
				},
			)
			// the extender carrying this connection is published for exactly
			// its lifetime, so the ips and the directory's in-use count follow
			// the connection rather than the dial (K1, K4). Acquire both before
			// announcing readiness; withdraw readiness before releasing them.
			releaseExtenderIp := self.holdExtenderIp(dialExtenderIp)
			releaseH1ConnectionStats := self.settings.H1ConnectionStats.connected(ws)
			h1Progress := newH1PhysicalProgress(self.settings.ProgressObserver, clientId, ws)
			// The carrier kind cannot change after the upgrade is settled, so
			// the payload counter pair is picked here once per connection and
			// each message costs one add on that pair, with no branch on kind.
			h1Framed := false
			if framed, ok := unobservedH1MessageConn(ws).(*FramedMessageConn); ok {
				framed.progress = h1Progress
				h1Framed = true
			}
			h1Carried := h1ModeStats.counters(h1Framed)
			self.setRegistered(true)
			// fork: the H1 connection is the proxy health signal (scout, reaper,
			// grade governor) and the [health] live proxy count; the auxiliary H3
			// transport never feeds either
			self.noteIdentityTransportUp()

			defer func() {
				self.noteIdentityTransportDown()
				self.setRegistered(false)
				releaseH1ConnectionStats()
				releaseExtenderIp()
				// Stop new priority admissions before retiring the public route.
				// RemoveTransport then joins any writer that already acquired the
				// old snapshot, so the final drain cannot race an enqueue.
				unregisterH1AckPriorityRoute(exportedSend)
				self.routeManager.RemoveTransport(sendTransport)
				if self.settings.SendRouteObserver != nil {
					self.settings.SendRouteObserver(sendTransport, exportedSend, false)
				}
				self.routeManager.RemoveTransport(receiveTransport)
				if self.settings.afterRoutesRemovedForTest != nil {
					self.settings.afterRoutesRemovedForTest()
				}
				handleCancel()
				// Close the socket before joining workers. Context cancellation
				// cannot interrupt a goroutine already blocked in socket I/O.
				ws.Close()
				// Route removal joins admitted selector writes. Joining every
				// connection worker then closes the remaining reader, watcher,
				// and socket-writer ownership before completion is published.
				connectionWaitGroup.Wait()
				h1Progress.event("h1_closed", nil, true, nil)
				// No producer can enqueue after the join, so one deterministic
				// drain releases every pooled message still sitting in either lane.
				drain(send)
				drain(ackPrioritySend)
			}()
			startConnectionWorker(func() {
				self.runInactiveDrain(
					handleCtx,
					TransportModeH1,
					1,
					&readCounter,
					&writeCounter,
					handleCancel,
				)
			}, handleCancel)

			startConnectionWorker(func() {
				defer handleCancel()

				speedTest := false
				pingTimer := time.NewTimer(0)
				defer pingTimer.Stop()
				resetWakeupTimer(pingTimer, self.settings.PingTimeout, self.settings.PingTimeout)

				writeMessage := func(message []byte) error {
					standaloneProgress := h1Progress.prepareWebSocketWrite(message)
					err := ws.WriteMessage(websocket.BinaryMessage, message)
					if standaloneProgress {
						h1Progress.endWrite(err)
					}
					MessagePoolReturn(message)
					if err != nil {
						recordTransportCloseCause(self.proxySourceLabel(), "h1", "write", err) // fork: close-cause metric
						endCause.note(err)
						// note that for websocket a dealine timeout cannot be recovered
						if ok, suppressed := shouldLogWriteErr(); ok {
							if suppressed > 0 {
								self.log.Infof("[ts]%s-> error = %s (%d suppressed)\n", clientId, errText(err), suppressed)
							} else {
								self.log.Infof("[ts]%s-> error = %s\n", clientId, errText(err))
							}
						} else if v := self.log.V(1); v.Enabled() {
							v.Infof("[ts]%s-> error = %s\n", clientId, errText(err))
						}
						return err
					}
					if self.log.V(2).Enabled() {
						self.log.Infof("[ts]%s->\n", clientId)
					}
					return nil
				}
				write := func(message []byte) error {
					if err := ws.SetWriteDeadline(time.Now().Add(self.settings.WriteTimeout)); err != nil {
						MessagePoolReturn(message)
						return err
					}
					return writeMessage(message)
				}
				writePayload := func(message []byte) error {
					if err := write(message); err != nil {
						return err
					}
					writeCounter.Add(1)
					return nil
				}
				writeSendMessage := func(message []byte) error {
					if len(message) <= 16 {
						self.log.Infof("[ts]send message must be >16 bytes (%d)\n", len(message))
						MessagePoolReturn(message)
						return nil
					}
					byteCount := len(message)
					if err := writeMessage(message); err != nil {
						return err
					}
					writeCounter.Add(1)
					h1Carried.addTx(byteCount) // fork: per-mode carried bytes
					if self.settings.EnableH3 {
						h1DirectStats.addTx(byteCount)
					}
					return nil
				}

				writeBatchConn, _ :=
					ws.UnderlyingConn().(*WebSocketWriteBatchConn)
				writeReadySendBatch := func(
					firstMessage []byte,
					firstPriority bool,
				) (sendOpen bool, err error) {
					if framed, ok := unobservedH1MessageConn(ws).(*FramedMessageConn); ok {
						framedOpen, framedErr := writeH1FramedReadyBatch(handleCtx, framed, send, ackPrioritySend, firstMessage, firstPriority, self.settings.WriteTimeout, func(byteCount int) {
							writeCounter.Add(1)
							h1Carried.addTx(byteCount) // fork: per-mode carried bytes
							if self.settings.EnableH3 {
								h1DirectStats.addTx(byteCount)
							}
						})
						return noteFramedWriteError(self, &endCause, framedOpen, framedErr)
					}
					if writeBatchConn == nil {
						if err := ws.SetWriteDeadline(time.Now().Add(self.settings.WriteTimeout)); err != nil {
							MessagePoolReturn(firstMessage)
							return true, err
						}
						return true, writeSendMessage(firstMessage)
					}

					if err := ws.SetWriteDeadline(time.Now().Add(self.settings.WriteTimeout)); err != nil {
						MessagePoolReturn(firstMessage)
						return true, err
					}
					writeBatchConn.BeginWriteBatch()
					h1Progress.beginWebSocketBatch()
					defer h1Progress.finishWebSocketBatch()
					if err = writeSendMessage(firstMessage); err != nil {
						writeBatchConn.AbortWriteBatch()
						return true, err
					}

					sendOpen = true
					batchMessageCount := 1
					batchMessageByteCount := len(firstMessage)
					priorityMessageCount := 0
					if firstPriority {
						priorityMessageCount = 1
					}
				drainReady:
					for platformWebSocketWriteBatchCanDrain(
						batchMessageCount,
						batchMessageByteCount,
					) {
						select {
						case <-handleCtx.Done():
							writeBatchConn.AbortWriteBatch()
							return false, nil
						default:
						}
						message, priority, open, ready :=
							platformWebSocketWriteBatchNextReady(
								ackPrioritySend,
								send,
								priorityMessageCount,
							)
						if !ready {
							break drainReady
						}
						if !open {
							sendOpen = false
							break drainReady
						}
						if err = writeSendMessage(message); err != nil {
							writeBatchConn.AbortWriteBatch()
							return true, err
						}
						batchMessageCount += 1
						batchMessageByteCount += len(message)
						if priority {
							priorityMessageCount += 1
						} else {
							priorityMessageCount = 0
						}
					}
					h1Progress.beginWrite()
					err = writeBatchConn.FlushWriteBatch()
					h1Progress.endWrite(err)
					if err != nil {
						// A WebSocket write timeout or partial TLS write cannot
						// be recovered; the transfer sequence retains each
						// item and retries it over the replacement route.
						self.log.Infof("[ts]%s-> batch flush error = %s\n", clientId, errText(err))
					}
					return
				}

				for {
					// A nonblocking pass makes priority deterministic when the
					// ordinary route is continuously readable. The blocking
					// selects below also include the lane so a newly arriving ACK
					// wakes an otherwise idle writer.
					if ackPrioritySend != nil && !speedTest {
						select {
						case message := <-ackPrioritySend:
							if speedTest {
								if len(message) <= 16 {
									self.log.Infof("[ts]send message must be >16 bytes (%d)\n", len(message))
									MessagePoolReturn(message)
								} else if writePayload(message) != nil {
									return
								}
							} else {
								sendOpen, err := writeReadySendBatch(message, true)
								if err != nil || !sendOpen {
									return
								}
							}
							resetWakeupTimer(pingTimer, self.settings.PingTimeout, self.settings.PingTimeout)
							continue
						default:
						}
					}
					if speedTest {
						// during speed test, continue draining user traffic
						// so the route manager does not back up. mixing user
						// traffic with the speed-test echo slightly reduces
						// measurement accuracy but avoids stalling the client.
						select {
						case <-handleCtx.Done():
							return
						case <-pingTimer.C:
							if err := ws.SetWriteDeadline(time.Now().Add(self.settings.WriteTimeout)); err != nil {
								return
							}
							if err := ws.WriteMessage(websocket.BinaryMessage, make([]byte, 0)); err != nil {
								// note that for websocket a dealine timeout cannot be recovered
								return
							}
							transportPingFrames.tx.Add(1) // fork: keepalive accounting
							resetWakeupTimer(pingTimer, self.settings.PingTimeout, self.settings.PingTimeout)
						case message, ok := <-controlSend:
							if !ok {
								return
							}
							if len(message) == 5 {
								switch message[0] {
								case TransportControlSpeedStop:
									speedTest = false
								}
							}
							if write(message) != nil {
								return
							}
							resetWakeupTimer(pingTimer, self.settings.PingTimeout, self.settings.PingTimeout)
						case message, ok := <-send:
							if !ok {
								return
							}
							if len(message) <= 16 {
								self.log.Infof("[ts]send message must be >16 bytes (%d)\n", len(message))
								MessagePoolReturn(message)
							} else if writePayload(message) != nil {
								return
							}
							resetWakeupTimer(pingTimer, self.settings.PingTimeout, self.settings.PingTimeout)
						case message := <-ackPrioritySend:
							if len(message) <= 16 {
								self.log.Infof("[ts]send message must be >16 bytes (%d)\n", len(message))
								MessagePoolReturn(message)
							} else if writePayload(message) != nil {
								return
							}
							resetWakeupTimer(pingTimer, self.settings.PingTimeout, self.settings.PingTimeout)
						}
					} else {
						select {
						case <-handleCtx.Done():
							return
						case message, ok := <-send:
							if !ok {
								return
							}
							// if !MessagePoolCheckShared(message) {
							// 	panic("[t]shared should be set")
							// }

							sendOpen, err := writeReadySendBatch(message, false)
							if err != nil || !sendOpen {
								return
							}
							resetWakeupTimer(pingTimer, self.settings.PingTimeout, self.settings.PingTimeout)
						case message := <-ackPrioritySend:
							sendOpen, err := writeReadySendBatch(message, true)
							if err != nil || !sendOpen {
								return
							}
							resetWakeupTimer(pingTimer, self.settings.PingTimeout, self.settings.PingTimeout)
						case <-pingTimer.C:
							if err := ws.SetWriteDeadline(time.Now().Add(self.settings.WriteTimeout)); err != nil {
								return
							}
							if err := ws.WriteMessage(websocket.BinaryMessage, make([]byte, 0)); err != nil {
								// note that for websocket a dealine timeout cannot be recovered
								return
							}
							transportPingFrames.tx.Add(1) // fork: keepalive accounting
							resetWakeupTimer(pingTimer, self.settings.PingTimeout, self.settings.PingTimeout)
						case message, ok := <-controlSend:
							if !ok {
								return
							}
							if len(message) == 5 {
								switch message[0] {
								case TransportControlSpeedStart:
									speedTest = true
								}
							}
							if write(message) != nil {
								return
							}
							resetWakeupTimer(pingTimer, self.settings.PingTimeout, self.settings.PingTimeout)
						}
					}
				}
			}, handleCancel)

			startConnectionWorker(func() {
				defer func() {
					if self.settings.beforeReceiveWorkerCleanupForTest != nil {
						self.settings.beforeReceiveWorkerCleanupForTest()
					}
					handleCancel()
					close(receive)
					close(controlSend)

					drain(receive)
					drain(controlSend)
				}()
				speedTest := false

				for {
					select {
					case <-handleCtx.Done():
						return
					default:
					}

					if err := ws.SetReadDeadline(time.Now().Add(self.settings.ReadTimeout)); err != nil {
						h1Progress.event("h1_read_deadline_error", nil, false, err)
						return
					}
					messageType, message, err := ReadH1PooledMessage(ws, self.h1MaxMessageByteCount())
					if err == nil {
						noteH1MessageSize(len(message))
					}
					if err != nil {
						h1Progress.event("h1_read_error", nil, false, err)
						recordTransportCloseCause(self.proxySourceLabel(), "h1", "read", err) // fork: close-cause metric
						endCause.note(err)
						if self.log.V(2).Enabled() {
							self.log.Infof("[tr]%s<- error = %s\n", clientId, errText(err))
						}
						// the WebSocket close code is the second indicator of
						// the client limit close, after the close control
						self.noteConnectionAuthorizationClose(TransportModeH1, auth.ByJwt, authorizationCloseCause(err))
						if isClientLimitCloseError(err) {
							self.noteClientLimitClose(TransportModeH1, auth.ProvideIntent, clientLimitResetGeneration)
						}
						return
					}
					readProgress := h1Progress.event("h1_read", message, true, nil)

					switch messageType {
					case websocket.BinaryMessage:

						if len(message) <= 16 {
							if len(message) == 0 {
								// ping
								if self.log.V(2).Enabled() {
									self.log.Infof("[tr]ping %s<-\n", clientId)
								}
								MessagePoolReturn(message)
							} else if len(message) == 5 {
								switch message[0] {
								case TransportControlSpeedStart:
									speedTest = true
									recordSpeedTestStart() // fork: speed-test cost counters
									// echo
									if !self.offerH1Control(handleCtx.Done(), controlSend, message) {
										return
									}
								case TransportControlSpeedStop:
									speedTest = false
									// echo
									if !self.offerH1Control(handleCtx.Done(), controlSend, message) {
										return
									}
								case TransportControlClose:
									// the platform closes the connection after
									// this message; end it now. Only the client
									// limit reason holds the client's dials, and
									// any other reason is an ordinary close
									reason, _ := transportCloseReason(message)
									self.noteConnectionAuthorizationClose(TransportModeH1, auth.ByJwt, validAuthorizationClose(int(reason)+4000))
									MessagePoolReturn(message)
									if reason == TransportCloseReasonClientLimitExceeded {
										self.noteClientLimitClose(TransportModeH1, auth.ProvideIntent, clientLimitResetGeneration)
									}
									return
								default:
									MessagePoolReturn(message)
								}
							} else if len(message) == 16 {
								// latency test echo
								if !self.offerH1Control(handleCtx.Done(), controlSend, message) {
									return
								}
							} else {
								MessagePoolReturn(message)
							}
							continue
						}
						if speedTest {
							// speed test echo
							recordSpeedEchoBytes(len(message)) // fork
							if !self.offerH1Control(handleCtx.Done(), controlSend, message) {
								return
							}
							continue
						}
						open, delivered := self.offerReceive(
							handleCtx.Done(),
							TransportModeH1,
							CarrierReliabilityReliable,
							receive,
							message,
						)
						if h1Progress != nil {
							endTransferProgress(h1Progress.observer, readProgress, "h1_receive_end", delivered, nil)
						}
						if !open {
							return
						}
						if delivered {
							readCounter.Add(1)
							h1Carried.addRx(len(message)) // fork: per-mode carried bytes
							if self.settings.EnableH3 {
								h1DirectStats.addRx(len(message))
							}
						}
						if delivered && self.log.V(2).Enabled() {
							self.log.Infof("[tr]%s<-\n", clientId)
						}
					default:
						if self.log.V(2).Enabled() {
							self.log.Infof("[tr]other=%v %s<-\n", messageType, clientId)
						}
					}

					// messageType, message, err := ws.ReadMessage()
					// if err != nil {
					// 	self.log.Infof("[tr]%s<- error = %s\n", clientId, errText(err))
					// 	return
					// }

				}
			}, func() {
				handleCancel()
				close(receive)
				close(controlSend)

				drain(receive)
				drain(controlSend)
			})

			select {
			case <-handleCtx.Done():
			}
		}

		reconnect = NewReconnect(self.settings.ReconnectTimeout)
		sessionStart := time.Now()
		limitClosesBefore := self.clientLimitCloseCount.Load()
		if self.log.V(2).Enabled() {
			Trace(fmt.Sprintf("[t]connect run %s", clientId), c)
		} else {
			c()
		}
		// the connection ran and died: the next dial is a reconnect
		hadConnection = true

		// fork: a session that dies young is not a success: the connect that began
		// it already reset the failed-connect backoff and the shared failure
		// streak, so without this wait a slow backend that accepts the websocket
		// and then drops it makes every proxy reconnect again immediately. A held
		// reconnect also gives up the reconnect fast path.
		lived := time.Since(sessionStart)
		self.familyNoteSessionEnded(familySessionH1, endCause.get(), endCause.getDetail())
		if flapWait := sessionEndWait(self.ctx, flaps, lived, self.clientLimitCloseCount.Load() != limitClosesBefore, clientId.String(), self.log, !self.pinned() && self.enabled.Load(), self.proxySourceLabel()); 0 < flapWait {
			hadConnection = false
			finishRetry := self.settings.H1ConnectionStats.trackRetry(flapWait)
			if !waitFlapDelay(self.ctx, flapWait) {
				finishRetry()
				return
			}
			finishRetry()
			continue
		}

		select {
		case <-self.ctx.Done():
			return
		case <-self.kickMonitor.NotifyChannel():
			// a kick arriving after the connection already died skips the
			// residual backoff — the fast-path re-dial starts now. (the kick
			// that killed the connection closed the previous notify channel;
			// this arm arms a fresh one, so one kick fires exactly once here.)
		case <-reconnect.After():
		}
	}
}

func (self *PlatformTransport) runH3(
	ctx context.Context,
	ptMode TransportMode,
	initialTimeout time.Duration,
	slowMultiple int,
) {
	// connect and update route manager for this transport
	if slowMultiple < 1 {
		panic(fmt.Errorf("Bad slow multiple: %d", slowMultiple))
	}

	if 0 < initialTimeout {
		select {
		case <-ctx.Done():
			return
		case <-time.After(initialTimeout):
		}
	}

	// hadConnection marks the iteration immediately after a connection ran and
	// died: only that first re-dial takes the reconnect fast path
	// (NextReconnectTime); a failed re-dial clears it, so retries fall back to
	// the serialized NextConnectTime pacing.
	hadConnection := false
	// fork: H3 and the dns packet-translation modes all run here; count each under
	// the mode it was started for
	counters := h3CountersFor(ptMode)
	// fork: an auxiliary H3 beside H1 (EnableH3 in Auto mode) keeps its own
	// long backoff and never feeds the platform health signal (h3Auxiliary)
	var auxBackoff time.Duration
	h3UnavailableLogged := false
	// fork: the same flap guard the H1 loop has
	flaps := newFlapGuard(self.settings.FlapStableAfter, self.settings.ReconnectTimeout, self.settings.FlapBackoffMax, self.proxySourceLabel() != "direct")

	for {
		// fork: an eligible identity with the runtime gate off opens no socket and
		// dials nothing: wait here until it is switched on
		if !self.waitH3EnabledFor(ptMode) {
			return
		}
		// wait until we are back in the specific pt mode or auto mode
		// stand down while a strictly better mode is active
		func() {
			for {
				standDown, notify := self.standDown(ptMode)
				if !standDown {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-notify:
				}
			}
		}()
		if ctx.Err() != nil {
			return
		}
		// a strategy that dials only extenders has no direct h3 path: the mode
		// waits while it does, and h1 carries the transport through an extender
		if waited, ok := self.waitH3ExtenderPath(ctx, ptMode); !ok {
			return
		} else if waited {
			// what is active may have changed meanwhile
			hadConnection = false
			continue
		}
		if _, ready := self.waitProxyH3UDP(ctx); !ready {
			return
		}
		if !self.waitDialAdmission(ctx) {
			return
		}
		auth := self.authSnapshot()
		// read after the auth snapshot (transport_client_limit.go)
		clientLimitResetGeneration := self.clientLimitResetGeneration()
		clientId, _ := auth.ClientId()
		// taken before the dial (runPlatformAuthWatch)
		platformAuthRefusalChanged := self.clientStrategy.PlatformAuthPolicy().refusalChanged()

		reconnect := NewReconnect(self.settings.ReconnectTimeout)

		type ConnStream struct {
			conn           *quic.Conn
			stream         *quic.Stream
			streamWriter   h3StreamWriter
			sendDatagram   func([]byte) error
			attempt        *h3DialAttempt
			useH3Datagrams bool
		}

		// fork: DATAGRAM is offered when the settings say so, or by the gated
		// auxiliary H3 on the plain H3 path while the operator gate is on. It is
		// never offered by the sole H3 mode or the dns modes through the gate.
		offerDatagrams := self.h3DatagramOffer(ptMode)
		failureStage := h3FailureSetup
		connect := func(attemptCtx context.Context) (*ConnStream, error) {
			counters.attempts.Add(1)
			if offerDatagrams {
				h3DatagramOffered.Add(1)
			}
			// quicConfig := &quic.Config{
			// 	HandshakeIdleTimeout: self.settings.QuicConnectTimeout + self.settings.QuicHandshakeTimeout,
			// }
			// the frame form of the h1 provide intent header
			// (transport_provide_intent.go)
			authMessage := &protocol.Auth{
				ByJwt:              auth.ByJwt,
				AppVersion:         auth.AppVersion,
				ClientInfo:         auth.ClientInfo.Json(),
				StreamLeaseVersion: 1,
				InstanceId:         auth.InstanceId.Bytes(),
				IpFamily:           self.authIntent(),
				ProvideIntent:      auth.ProvideIntent,
			}
			SetH3DatagramAuthOffer(authMessage, offerDatagrams)
			authBytes, err := EncodeFrame(authMessage, self.settings.ProtocolVersion)
			if err != nil {
				return nil, err
			}
			defer MessagePoolReturn(authBytes)
			if self.settings.AuthFrameObserver != nil {
				self.settings.AuthFrameObserver(authBytes)
			}

			success := false

			quicSettings := *self.settings
			quicSettings.EnableH3Datagrams = offerDatagrams
			quicConfig := newPlatformQuicConfig(&quicSettings, slowMultiple)
			var tlsConfig *tls.Config
			if self.settings.QuicTlsConfig != nil {
				// copy
				tlsConfig = self.settings.QuicTlsConfig.Clone()
			} else {
				tlsConfig = &tls.Config{}
			}

			serverName, err := connectHost(self.platformUrl)
			if err != nil {
				return nil, err
			}
			tlsConfig.ServerName = serverName

			// the candidate addresses in dial order, and how each socket is
			// wrapped for the mode. A pending family requires a confirmed
			// handshake race even when only one address is ready so far.
			failureStage = h3FailureResolve
			candidates, wrapPacketConn, source, err := self.h3DialCandidatesProgressive(attemptCtx, ptMode, serverName)
			if err != nil {
				return nil, err
			}
			failureStage = h3FailureDial
			var attempt *h3DialAttempt
			if len(candidates) == 1 && source == nil {
				attempt, err = self.dialH3(attemptCtx, ptMode, serverName, candidates[0], wrapPacketConn, tlsConfig, quicConfig, slowMultiple, false)
			} else if self.settings.h3RetainedByteAccounting || self.h3NestedBudget != nil {
				budget := self.settings.PlatformTransportBudget
				if budget == nil {
					budget = DefaultPlatformTransportBudget()
				}
				extraByteCount := platformH3DialTransientByteCount
				if !self.settings.h3RetainedByteAccounting {
					extraByteCount = self.h3BudgetByteCount()
				}
				nestedByteCount := self.h3NestedBudget.Stats().TotalByteCount
				attempt, err = raceH3DialWithMemoryProgressive(attemptCtx, candidates, source, budget, extraByteCount, nestedByteCount, func(dialCtx context.Context, udpAddr *net.UDPAddr) (*h3DialAttempt, error) {
					return self.dialH3(dialCtx, ptMode, serverName, udpAddr, wrapPacketConn, tlsConfig, quicConfig, slowMultiple, true)
				})
			} else {
				attempt, err = raceH3DialProgressive(attemptCtx, candidates, source, func(dialCtx context.Context, udpAddr *net.UDPAddr) (*h3DialAttempt, error) {
					return self.dialH3(dialCtx, ptMode, serverName, udpAddr, wrapPacketConn, tlsConfig, quicConfig, slowMultiple, true)
				})
			}
			if err != nil {
				return nil, err
			}
			conn := attempt.conn
			defer func() {
				if !success {
					attempt.close()
				}
			}()
			// the auth exchange below waits on its stream's deadlines alone, so
			// a cancel of attemptCtx ends it through the connection. a kick or a
			// hold does not
			stopCancelClose := context.AfterFunc(attemptCtx, func() {
				conn.CloseWithError(0, "")
			})
			defer stopCancelClose()

			// a PQ-on client asks the platform to prove itself on a stream of
			// its own, opened before the auth stream; in log mode the answer
			// is read beside the auth, and a refusing client waits for it
			// first (platform_auth_transport.go)
			if err := self.clientStrategy.PlatformAuthPolicy().checkQuic(attemptCtx, serverName, conn, auth.ClientInfo.Json()); err != nil {
				return nil, err
			}

			failureStage = h3FailureAuth
			stream, err := conn.OpenStreamSync(attemptCtx)
			if err != nil {
				self.log.Infof("[c]h3 open stream err = %s\n", err)
				return nil, err
			}
			var streamWriter h3StreamWriter = stream
			sendDatagram := conn.SendDatagram
			if self.settings.h3RetainedByteAccounting {
				flight := quicSendFlightForConn(conn)
				if flight == nil {
					return nil, fmt.Errorf("missing H3 retained-send controller")
				}
				flight.bind(conn)
				streamWriter = flight.newWriter(stream)
				sendDatagram = func(payload []byte) error { return flight.trySendDatagram(conn.SendDatagram, payload) }
			}

			framer := NewFramer(self.framerSettings)

			streamWriter.SetWriteDeadline(time.Now().Add(time.Duration(slowMultiple) * self.settings.AuthTimeout))
			if err := framer.Write(streamWriter, authBytes); err != nil {
				return nil, err
			}
			stream.SetReadDeadline(time.Now().Add(time.Duration(slowMultiple) * self.settings.AuthTimeout))
			useH3Datagrams := false
			if responseBytes, err := framer.Read(stream); err != nil {
				return nil, err
			} else {
				defer MessagePoolReturn(responseBytes)
				responseMessage, responseErr := DecodeFrame(responseBytes)
				if responseErr != nil {
					return nil, responseErr
				}
				authResponse, ok := responseMessage.(*protocol.Auth)
				if !ok {
					return nil, fmt.Errorf("Auth response error: got %T.", responseMessage)
				}
				connectionState := conn.ConnectionState()
				useH3Datagrams, responseErr = negotiateH3DatagramAuthResponse(
					authMessage,
					authResponse,
					offerDatagrams,
					connectionState.SupportsDatagrams.Local,
					connectionState.SupportsDatagrams.Remote,
				)
				if responseErr != nil {
					return nil, responseErr
				}
				if useH3Datagrams {
					h3DatagramAccepted.Add(1)
				}
			}

			// a cancel that came after the auth reply was read has closed the
			// connection, or is closing it: the attempt fails instead of
			// publishing a closed connection
			if !stopCancelClose() || attemptCtx.Err() != nil {
				return nil, attemptCtx.Err()
			}
			success = true
			return &ConnStream{
				conn:           conn,
				stream:         stream,
				streamWriter:   streamWriter,
				sendDatagram:   sendDatagram,
				attempt:        attempt,
				useH3Datagrams: useH3Datagrams,
			}, nil
		}

		// a transport that was connected and just died takes the reconnect
		// fast path (small independent jitter, capped concurrency) instead of
		// the shared serializing staircase; see NextReconnectTime. The release
		// frees the fast-path slot as soon as the dial attempt completes, on
		// every exit path.
		// cancelConnect gives the staircase reservation back if this wait is
		// cancelled before the dial happens; it must NOT be called once the
		// dial proceeds — see NextConnectTime. A pinned transport paces
		// itself and returns no-ops for both.
		connectTime, releaseReconnect, cancelConnect := self.nextDialTime(hadConnection)
		hadConnection = false
		if connectDelay := connectTime.Sub(time.Now()); 0 < connectDelay {
			finishRetry := func() {}
			if self.pinned() {
				finishRetry = counters.trackRetry(connectDelay)
			}
			select {
			case <-ctx.Done():
				finishRetry()
				releaseReconnect()
				cancelConnect()
				return
			case <-self.kickMonitor.NotifyChannel():
				// network changed while waiting to dial: any pacing computed
				// for the old path is meaningless — dial now over the new one
			case <-time.After(connectDelay):
			}
			finishRetry()
		}
		// fork: a proxied identity's QUIC waits its turn under the shared attempt
		// budget, like its H1 does (above); the direct path never waits. Before
		// the gate, so a parked dial does not hold the transport's one H3 slot.
		if !self.admitH3Dial(ctx) {
			releaseReconnect()
			cancelConnect()
			return
		}
		attemptCtx, releaseAttempt, acquired := self.h3Gate.Acquire(ctx, ptMode)
		if !acquired {
			releaseReconnect()
			cancelConnect()
			return
		}
		if standDown, _ := self.standDown(ptMode); standDown {
			releaseAttempt()
			releaseReconnect()
			cancelConnect()
			continue
		}
		// always use extenders may have turned on while this dial waited for
		// its schedule, admission, or the h3 gate. Return to the top of the
		// loop, where waitH3ExtenderPath parks the mode.
		if self.h3DirectPathRuledOut() {
			releaseAttempt()
			releaseReconnect()
			cancelConnect()
			continue
		}

		var connStream *ConnStream
		var err error
		dialStart := time.Now()
		self.familyNoteAttempt(ptMode)
		// fork: what this attempt cost, fed to the connect governor after the dial
		attemptStats := &attemptStats{}
		dialCtx := withAttemptStats(attemptCtx, attemptStats)
		if self.log.V(2).Enabled() {
			connStream, err = TraceWithReturnError(fmt.Sprintf("[t]connect %s", clientId), func() (*ConnStream, error) {
				return connect(dialCtx)
			})
		} else {
			connStream, err = connect(dialCtx)
		}
		releaseReconnect()
		if err != nil {
			counters.noteError(err)
			self.familyNoteConnectFailed(ptMode, err, time.Since(dialStart))
		}
		// fork: the governor reads the platform's health from every transport's
		// connects; an auxiliary H3 beside H1 and a pinned transport are never a
		// health signal.
		// Local teardown is not a backend outcome, and a canceled dial's error
		// can miss context.Canceled when it was snapshotted before the cancel.
		if !self.h3GatedFor(ptMode) && !self.pinned() {
			if err == nil || (ctx.Err() == nil && attemptCtx.Err() == nil) {
				// the class is read without the stats on purpose: a QUIC timeout stays
				// ambiguous (a proxy's UDP relay can answer a little and still be
				// the thing that is broken). Only the bytes are new.
				connectGov.recordAttempt(classifyConnectError(err, nil), attemptStats)
			} else {
				connectGov.recordCanceledBytes(attemptStats)
			}
		}
		if err != nil {
			attemptCanceled := attemptCtx.Err() != nil
			releaseAttempt()
			// the platform may close for the client limit or refuse the
			// credential right after the handshake, before the auth exchange
			// completes. That is no backend failure: the loop parks in
			// waitDialAdmission for the hold instead
			refusal := credentialRefusalCause(err)
			self.noteConnectionAuthorizationClose(ptMode, auth.ByJwt, authorizationCloseCause(err))
			if isClientLimitCloseError(err) {
				self.noteClientLimitClose(ptMode, auth.ProvideIntent, clientLimitResetGeneration)
				hadConnection = true
				continue
			}
			// a canceled dial is local teardown -- this transport or its owner
			// shutting down mid-connect -- not a backend signal. Without this
			// carve-out, closing a multi-client window cancels many transports
			// at once and the burst of canceled dials trips the degraded
			// threshold with fresh timestamps, so the NEXT session starts
			// gated. The contract OOB path makes the same carve-out on
			// client.Done.
			gated := self.h3GatedFor(ptMode)
			if ctx.Err() == nil && refusal == 0 {
				counters.connectFailures.Add(1)
				recordH3Failure(ptMode, failureStage, err)
				if !attemptCanceled {
					// fork: an auxiliary H3 that cannot connect is "mode
					// unavailable", not a backend failure: it backs off on its own
					// and never feeds the shared failure state or the proxy health
					if gated {
						auxBackoff = nextH3Backoff(auxBackoff, self.settings.ReconnectTimeout, h3AuxiliaryMaxBackoff)
					} else {
						self.noteDialFailure(err)
						if idx, ok := self.proxyIndex(); ok && !self.pinned() {
							RecordProxyAuthFailure(idx, err)
						}
					}
					// the h3 resolve error reaches here typed, unlike the
					// h1 strategy's exhaustion
					self.noteDialError(err)
				}
			}
			if gated {
				// say it once, then only at verbose levels
				if !h3UnavailableLogged {
					h3UnavailableLogged = true
					self.log.Infof("[t]h3 unavailable, staying on h1 (retrying quietly): %s\n", err)
				} else if self.log.V(2).Enabled() {
					self.log.Infof("[t]h3 unavailable: %s\n", err)
				}
			} else {
				self.logAuthError(clientId, ptMode, err)
			}
			var retryDelay time.Duration
			var gateChanged <-chan struct{}
			var pulse <-chan struct{}
			if gated {
				// jittered, and cut short if the gate changes: a switch-off must
				// park the transport now, not after the sleep
				on, notify := h3GateWatch()
				if !on {
					// switched off while the dial was in flight: park now, there is
					// no later change to wake a sleep that started after it
					auxBackoff = 0
					continue
				}
				gateChanged = notify
				retryDelay = max(jitteredH3Wait(auxBackoff), platformDialRefusalWait(err, nil))
			} else {
				retryDelay = self.dialRetryDelay(reconnect, err)
				if platformDialRefusalWait(err, nil) <= 0 {
					pulse = Pulse()
				}
			}
			finishRetry := counters.trackRetry(retryDelay)
			select {
			case <-ctx.Done():
				finishRetry()
				return
			case <-self.kickMonitor.NotifyChannel():
				finishRetry()
				// network changed: retry now over the new path and take the
				// reconnect fast path (see the h1 loop above)
				self.noteKick()
				hadConnection = true
				continue
			case <-afterDelay(retryDelay):
				finishRetry()
				continue
			case <-gateChanged:
				finishRetry()
				// an operator toggle starts over: a transport woken by it must not
				// carry the multi-minute backoff into its next failure
				auxBackoff = 0
				continue
			case <-pulse:
				finishRetry()
				// fork: spread the retries so the hour does not begin with a herd
				if !waitPulseJitter(self.ctx) {
					return
				}
				self.noteKick()
				self.clientStrategy.ResetHealth()
				continue
			}
		}

		// auth succeeded: the backend is reachable
		if self.h3GatedFor(ptMode) {
			// fork: an auxiliary H3 authenticating must not clear failures H1
			// recorded, and H1 is the health signal
			auxBackoff = 0
			if self.pinned() {
				// a name that resolved and connected is no longer unresolvable
				self.setUnresolvable(false)
			}
			if !H3Enabled() {
				// switched off while the dial was in flight
				connStream.attempt.close()
				releaseAttempt()
				continue
			}
		} else {
			self.noteDialSuccess()
		}
		counters.connects.Add(1)

		conn := connStream.conn
		familySessionH3 := self.familyNoteConnected(ptMode, "quic", conn.LocalAddr(), conn.RemoteAddr(), time.Since(dialStart))
		var endCause familyEndCause
		stream := connStream.stream
		streamWriter := connStream.streamWriter

		c := func() {
			// Keep the complete dial owner through success, including any
			// pre-socket DNS lease; copying only its socket/QUIC fields would
			// orphan the translation claim at this lifetime boundary.
			defer connStream.attempt.close()

			self.setModeAvailable(ptMode, true)
			defer self.setModeAvailable(ptMode, false)

			handleCtx, handleCancel := context.WithCancel(attemptCtx)
			defer handleCancel()

			// The connection owns every worker it starts. Registration happens
			// synchronously before cleanup can Wait, and the outer wrapper keeps
			// panic rescue handlers inside the owned lifetime.
			var connectionWaitGroup sync.WaitGroup
			startConnectionWorker := func(run func(), handlers ...any) {
				connectionWaitGroup.Add(1)
				go func() {
					defer connectionWaitGroup.Done()
					HandleError(run, handlers...)
				}()
			}

			// a network-change kick closes this connection so the loop
			// re-dials over the new path immediately (see Kick), and a client
			// limit hold closes it with the rest of the client
			// (transport_client_limit.go). closing the QUIC connection is what
			// unblocks a reader/writer parked in a stream call that
			// handleCancel alone cannot wake.
			kick := self.kickMonitor.NotifyChannel()
			startConnectionWorker(func() {
				self.runConnectionWatch(handleCtx, kick, func(reason string) {
					handleCancel()
					conn.CloseWithError(0, reason)
				})
			})
			startConnectionWorker(func() {
				self.runPlatformAuthWatch(handleCtx, platformAuthRefusalChanged, conn, func() {
					handleCancel()
					conn.CloseWithError(0, "platform auth")
				})
			})
			// always use extenders may have turned on during admission or the
			// dial, before this connection subscribed to the kick, so the
			// notice was missed. Read after subscribing: a later change kicks.
			if self.h3DirectPathRuledOut() {
				handleCancel()
				conn.CloseWithError(0, "always use extenders")
			}

			// fork: connection count and drop accounting per mode. A connection
			// closed because the operator switched the gate is not a drop.
			var gateClosed atomic.Bool
			disconnected := counters.connected()
			defer func() {
				disconnected()
				if ctx.Err() == nil && !gateClosed.Load() && (!self.h3GatedFor(ptMode) || H3Enabled()) {
					counters.drops.Add(1)
				}
			}()
			// fork: turning the runtime gate off closes a live auxiliary H3
			// connection; the DATAGRAM offer is made at dial time, so a change in
			// it closes the connection and lets it reconnect with the new offer.
			if self.h3GatedFor(ptMode) {
				startConnectionWorker(func() {
					for {
						on, notify := h3GateWatch()
						if !on {
							self.log.Infof("[t]h3 switched off, closing %s\n", clientId)
							gateClosed.Store(true)
							handleCancel()
							conn.CloseWithError(0, "h3 switched off")
							return
						}
						_, datagramNotify := h3DatagramGate.watch()
						if self.h3DatagramOffer(ptMode) != offerDatagrams {
							self.log.Infof("[t]h3 datagram offer changed, reconnecting %s\n", clientId)
							gateClosed.Store(true)
							handleCancel()
							conn.CloseWithError(0, "h3 datagram offer changed")
							return
						}
						select {
						case <-handleCtx.Done():
							return
						case <-notify:
						case <-datagramNotify:
						}
					}
				})
			}

			framer := NewFramer(self.framerSettings)
			// fork: datagram send safety on the operator-gated auxiliary H3. The
			// guard switches the lane off for the rest of the connection when many
			// datagrams went out and none came back while the stream is alive, and
			// datagram send is off while H1 (the health signal) is down. Either way
			// everything goes on the stream, which is the behavior before datagram
			// send existed.
			var datagramGuard *h3DatagramSendGuard
			if connStream.useH3Datagrams && self.h3GatedFor(ptMode) {
				datagramGuard = newH3DatagramSendGuard()
			}
			var lastStreamReceiveNano atomic.Int64
			lastStreamReceiveNano.Store(time.Now().UnixNano())
			useDatagramForPath := func(messageByteCount int, maxDatagramByteCount int) bool {
				if !self.h3UseDatagramForPath(messageByteCount, maxDatagramByteCount) {
					return false
				}
				if datagramGuard == nil {
					return true
				}
				if !self.isModeAvailable(TransportModeH1) {
					return false
				}
				streamAlive := time.Since(time.Unix(0, lastStreamReceiveNano.Load())) < h3DatagramGuardWindow
				ok, trippedNow := datagramGuard.allow(time.Now(), streamAlive)
				if trippedNow {
					h3DatagramBlackholes.Add(1)
					self.log.Infof("[t]h3 datagram blackhole: sent many, received none while the stream is alive; datagram send is off for this connection %s\n", clientId)
				}
				return ok
			}
			var datagramFragmenter *H3DatagramFragmenter
			var datagramReassembler *H3DatagramReassembler
			if connStream.useH3Datagrams {
				var datagramErr error
				datagramFragmenter, datagramErr = NewH3DatagramFragmenter(
					self.h3DatagramSettings,
					self.h3DatagramStats,
				)
				if datagramErr != nil {
					self.log.Infof("[t]H3 DATAGRAM sender init error = %s\n", datagramErr)
					return
				}
				datagramReassembler, datagramErr = NewH3DatagramReassembler(
					self.h3DatagramSettings,
					self.h3DatagramReassemblyBudget,
					self.h3DatagramStats,
				)
				if datagramErr != nil {
					self.log.Infof("[t]H3 DATAGRAM receiver init error = %s\n", datagramErr)
					return
				}
				defer datagramReassembler.Close()
			}

			var readCounter atomic.Uint64
			var writeCounter atomic.Uint64
			// The route selector classifies the exact message accepted by this H3
			// generation. Keep the live QUIC DATAGRAM ceiling atomic because Transfer
			// reads it on its sender goroutine while the carrier writer lowers it
			// after synchronous DatagramTooLarge feedback.
			var maxDatagramByteCount atomic.Int64
			maxDatagramByteCount.Store(
				int64(initialH3DatagramPathByteCount(
					self.h3DatagramSettings.TargetDatagramByteCount,
					connStream.sendDatagram,
				)),
			)

			send := make(chan []byte, self.h3TransportBufferSize())
			// Stream-only H3 retains its bounded burst queue. Hybrid H3
			// gives the existing bounded queue to DATAGRAM while the reliable stream
			// route is unbuffered: its reader may retain exactly one already-read
			// frame, so splitting lane metadata cannot double payload retention.
			reliableReceiveBufferSize, unreliableReceiveBufferSize :=
				platformH3ReceiveRouteBufferSizes(
					self.h3TransportBufferSize(),
					connStream.useH3Datagrams,
				)
			reliableReceive := make(chan []byte, reliableReceiveBufferSize)
			var unreliableReceive chan []byte
			if connStream.useH3Datagrams {
				unreliableReceive = make(chan []byte, unreliableReceiveBufferSize)
			}

			drain := func(c chan []byte) {
				for {
					select {
					case message, ok := <-c:
						if !ok {
							return
						}
						MessagePoolReturn(message)
					default:
						return
					}
				}
			}

			// the platform can route any destination,
			// since every client has a platform transport
			var sendTransport Transport
			var receiveTransport Transport
			if self.settings.TransportGenerator != nil {
				sendTransport, receiveTransport = self.settings.TransportGenerator()
			} else {
				transportType := transportTypeFromMode(ptMode)
				sendTransport = NewSendGatewayTransportWithType(transportType)
				receiveTransport = NewReceiveGatewayTransportWithType(transportType)
			}

			sendCarrierProperties := TransferCarrierProperties{}
			if connStream.useH3Datagrams {
				sendCarrierProperties.Unreliable = true
				sendCarrierProperties.UnreliableFlowIsolation = true
				sendCarrierProperties.UnreliableFlowReserve = true
				sendCarrierProperties.unreliableForMessageByteCount = func(messageByteCount int) bool {
					return useDatagramForPath(
						messageByteCount,
						int(maxDatagramByteCount.Load()),
					)
				}
			}
			self.routeManager.UpdateTransportWithProperties(
				sendTransport,
				[]Route{send},
				sendCarrierProperties,
			)
			if self.settings.SendRouteObserver != nil {
				self.settings.SendRouteObserver(sendTransport, send, true)
			}
			self.routeManager.UpdateTransportWithProperties(
				receiveTransport,
				[]Route{reliableReceive},
				TransferCarrierProperties{
					ReceiveReliability: CarrierReliabilityReliable,
				},
			)
			var unreliableReceiveTransport Transport
			if unreliableReceive != nil {
				unreliableReceiveTransport = newReceiveLaneTransport(receiveTransport)
				self.routeManager.UpdateTransportWithProperties(
					unreliableReceiveTransport,
					[]Route{unreliableReceive},
					TransferCarrierProperties{
						ReceiveReliability: CarrierReliabilityUnreliable,
					},
				)
			}
			self.setRegistered(true)
			// fork: the explicit H3 target mode is the identity's sole transport and
			// carries its health; an auxiliary H3 beside H1 never does
			if !self.h3GatedFor(ptMode) {
				self.noteIdentityTransportUp()
			}

			defer func() {
				if !self.h3GatedFor(ptMode) {
					self.noteIdentityTransportDown()
				}
				self.setRegistered(false)
				self.routeManager.RemoveTransport(sendTransport)
				if self.settings.SendRouteObserver != nil {
					self.settings.SendRouteObserver(sendTransport, send, false)
				}
				self.routeManager.RemoveTransport(receiveTransport)
				if unreliableReceiveTransport != nil {
					self.routeManager.RemoveTransport(unreliableReceiveTransport)
				}
				if self.settings.afterRoutesRemovedForTest != nil {
					self.settings.afterRoutesRemovedForTest()
				}
				handleCancel()
				// Like the websocket path, break blocked socket I/O before
				// joining every owned connection worker.
				conn.CloseWithError(0, "transport teardown")
				// CloseWithError returns once the connection is closed, and
				// the first close wins its cause: the platform's client limit
				// close reads here whichever worker saw it first
				self.noteConnectionAuthorizationClose(ptMode, auth.ByJwt, authorizationCloseCause(context.Cause(conn.Context())))
				if isClientLimitCloseError(context.Cause(conn.Context())) {
					self.noteClientLimitClose(ptMode, auth.ProvideIntent, clientLimitResetGeneration)
				}
				connectionWaitGroup.Wait()
				// Route removal and the worker join leave no producer that can
				// enqueue after these deterministic pooled-message drains.
				drain(send)
				drain(reliableReceive)
				if unreliableReceive != nil {
					drain(unreliableReceive)
				}
			}()
			// Hybrid H3 dispatches the two physical lanes before either writer can
			// block. The extra queue transfers pooled-message ownership under both
			// count and retained-backing-byte limits. Legacy stream-only H3 consumes
			// the published route directly.
			var streamSend chan []byte
			var streamSendBudget *H3HybridStreamSendBudget
			streamInput := (<-chan []byte)(send)
			if connStream.useH3Datagrams {
				streamQueueMessageCount := min(
					H3HybridStreamQueueMessageCount,
					max(1, self.h3TransportBufferSize()),
				)
				streamSend = make(chan []byte, streamQueueMessageCount)
				streamSendBudget = NewH3HybridStreamSendBudget(
					streamQueueMessageCount,
					H3HybridStreamQueueByteCount,
					self.h3DatagramStats,
				)
				streamInput = streamSend
			}
			releaseStreamMessage := func(message []byte) {
				if streamSendBudget != nil {
					streamSendBudget.Release(H3HybridStreamRetainedByteCount(message))
				}
				MessagePoolReturn(message)
			}

			// Allocated only if this generation actually selects the reliable data
			// lane. A small-message-only hybrid keeps the former DATAGRAM memory
			// profile instead of pinning the 64 KiB stream batch eagerly.
			var writeBatchStorage []byte
			writeReadySendBatch := func(
				firstMessage []byte,
			) (sendOpen bool, pendingMessage []byte, err error) {
				var messageStorage [platformH3WriteBatchMaxMessageCount][]byte
				messages := messageStorage[:1]
				messages[0] = firstMessage
				batchByteCount := len(firstMessage) + 4
				sendOpen = true
			drainReady:
				for len(messages) < cap(messages) {
					select {
					case <-handleCtx.Done():
						sendOpen = false
						break drainReady
					case message, ok := <-streamInput:
						if !ok {
							sendOpen = false
							break drainReady
						}
						framedByteCount := len(message) + 4
						if platformH3WriteBatchMaxByteCount < batchByteCount+framedByteCount {
							pendingMessage = message
							break drainReady
						}
						messages = append(messages, message)
						batchByteCount += framedByteCount
					default:
						break drainReady
					}
				}

				streamWriter.SetWriteDeadline(
					time.Now().Add(time.Duration(slowMultiple) * self.settings.WriteTimeout),
				)
				if self.settings.beforeH3StreamWriteForTest != nil {
					self.settings.beforeH3StreamWriteForTest()
				}
				if writeBatchStorage == nil {
					writeBatchStorage = make([]byte, platformH3WriteBatchMaxByteCount)
				}
				err = framer.WriteBatchWithStorage(
					streamWriter,
					messages,
					writeBatchStorage,
				)
				if err == nil {
					writeCounter.Add(uint64(len(messages)))
					for _, message := range messages {
						counters.addTx(len(message)) // fork: per-mode carried bytes
						if connStream.useH3Datagrams {
							self.h3DatagramStats.RecordStreamSent(len(message))
						}
						if self.settings.H3SendLaneObserver != nil {
							self.settings.H3SendLaneObserver(message, false)
						}
					}
				}
				for _, message := range messages {
					releaseStreamMessage(message)
				}
				return
			}
			sendDatagramMessage := func(message []byte) (useStream bool, sendErr error) {
				currentMaxDatagramByteCount := int(maxDatagramByteCount.Load())
				var nextMaxDatagramByteCount int
				useStream, nextMaxDatagramByteCount, sendErr = datagramFragmenter.SendHybrid(
					message,
					currentMaxDatagramByteCount,
					connStream.sendDatagram,
				)
				if nextMaxDatagramByteCount != currentMaxDatagramByteCount {
					maxDatagramByteCount.Store(int64(nextMaxDatagramByteCount))
				}
				return useStream, sendErr
			}
			logH3WriteError := func(err error) {
				endCause.note(err)
				if ok, suppressed := shouldLogWriteErr(); ok {
					if suppressed > 0 {
						self.log.Infof("[ts]%s-> error = %s (%d suppressed)\n", clientId, errText(err), suppressed)
					} else {
						self.log.Infof("[ts]%s-> error = %s\n", clientId, errText(err))
					}
				} else if v := self.log.V(1); v.Enabled() {
					v.Infof("[ts]%s-> error = %s\n", clientId, errText(err))
				}
			}

			startConnectionWorker(func() {
				self.runInactiveDrain(
					handleCtx,
					ptMode,
					slowMultiple,
					&readCounter,
					&writeCounter,
					handleCancel,
				)
			}, handleCancel)

			startConnectionWorker(func() {
				// fork: deferred calls run last-in-first-out. The drain below waits
				// for the dispatcher to close streamSend, and the dispatcher only
				// closes it after it sees handleCtx cancel, so the cancel has to run
				// BEFORE the drain. With the cancel registered first (as upstream
				// has it) a stream write error stalled the generation forever and
				// the transport never re-dialed.
				if streamSend != nil {
					defer func() {
						for message := range streamSend {
							releaseStreamMessage(message)
						}
					}()
				}
				defer handleCancel()

				pingTimer := time.NewTimer(0)
				defer pingTimer.Stop()
				resetWakeupTimer(pingTimer, self.settings.PingTimeout, self.settings.PingTimeout)

				var pendingMessage []byte
				defer func() {
					if pendingMessage != nil {
						releaseStreamMessage(pendingMessage)
					}
				}()
				for {
					message := pendingMessage
					pendingMessage = nil
					if message == nil {
						select {
						case <-handleCtx.Done():
							return
						case nextMessage, ok := <-streamInput:
							if !ok {
								return
							}
							message = nextMessage
						case <-pingTimer.C:
							streamWriter.SetWriteDeadline(time.Now().Add(time.Duration(slowMultiple) * self.settings.WriteTimeout))
							// Reuse the reliable writer's scratch if already allocated;
							// heartbeat-only hybrid lanes keep their lazy memory shape.
							if err := framer.WriteBatchWithStorage(streamWriter, [][]byte{nil}, writeBatchStorage); err != nil {
								return
							}
							transportPingFrames.tx.Add(1) // fork: keepalive accounting
							resetWakeupTimer(pingTimer, self.settings.PingTimeout, self.settings.PingTimeout)
							continue
						}
					}
					sendOpen, nextMessage, err := writeReadySendBatch(message)
					pendingMessage = nextMessage
					if err != nil {
						logH3WriteError(err)
						return
					}
					if !sendOpen {
						return
					}
					if self.log.V(2).Enabled() {
						self.log.Infof("[ts]%s->stream\n", clientId)
					}
					resetWakeupTimer(
						pingTimer,
						self.settings.PingTimeout,
						self.settings.PingTimeout,
					)
				}
			}, handleCancel)

			if connStream.useH3Datagrams {
				startConnectionWorker(func() {
					defer handleCancel()
					defer close(streamSend)

					offerStream := func(message []byte) bool {
						retainedByteCount := H3HybridStreamRetainedByteCount(message)
						if streamSendBudget.MaxByteCount() < retainedByteCount &&
							len(message) <= streamSendBudget.MaxByteCount()-MessagePoolMetaByteCount {
							compactMessage := MessagePoolCopy(message)
							MessagePoolReturn(message)
							message = compactMessage
							retainedByteCount = H3HybridStreamRetainedByteCount(message)
						}
						if !streamSendBudget.Acquire(handleCtx, retainedByteCount) {
							MessagePoolReturn(message)
							if handleCtx.Err() == nil {
								logH3WriteError(fmt.Errorf(
									"H3 hybrid stream message retained bytes %d exceed queue limit %d",
									retainedByteCount,
									streamSendBudget.MaxByteCount(),
								))
							}
							return false
						}
						select {
						case <-handleCtx.Done():
							streamSendBudget.Release(retainedByteCount)
							MessagePoolReturn(message)
							return false
						case streamSend <- message:
							return true
						}
					}
					for {
						select {
						case <-handleCtx.Done():
							return
						case message, ok := <-send:
							if !ok {
								return
							}
							useDatagram := useDatagramForPath(
								len(message),
								int(maxDatagramByteCount.Load()),
							)
							if useDatagram {
								useStream, err := sendDatagramMessage(message)
								if err != nil {
									MessagePoolReturn(message)
									logH3WriteError(err)
									return
								}
								if !useStream {
									if datagramGuard != nil {
										datagramGuard.noteSent(time.Now())
									}
									counters.addTx(len(message)) // fork: per-mode carried bytes
									if self.settings.H3SendLaneObserver != nil {
										self.settings.H3SendLaneObserver(message, true)
									}
									MessagePoolReturn(message)
									writeCounter.Add(1)
									if self.log.V(2).Enabled() {
										self.log.Infof("[ts]%s->datagram\n", clientId)
									}
									continue
								}
							}
							if !offerStream(message) {
								return
							}
						}
					}
				}, handleCancel)
			}

			offerRoutedMessage := func(
				message []byte,
				reliability CarrierReliability,
				receive chan<- []byte,
			) bool {
				open, delivered := self.offerReceive(
					handleCtx.Done(),
					ptMode,
					reliability,
					receive,
					message,
				)
				if !delivered && open && reliability == CarrierReliabilityUnreliable {
					// fork: the datagram lane is unreliable; Transfer resends
					h3DatagramDrops.Add(1)
				}
				if delivered {
					readCounter.Add(1)
					counters.addRx(len(message)) // fork: per-mode carried bytes
					if self.settings.afterH3ReceiveEnqueueForTest != nil {
						self.settings.afterH3ReceiveEnqueueForTest(message)
					}
					if self.log.V(2).Enabled() {
						self.log.Infof("[tr]%s<-\n", clientId)
					}
				}
				return open
			}

			if connStream.useH3Datagrams {
				// Authentication, liveness, and routed frames above the hybrid
				// threshold share the reliable stream. The single stream reader
				// remains independent from the DATAGRAM receive pump below. Clear
				// the authentication deadline: DATAGRAM activity is invisible to a
				// stream read deadline, so keeping an application deadline here can
				// tear down an otherwise active QUIC connection when the stream is
				// legitimately idle. QUIC's connection-level idle timeout still
				// detects a dead peer, and closing the connection unblocks this read.
				startConnectionWorker(func() {
					defer func() {
						handleCancel()
						close(reliableReceive)
					}()
					if err := stream.SetReadDeadline(time.Time{}); err != nil {
						return
					}
					for {
						message, err := framer.Read(stream)
						if err != nil {
							return
						}
						lastStreamReceiveNano.Store(time.Now().UnixNano())
						if len(message) != 0 {
							self.h3DatagramStats.RecordStreamReceived(len(message))
							if !offerRoutedMessage(
								message,
								CarrierReliabilityReliable,
								reliableReceive,
							) {
								return
							}
							continue
						}
						MessagePoolReturn(message)
						datagramReassembler.Expire(time.Now())
					}
				}, handleCancel)
			}

			startConnectionWorker(func() {
				defer func() {
					if self.settings.beforeReceiveWorkerCleanupForTest != nil {
						self.settings.beforeReceiveWorkerCleanupForTest()
					}
					handleCancel()
					if unreliableReceive != nil {
						close(unreliableReceive)
					} else {
						close(reliableReceive)
					}
				}()

				for {
					select {
					case <-handleCtx.Done():
						return
					default:
					}

					var message []byte
					if connStream.useH3Datagrams {
						datagram, err := conn.ReceiveDatagram(handleCtx)
						if err != nil {
							return
						}
						if datagramGuard != nil {
							datagramGuard.noteReceived()
						}
						message = datagramReassembler.Accept(datagram, time.Now())
						if message == nil {
							continue
						}
					} else {
						stream.SetReadDeadline(time.Now().Add(time.Duration(slowMultiple) * self.settings.ReadTimeout))
						var err error
						message, err = framer.Read(stream)
						if err != nil {
							recordTransportCloseCause(self.proxySourceLabel(), "h3", "read", err) // fork: close-cause metric
							endCause.note(err)
							self.log.Infof("[tr]%s<- error = %s\n", clientId, errText(err))
							return
						}
						lastStreamReceiveNano.Store(time.Now().UnixNano())
						if 0 == len(message) {
							// ping
							transportPingFrames.rx.Add(1) // fork: keepalive accounting
							if self.log.V(2).Enabled() {
								self.log.Infof("[tr]ping %s<-\n", clientId)
							}
							MessagePoolReturn(message)
							continue
						}
					}
					reliability := CarrierReliabilityReliable
					receive := (chan<- []byte)(reliableReceive)
					if unreliableReceive != nil {
						reliability = CarrierReliabilityUnreliable
						receive = unreliableReceive
					}
					if !offerRoutedMessage(message, reliability, receive) {
						return
					}
				}
			}, func() {
				handleCancel()
				if unreliableReceive != nil {
					close(unreliableReceive)
				} else {
					close(reliableReceive)
				}
			})

			select {
			case <-handleCtx.Done():
			}
		}
		reconnect = NewReconnect(self.settings.ReconnectTimeout)
		sessionStart := time.Now()
		limitClosesBefore := self.clientLimitCloseCount.Load()
		if self.log.V(2).Enabled() {
			Trace(fmt.Sprintf("[t]connect run %s", clientId), c)
		} else {
			c()
		}
		releaseAttempt()
		// the connection ran and died: the next dial is a reconnect
		hadConnection = true

		// fork: the same end-of-session rules as the h1 loop. An auxiliary H3 is
		// held back so it cannot redial in a tight loop, but a young session of it
		// is no evidence about the platform.
		lived := time.Since(sessionStart)
		// a close the QUIC connection recorded (the platform's application error,
		// an idle timeout) when no read or write error got there first
		endCause.note(context.Cause(conn.Context()))
		self.familyNoteSessionEnded(familySessionH3, endCause.get(), endCause.getDetail())
		if flapWait := sessionEndWait(ctx, flaps, lived, self.clientLimitCloseCount.Load() != limitClosesBefore, clientId.String(), self.log, !self.h3GatedFor(ptMode) && !self.pinned() && self.enabled.Load(), self.proxySourceLabel()); 0 < flapWait {
			hadConnection = false
			finishRetry := counters.trackRetry(flapWait)
			if !waitFlapDelay(ctx, flapWait) {
				finishRetry()
				return
			}
			finishRetry()
			continue
		}

		select {
		case <-ctx.Done():
			return
		case <-self.kickMonitor.NotifyChannel():
			// a kick arriving after the connection already died skips the
			// residual backoff — the fast-path re-dial starts now (see the
			// h1 loop above)
		case <-reconnect.After():
		}
	}
}

func (self *PlatformTransport) Close() {
	self.cancel()
	// unsubscribe eagerly (idempotent; the run loop's deferred unsubscribe
	// also fires) so a NetworkChanged broadcast racing Close cannot kick a
	// transport whose owner already considers it dead.
	if self.unsubAlwaysUseExtenders != nil {
		self.unsubAlwaysUseExtenders()
	}
	if self.unsubNetworkChange != nil {
		self.unsubNetworkChange()
	}
	// a strategy that only this transport built dies with it; a shared one is
	// left to its owner
	if self.settings != nil && self.settings.OwnClientStrategy && self.clientStrategy != nil {
		self.clientStrategy.Close()
	}
}

// Closes after every mode runner and connection worker has released route,
// socket, channel, and pooled-message ownership. Close remains nonblocking.
func (self *PlatformTransport) Done() <-chan struct{} {
	return self.done
}

// CloseAndWait cancels the transport and joins its owned mode runners. The
// caller's context is only a liveness bound; cancellation continues after it
// returns.
func (self *PlatformTransport) CloseAndWait(ctx context.Context) error {
	self.Close()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-self.done:
		return nil
	}
}

func connectHost(platformUrl string) (string, error) {
	u, err := url.Parse(platformUrl)
	if err != nil {
		return "", err
	}
	return u.Hostname(), nil
}
