package connect

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	// "runtime/debug"
	// "runtime"
	// "reflect"
	mathrand "math/rand"
	"slices"
	"strings"

	"golang.org/x/exp/maps"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

var (
	dropErrLogThrottle         = newLogThrottle(time.Minute)
	pingLogThrottle            = newLogThrottle(5 * time.Minute)
	pingErrLogThrottle         = newLogThrottle(5 * time.Minute)
	auditSendErrThrottle       = newLogThrottle(time.Minute)
	contractExpiredLogThrottle = newLogThrottle(time.Minute)
)

/*
Sends frames to destinations with properties:
- as long the sending client is active, frames are eventually delivered up to timeout
- frames are received in order of send
- sender is notified when frames are received
- sender and receiver account for mutual transfer with a shared contract
- return transfer is accounted to the sender
- support for multiple routes to the destination
- senders are verified with pre-exchanged keys
- high throughput and bounded resource usage

*/

/*
Each transport should apply the forwarding ACL:
- reject if source id does not match network id
- reject if not an active contract between sender and receiver

*/

// The transfer speed of each client is limited by its slowest destination.
// All traffic is multiplexed to a single connection, and blocking
// the connection ultimately limits the rate of `SendWithTimeout`.
// In this a client is similar to a socket. Multiple clients
// can be active in parallel, each limited by their slowest destination.

// *important* note on how "nack" transfer works with contracts
// nack data is associated with a contract, which is sent with ack=true
// on the other side, if the contract_id is not active when the nack arrives,
// the nack is dropped.
// To avoid racing the nack message with the ack contract,
// nacks are sent as ack until the contract is acked

// use 0 for deadlock testing

// DefaultTransferBufferSize is the depth (slot count, not byte size) of the
// per-stream send/receive/forward sequence and ack ring buffers: how many
// in-flight frames the transfer layer holds before applying backpressure.
// Depth interacts with the path bandwidth-delay product - high-latency,
// high-bandwidth links need more outstanding frames to stay saturated. This
// fork uses 16 where upstream uses 32, as a conservative memory baseline for
// nodes carrying many concurrent streams; the turbo profile widens the
// transfer-layer buffers for RAM-rich, low-latency nodes. Whether 16-vs-32
// meaningfully changes long-haul throughput here has not been measured - flag
// for a before/after memory+throughput check before tuning this further.
const DefaultTransferBufferSize = 16

// e2e-pqe merge: upstream code refers to the unexported name in several places;
// alias it to the fork's exported constant so both spellings resolve.
const defaultTransferBufferSize = DefaultTransferBufferSize

var DebugTransferCopyOnWrite = false

type AckFunction = func(err error)

// safeAck invokes an ack callback with panic isolation, without allocating a
// per-send wrapper closure. The raw caller AckFunction is stored in SendPack and
// passed here at ack time.
func safeAck(cb func(error), err error) {
	if cb != nil {
		HandleError(func() {
			cb(err)
		})
	}
}

// provideMode is the mode of where these frames are from: network, friends and family, public
// provideMode nil means no contract
type ReceiveFunction = func(source TransferPath, frames []*protocol.Frame, peer Peer)

type Peer struct {
	ProvideMode protocol.ProvideMode
	// TransferKey names the encryption session the frames came in on. Pass it
	// as a send option to answer on the same session.
	TransferKey TransferKey
}

type NetworkPeer struct {
	ClientId       Id
	ProvideModes   []protocol.ProvideMode
	ProvideEnabled bool
	Principal      string
	Roles          []string
	DeviceName     string
	DeviceSpec     string
}

type ForwardFunction = func(path TransferPath, transferFrameBytes []byte)

func DefaultClientSettings() *ClientSettings {
	// e2e-pqe merge: keep the fork's plain constructors (the upstream
	// *WithBufferSize variants for send/receive/forward were not carried over),
	// but use upstream's `settings :=` form so the EncryptionSettings.IdleTimeout
	// adjustment below has a named value to mutate before returning.
	settings := &ClientSettings{
		SendBufferSize:    DefaultTransferBufferSize,
		ForwardBufferSize: DefaultTransferBufferSize,
		ReadTimeout:       30 * time.Second,
		BufferTimeout:     15 * time.Second,
		// off: the platform ignores ControlPing and keeps a client by its attached
		// connection, so it only cost bytes on every idle proxy
		ControlPingTimeout:      0,
		SendBufferSettings:      DefaultSendBufferSettings(),
		ReceiveBufferSettings:   DefaultReceiveBufferSettings(),
		ForwardBufferSettings:   DefaultForwardBufferSettings(),
		ContractManagerSettings: DefaultContractManagerSettings(),
		StreamManagerSettings:   DefaultStreamManagerSettings(),
		WebRtcSettings:          DefaultWebRtcSettings(),
		EncryptionSettings:      DefaultEncryptionSettings(),
		ProtocolVersion:         DefaultProtocolVersion,
		DefaultTransferOpts:     DefaultTransferOpts(),
	}
	// A per-peer session is ref-held by both a send and a receive sequence, so
	// it must outlive the longer of the two — otherwise the next burst (after a
	// transport reform or lull) churns a fresh handshake instead of reusing the
	// live cipher.
	settings.EncryptionSettings.IdleTimeout = max(
		settings.SendBufferSettings.IdleTimeout,
		settings.ReceiveBufferSettings.IdleTimeout,
	)
	return settings
}

func DefaultClientSettingsNoNetworkEvents() *ClientSettings {
	clientSettings := DefaultClientSettings()
	clientSettings.ContractManagerSettings = DefaultContractManagerSettingsNoNetworkEvents()
	return clientSettings
}

func DefaultSendBufferSettings() *SendBufferSettings {
	return &SendBufferSettings{
		CreateContractTimeout: 60 * time.Second,
		// the first request often loses the race to a fresh route, so ask
		// again soon and back off from there
		CreateContractRetryInterval:    1 * time.Second,
		CreateContractRetryMaxInterval: 5 * time.Second,
		CreateContractRetryJitter:      0.5,
		MinResendInterval:              2 * time.Second,
		RttMinResendInterval:           300 * time.Millisecond,
		MaxResendInterval:              8 * time.Second,
		UnreliableMaxResendInterval:    2 * time.Second,
		// no backoff
		// ResendBackoffScale: 0,
		RttScale:             1.2,
		RttWindowSize:        128,
		RttWindowTimeout:     60 * time.Second,
		AckTimeout:           60 * time.Second,
		UnreliableAckTimeout: 90 * time.Second,
		// the primary bound on retained returns to a destination that
		// acknowledges nothing, which would otherwise be rewritten every
		// MaxResendInterval until the item backstop. This line has no
		// provider-side unreachable-source release to act first. A platform
		// outage longer than this fails retained owners that the item
		// backstop alone would have kept for up to 10x AckTimeout.
		RetainedAckTimeout:  retainedAckTimeoutDefault(),
		IdleTimeout:         300 * time.Second,
		ControlIdleTimeout:  120 * time.Second,
		DataLaneIdleTimeout: 120 * time.Second,
		ServerIdleTimeout:   120 * time.Second,
		// pause on resend for selectively acked messaged
		SelectiveAckTimeout:                  60 * time.Second,
		SelectiveAckGapThreshold:             3,
		SelectiveAckGapBurstSize:             4,
		AckTailProbeLimit:                    2,
		ReliableLaneProvenRecovery:           false,
		UnreliableInitialFlightByteCount:     8 * 1024,
		UnreliableMinimumFlightByteCount:     8 * 1024,
		UnreliableMaximumFlightByteCount:     256 * 1024,
		UnreliableInitialFlightMessageCount:  8,
		UnreliableMinimumFlightMessageCount:  4,
		UnreliableMaximumFlightMessageCount:  256,
		UnreliableSlowStartGrowthDivisor:     4,
		UnreliableFlightIncreaseByteCount:    1150,
		UnreliableFlightIncreaseMessageCount: 1,
		UnreliableFloorSingleFlight:          false,
		SequenceBufferSize:                   DefaultTransferBufferSize,
		AckBufferSize:                        DefaultTransferBufferSize,
		MinMessageByteCount:                  ByteCount(1),
		// this includes transport reconnections
		WriteTimeout:            15 * time.Second,
		ResendQueueMaxByteCount: MemoryScaledByteCount(mib(4), kib(256)),
		ResendQueueMinByteCount: kib(256),
		ContractFillFraction:    0.7,
		ProtocolVersion:         DefaultProtocolVersion,
		MaxResendCount:          16,
	}
}

func DefaultReceiveBufferSettings() *ReceiveBufferSettings {
	return &ReceiveBufferSettings{
		MaxPeerSequenceCount: MemoryLowTierCount(defaultPeerSlotLimit(), 40),
		GapTimeout:           60 * time.Second,
		// the receive idle timeout should be a bit longer than the send idle timeout
		IdleTimeout:        120 * time.Second,
		SequenceBufferSize: DefaultTransferBufferSize,
		// The field is carried for a later wiring decision and has no effect
		// yet: no production caller reads the selector, so the receive path
		// still selects its handoff wait with ClientSettings.BufferTimeout.
		ReliablePackHandoffTimeout: 0,
		// AckBufferSize: DefaultTransferBufferSize,
		AckCompressTimeout: time.Duration(0),
		// End one compression wait early when a hole becomes provable to the
		// sender (this many selective acks pending above the head, its
		// SelectiveAckGapThreshold) or when a head ack advances past
		// selectively acked items (a hole filled, including the first head of
		// a sequence whose opening item was missing). Written in sequence
		// order, a partial batch can no longer prove the neighbours of one
		// hole lost. Each reason wakes at most once per snapshot and at most
		// once per AckCompressTimeout measured from its previous early write,
		// so a sustained hole costs at most one extra write per interval per
		// reason and the in-order ack rate is unchanged.
		AckGapWakeSelectiveCount: 3,
		MinMessageByteCount:      ByteCount(1),
		// ResendAbuseThreshold: 4,
		// ResendAbuseMultiple:  0.5,
		MaxPeerAuditDuration: 60 * time.Second,
		// this includes transport reconnections
		WriteTimeout:             15 * time.Second,
		ReceiveQueueMaxByteCount: MemoryScaledByteCount(mib(2)+kib(512), kib(320)),
		ReceiveQueueMinByteCount: kib(320),
		// above one complete H1 Pack, so a root limit cut to nothing
		// still leaves every sender a message per round trip
		AdvertisedReceiveWindowRootFloorByteCount: kib(16),
		ReceiveHoldPolicy:                         ReceiveHoldCommittedPrefix,
		AllowLegacyNack:                           true,
		MaxOpenReceiveContract:                    4,
		ProtocolVersion:                           DefaultProtocolVersion,
	}
}

func DefaultForwardBufferSettings() *ForwardBufferSettings {
	return &ForwardBufferSettings{
		IdleTimeout:        300 * time.Second,
		SequenceBufferSize: DefaultTransferBufferSize,
		WriteTimeout:       15 * time.Second,
		// the receive side's MaxPeerSequenceCount default
		MaxSequenceCount: MemoryLowTierCount(defaultPeerSlotLimit(), 40),
	}
}

type SendPack struct {
	TransferOptions

	// frame and destination is repacked by the send buffer into a Pack,
	// with destination and frame from the tframe, and other pack properties filled in by the buffer
	Frame           *protocol.Frame
	Destination     TransferPath
	IntermediaryIds MultiHopId
	// called (true) when the pack is ack'd, or (false) if not ack'd (closed before ack)
	AckCallback      AckFunction
	MessageByteCount ByteCount
	Ctx              context.Context
	// ForceUnwrapped pins the wire frame to plaintext for the item's lifetime,
	// including retransmits. Used by session control messages (TLS handshake
	// bytes) that bootstrap the cipher: they must never be sent encrypted, since
	// the peer may not have completed its half of the handshake even after our
	// local cipher is established.
	ForceUnwrapped bool
	// EncryptionRole selects which per-peer session this pack uses, keying the
	// SendSequence so the roles run as distinct sequences: client (the default —
	// the client's own outbound data, whose handshake it initiates/restarts) or
	// server (EncryptedControl carriers and server-session replies, which never
	// restart the handshake).
	EncryptionRole sequenceTlsRole
	// EncryptionCompanion is the per-peer session identity companion this pack
	// uses — keys the SendSequence and its session, distinct from
	// `TransferOptions.CompanionContract` (the contract it rides; the two differ
	// only for a server-role EncryptedControl reply carrier).
	EncryptionCompanion bool
}

type ReceivePack struct {
	Source             TransferPath
	SequenceId         Id
	Pack               *protocol.Pack
	ReceiveCallback    ReceiveFunction
	MessageByteCount   ByteCount
	TransferFrameBytes []byte
	Ctx                context.Context
	// Unwrapped is true when the inbound TransferFrame arrived as plaintext (no
	// outer wrap). The ack for this pack (and any aggregated ack including it) is
	// sent plaintext to mirror, so a peer whose cipher isn't up yet isn't handed
	// a wrapped ack it can't open.
	Unwrapped bool
	// EncryptionRole is the local per-peer session role that owns this inbound
	// stream — the complement of the sender's role, keying the ReceiveSequence
	// and the session it holds. Normal peer data (peer is the TLS client) maps
	// to our server session (the default); EncryptedControl carriers and
	// server-session replies map to our client session.
	EncryptionRole sequenceTlsRole
	// EncryptionCompanion is the local session identity companion that owns this
	// inbound stream (shared by both peers, not complemented). Derived from the
	// wire companion hint, the decrypting session, or the EncryptedControl;
	// defaults false. Keys the ReceiveSequence and its session.
	EncryptionCompanion bool
	// sourceMismatch records the outcome of a pack that named a source other
	// than its bound lane's peer. nil for every other pack. The sequence
	// decides it where the pack is delivered or discarded.
	sourceMismatch *p2pSourceMismatch
}

type ForwardPack struct {
	Destination        TransferPath
	TransferFrameBytes []byte
	Ctx                context.Context
}

type TransferOptions struct {
	// items can choose to not be acked
	// in this case, the ack callback is called on send, and no retry is done
	// when false, items may arrive out of order amongst un-acked sequence neighbors
	Ack bool
	// use a companion contract
	// a companion contract replies to an existing contract
	// using this option limits the destination to clients that have an active contract to the sender
	CompanionContract bool
	// force contract streams, even when there are zero intermediaries
	ForceStream bool
	// RetainAfterAckTimeout transfers the only recoverable copy to Transfer.
	// Its serialized resend item remains owned until peer Ack or lifecycle
	// cancellation instead of becoming a silent loss at the ordinary deadline.
	RetainAfterAckTimeout bool
}

func DefaultTransferOpts() TransferOptions {
	return TransferOptions{
		Ack:               true,
		CompanionContract: false,
		ForceStream:       false,
	}
}

// decodeTransferOptions applies a variadic option list onto a base
// TransferOptions, returning the result. ctx may be replaced by a transferCtx
// option. Extracted from sendWithTimeoutDetailed so option decoding can be
// unit-tested directly — a missing case for a new option type previously
// shipped silently (the retain option dropped by the switch, see the
// transferOptionsSetRetainAfterAckTimeout case).
func decodeTransferOptions(base TransferOptions, opts []any, ctx *context.Context) TransferOptions {
	for _, opt := range opts {
		switch v := opt.(type) {
		case TransferOptions:
			base = v
		case transferOptionsSetAck:
			base.Ack = v.Ack
		case transferOptionsSetForceStream:
			base.ForceStream = v.ForceStream
		case transferOptionsSetCompanionContract:
			base.CompanionContract = v.CompanionContract
		case transferOptionsSetRetainAfterAckTimeout:
			base.RetainAfterAckTimeout = v.RetainAfterAckTimeout
		case transferCtx:
			if ctx != nil {
				*ctx = v.Ctx
			}
		}
	}
	return base
}

// decodeEncryptionSession returns the per-peer encryption session that a send
// uses. A TransferKey option names it, wherever it is in opts. Without one the
// send uses this client's own session, whose companion bit is the contract's.
func decodeEncryptionSession(transferOpts TransferOptions, opts []any) (role sequenceTlsRole, companion bool) {
	role, companion = sequenceTlsRoleClient, transferOpts.CompanionContract
	for _, opt := range opts {
		if transferKey, ok := opt.(TransferKey); ok {
			if keyRole, ok := sequenceTlsRoleFromProtobuf(transferKey.EncryptionRole); ok {
				role, companion = keyRole, transferKey.EncryptionCompanion
			}
		}
	}
	return role, companion
}

type transferOptionsSetAck struct {
	Ack bool
}

func NoAck() transferOptionsSetAck {
	return transferOptionsSetAck{
		Ack: false,
	}
}

type transferOptionsSetCompanionContract struct {
	CompanionContract bool
}

func CompanionContract() transferOptionsSetCompanionContract {
	return transferOptionsSetCompanionContract{
		CompanionContract: true,
	}
}

type transferOptionsSetForceStream struct {
	ForceStream bool
}

func ForceStream() transferOptionsSetForceStream {
	return transferOptionsSetForceStream{
		ForceStream: true,
	}
}

type transferOptionsSetRetainAfterAckTimeout struct {
	RetainAfterAckTimeout bool
}

func RetainAfterAckTimeout() transferOptionsSetRetainAfterAckTimeout {
	return transferOptionsSetRetainAfterAckTimeout{
		RetainAfterAckTimeout: true,
	}
}

type transferCtx struct {
	Ctx context.Context
}

func Ctx(ctx context.Context) transferCtx {
	return transferCtx{
		Ctx: ctx,
	}
}

type ClientSettings struct {
	SendBufferSize    int
	ForwardBufferSize int
	ReadTimeout       time.Duration
	BufferTimeout     time.Duration
	// if 0, the client will not send control pings
	ControlPingTimeout time.Duration

	// Log, when set, is used by the client and all nested components
	// (propagated to nested settings `Log` fields that are nil).
	// nil resolves to `DefaultLogger()`. See log.go.
	Log Logger

	SendBufferSettings      *SendBufferSettings
	ReceiveBufferSettings   *ReceiveBufferSettings
	ForwardBufferSettings   *ForwardBufferSettings
	ContractManagerSettings *ContractManagerSettings
	StreamManagerSettings   *StreamManagerSettings
	WebRtcSettings          *WebRtcSettings
	EncryptionSettings      *EncryptionSettings

	// ClientKeySeed, when set, is the long-lived Ed25519 client identity key
	// seed (`ed25519.NewKeyFromSeed`); must be `ed25519.SeedSize` (32) bytes.
	// When empty, `ClientKeyManager` generates a fresh seed. Persist the running
	// value (`Client.ClientKeyManager().Seed()`) and reload it on the next run
	// to keep the published `ClientKey` (and contract bindings to it) stable
	// across process lifetimes.
	ClientKeySeed []byte

	// Keep the identity key local: `ClientKeyManager` sends no `ClientKey`
	// control, so the platform holds no registration and `/key/<client_id>`
	// has no key for this client. Only for a client whose key nothing reads.
	// A reader outranks it: with the per-peer session layer on (encryption
	// mode other than off), peers verify the cert signature and identity
	// proof against the published key, so construction logs an error and
	// publishes anyway. The zero value publishes.
	SkipClientKeyPublication bool

	// ClientKeyRegistrationRequired publishes the key through processed OOB
	// control and allows the caller to wait until the platform holds it.
	ClientKeyRegistrationRequired bool

	ProtocolVersion int

	DefaultTransferOpts TransferOptions
}

// MinimumMessageLenLimit returns the smallest per-transport framer
// `MaxMessageLen` (and receive-side caps, e.g. `websocket.SetReadLimit`) the
// runtime can reliably operate under. Below it, the per-peer handshake can
// deadlock: the TLS server flight ships as one large `EncryptedControl{Handshake}`
// Pack, and if any hop's framer rejects it as oversized the stream closes
// mid-handshake, the retransmit re-sends the same oversized pack, and both sides
// time out.
//
// Worst-case sizing (verified against the active TLS profile — TLS 1.3,
// X25519MLKEM768 hybrid group, ephemeral ECDSA P-256 cert, mTLS):
//
//	ServerHello ~1.2 KiB (MLKEM768 key share ~1.1 KiB), ChangeCipherSpec ~6 B,
//	EncryptedExtensions ~10 B, CertificateRequest ~30 B, Certificate ~500–600 B,
//	CertificateVerify ~80 B, Finished ~45 B, + ~5 B record header each
//	  ≈ 2 KiB raw; + ~200 B EC/Frame/Pack/TransferFrame proto wrap ≈ 2.2 KiB
//
// Rounded up to 4 KiB to absorb ASN.1 cert-size jitter, a future larger
// post-quantum key share, and protobuf field-tag drift. Production transports
// default well above this; tests and embedded callers should plumb it through
// their framer caps (and matching receive-side limits):
//
//	settings.FramerSettings.MaxMessageLen = max(yourValue, int(client.MinimumMessageLenLimit()))
//
// fork: 16 KiB, as upstream. The per-peer TLS handshake flights (X25519MLKEM768,
// mTLS) are 4.9 KB in the lab and a production capture reached 9,124 bytes; at the
// fork's old 4 KiB value the native identity's sessions ended with "websocket:
// read limit exceeded" within seconds of connecting.
func (self *ClientSettings) MinimumMessageLenLimit() ByteCount {
	return ByteCount(16 * 1024)
}

// note all callbacks are wrapped to check for nil and recover from errors
type Client struct {
	platformClock *PlatformClock
	ctx           context.Context
	cancel        context.CancelFunc

	clientId  Id
	clientTag string
	clientOob OutOfBandControl

	log Logger

	settings *ClientSettings

	receiveCallbacks *CallbackList[ReceiveFunction]
	forwardCallbacks *CallbackList[ForwardFunction]

	loopback chan *SendPack

	routeManager             *RouteManager
	contractManager          *ContractManager
	webRtcManager            *WebRtcManager
	streamManager            *StreamManager
	sendBuffer               *SendBuffer
	receiveBuffer            *ReceiveBuffer
	forwardBuffer            *ForwardBuffer
	clientKeyManager         *ClientKeyManager
	encryptionSessionManager *EncryptionSessionManager

	// ready is closed by NewClientWithTag right before it returns, once every
	// manager, buffer, callback, and the `run` loop are wired up. See
	// ReadyNotify for the gating contract.
	ready chan struct{}

	// contractManagerUnsub func()
	webRtcManagerUnsub func()
	streamManagerUnsub func()

	unreliableFlightWaitCount           atomic.Uint64
	unreliableFlightWaitNanoseconds     atomic.Uint64
	unreliableFlightMaximumWaitNanos    atomic.Uint64
	unreliableFlightGapCount            atomic.Uint64
	unreliableFlightTimeoutCount        atomic.Uint64
	unreliableFlightReductionCount      atomic.Uint64
	unreliableFlightMaximumBytes        atomic.Uint64
	unreliableFlightMaximumLimit        atomic.Uint64
	unreliableFlightMaximumMessages     atomic.Uint64
	unreliableFlightMaximumMessageLimit atomic.Uint64

	// receive-hold counters for the committed-prefix policy (upstream connect THROUGHPUTFIX
	// §37.20, ported from upstream 609cb1b6). receiveQueueEvictionCount and
	// receiveQueueEvictionByteCount must stay at zero under
	// ReceiveHoldCommittedPrefix: an acknowledged item is never discarded,
	// which is what the policy buys over ReceiveHoldEvict. Under
	// ReceiveHoldEvict they count a held item removed after it was already
	// acknowledged, i.e. the withdrawal the committed-prefix policy exists to
	// remove.
	receiveQueueEvictionCount     atomic.Uint64
	receiveQueueEvictionByteCount atomic.Uint64
	// items evicted while still held tentatively (never acknowledged), so
	// their removal costs the sender a resend rather than a withdrawal
	receiveQueueTentativeEvictionCount     atomic.Uint64
	receiveQueueTentativeEvictionByteCount atomic.Uint64
	// held items that crossed the commit boundary and were acknowledged
	receiveQueueCommitCount atomic.Uint64

	// handoff census for the inbound Pack channel: how often a full channel
	// made a reader wait, how often that wait was rescued by a release, and
	// how often the arrival was dropped instead. Observation only; no counter
	// here selects a behaviour.
	receivePackHandoffWaitCount     atomic.Uint64
	receivePackHandoffWaitSuccess   atomic.Uint64
	receivePackHandoffDropCount     atomic.Uint64
	receivePackHandoffDropByteCount atomic.Uint64

	// source policy counters for this client: forged source drops by kind,
	// and bound lane mismatches by mode and outcome. They mirror into the
	// process aggregate that /metrics reads.
	p2pSources p2pSourceCounters
}

// ClientReceiveStatsSnapshot is an immutable, lock-free view of receive-pump
// admission loss. Pack bytes are application message bytes, not encoded
// carrier bytes. Counters are monotonic for the lifetime of one Client.
type ClientReceiveStatsSnapshot struct {
	ForgedSourceDropCount         uint64
	ForgedSourcePlatformDropCount uint64
	ForgedSourceSelfDropCount     uint64
	SourceMismatchCount           uint64
	SourceMismatchDecodedCount    uint64
	SourceMismatchRejectedCount   uint64
	SourceMismatchDroppedCount    uint64
	PackHandoffDropCount          uint64
	PackHandoffDropByteCount      uint64
	PackHandoffWaitCount          uint64
	PackHandoffWaitSuccess        uint64
}

// ReceiveStats reads the independently updated receive counters without
// stopping receive processing.
func (self *Client) ReceiveStats() ClientReceiveStatsSnapshot {
	platformDrops, selfDrops := self.p2pSources.forged()
	return ClientReceiveStatsSnapshot{
		ForgedSourceDropCount:         platformDrops + selfDrops,
		ForgedSourcePlatformDropCount: platformDrops,
		ForgedSourceSelfDropCount:     selfDrops,
		SourceMismatchCount:           self.p2pSources.mismatchTotal(),
		SourceMismatchDecodedCount:    self.p2pSources.mismatchAt(p2pSourceModeCount, p2pSourceOutcomeDecoded),
		SourceMismatchRejectedCount:   self.p2pSources.mismatchAt(p2pSourceModeCount, p2pSourceOutcomeRejected),
		SourceMismatchDroppedCount:    self.p2pSources.mismatchAt(p2pSourceModeCount, p2pSourceOutcomeDropped) + self.p2pSources.mismatchAt(p2pSourceModeDrop, p2pSourceOutcomeDropped),
		PackHandoffDropCount:          self.receivePackHandoffDropCount.Load(),
		PackHandoffDropByteCount:      self.receivePackHandoffDropByteCount.Load(),
		PackHandoffWaitCount:          self.receivePackHandoffWaitCount.Load(),
		PackHandoffWaitSuccess:        self.receivePackHandoffWaitSuccess.Load(),
	}
}

// recordReceivePackHandoffDrop counts a receive-side Pack that could not be
// handed to its sequence. Transfer retransmission is responsible for recovery.
func (self *Client) recordReceivePackHandoffDrop(messageByteCount ByteCount) {
	if self == nil {
		return
	}
	self.receivePackHandoffDropCount.Add(1)
	self.receivePackHandoffDropByteCount.Add(uint64(messageByteCount))
}

// ReceiveQueueEvictionCount returns the number of held items that were
// removed after already being acknowledged. Under ReceiveHoldCommittedPrefix
// this stays zero; a nonzero value under that policy means the commit
// boundary's gap estimate under-counted.
func (self *Client) ReceiveQueueEvictionCount() uint64 {
	return self.receiveQueueEvictionCount.Load()
}

// ReceiveQueueEvictionByteCount is the byte-count counterpart of
// ReceiveQueueEvictionCount.
func (self *Client) ReceiveQueueEvictionByteCount() uint64 {
	return self.receiveQueueEvictionByteCount.Load()
}

// ReceiveQueueTentativeEvictionCount returns the number of held items that
// were removed while still tentative (unacknowledged, below no withdrawal
// cost) to admit an earlier arrival.
func (self *Client) ReceiveQueueTentativeEvictionCount() uint64 {
	return self.receiveQueueTentativeEvictionCount.Load()
}

// ReceiveQueueTentativeEvictionByteCount is the byte-count counterpart of
// ReceiveQueueTentativeEvictionCount.
func (self *Client) ReceiveQueueTentativeEvictionByteCount() uint64 {
	return self.receiveQueueTentativeEvictionByteCount.Load()
}

// ReceiveQueueCommitCount returns the number of held items that crossed the
// commit boundary and were acknowledged.
func (self *Client) ReceiveQueueCommitCount() uint64 {
	return self.receiveQueueCommitCount.Load()
}

var errTransferRouteWriteTimeout = errors.New("Timeout.")

type ClientSendRecoveryStatsSnapshot struct {
	InitialWriteCount                     uint64
	InitialFrameCount                     uint64
	InitialMessageByteCount               uint64
	TimeoutResendWriteCount               uint64
	AckPendingResendPreemptCount          uint64
	CarrierChangeWriteCount               uint64
	SelectiveGapWriteCount                uint64
	AckTailProbeWriteCount                uint64
	CumulativeProbeWriteCount             uint64
	RecoveryWriteErrorCount               uint64
	MissingContractWriteCount             uint64
	MissingContractRequestCount           uint64
	CompactRecoveryAckCount               uint64
	CompactRecoveryContractCount          uint64
	UnreliableFlowIsolationBypassCount    uint64
	UnreliableNoAckAdmissionBypassCount   uint64
	UnreliableFlowReserveSelectionCount   uint64
	UnreliableFlowReserveUseCount         uint64
	UnreliableFlightWaitCount             uint64
	UnreliableFlightWaitDuration          time.Duration
	UnreliableFlightMaximumWaitDuration   time.Duration
	UnreliableFlightGapCount              uint64
	UnreliableFlightTimeoutCount          uint64
	UnreliableFlightReductionCount        uint64
	UnreliableFlightMaximumByteCount      uint64
	UnreliableFlightMaximumLimitByteCount uint64
	UnreliableFlightMaximumMessageCount   uint64
	UnreliableFlightMaximumMessageLimit   uint64
}

func (self *Client) SendRecoveryStats() ClientSendRecoveryStatsSnapshot {
	return ClientSendRecoveryStatsSnapshot{
		UnreliableFlightWaitCount: self.unreliableFlightWaitCount.Load(),
		UnreliableFlightWaitDuration: time.Duration(
			self.unreliableFlightWaitNanoseconds.Load(),
		),
		UnreliableFlightMaximumWaitDuration: time.Duration(
			self.unreliableFlightMaximumWaitNanos.Load(),
		),
		UnreliableFlightGapCount:              self.unreliableFlightGapCount.Load(),
		UnreliableFlightTimeoutCount:          self.unreliableFlightTimeoutCount.Load(),
		UnreliableFlightReductionCount:        self.unreliableFlightReductionCount.Load(),
		UnreliableFlightMaximumByteCount:      self.unreliableFlightMaximumBytes.Load(),
		UnreliableFlightMaximumLimitByteCount: self.unreliableFlightMaximumLimit.Load(),
		UnreliableFlightMaximumMessageCount:   self.unreliableFlightMaximumMessages.Load(),
		UnreliableFlightMaximumMessageLimit:   self.unreliableFlightMaximumMessageLimit.Load(),
	}
}

func (self *Client) observeUnreliableFlightWait(waitDuration time.Duration) {
	if waitDuration <= 0 {
		return
	}
	waitNanoseconds := uint64(waitDuration)
	self.unreliableFlightWaitNanoseconds.Add(waitNanoseconds)
	for maximumWait := self.unreliableFlightMaximumWaitNanos.Load(); maximumWait < waitNanoseconds &&
		!self.unreliableFlightMaximumWaitNanos.CompareAndSwap(maximumWait, waitNanoseconds); maximumWait = self.unreliableFlightMaximumWaitNanos.Load() {
	}
}

func (self *Client) observeUnreliableFlight(controller *sendFlightController) {
	if controller == nil || !controller.limited {
		return
	}
	byteCount := uint64(max(controller.byteCount, 0))
	for maximumByteCount := self.unreliableFlightMaximumBytes.Load(); maximumByteCount < byteCount &&
		!self.unreliableFlightMaximumBytes.CompareAndSwap(maximumByteCount, byteCount); maximumByteCount = self.unreliableFlightMaximumBytes.Load() {
	}
	byteLimit := uint64(max(controller.byteLimit, 0))
	for maximumByteLimit := self.unreliableFlightMaximumLimit.Load(); maximumByteLimit < byteLimit &&
		!self.unreliableFlightMaximumLimit.CompareAndSwap(maximumByteLimit, byteLimit); maximumByteLimit = self.unreliableFlightMaximumLimit.Load() {
	}
	messageCount := uint64(max(controller.messageCount, 0))
	for maximumMessageCount := self.unreliableFlightMaximumMessages.Load(); maximumMessageCount < messageCount &&
		!self.unreliableFlightMaximumMessages.CompareAndSwap(maximumMessageCount, messageCount); maximumMessageCount = self.unreliableFlightMaximumMessages.Load() {
	}
	messageLimit := uint64(max(controller.messageLimit, 0))
	for maximumMessageLimit := self.unreliableFlightMaximumMessageLimit.Load(); maximumMessageLimit < messageLimit &&
		!self.unreliableFlightMaximumMessageLimit.CompareAndSwap(maximumMessageLimit, messageLimit); maximumMessageLimit = self.unreliableFlightMaximumMessageLimit.Load() {
	}
}

func NewClientWithDefaults(
	ctx context.Context,
	clientId Id,
	clientOob OutOfBandControl,
) *Client {
	return NewClient(
		ctx,
		clientId,
		clientOob,
		DefaultClientSettings(),
	)
}

func NewClient(
	ctx context.Context,
	clientId Id,
	clientOob OutOfBandControl,
	settings *ClientSettings,
) *Client {
	clientTag := clientId.String()
	return NewClientWithTag(ctx, clientId, clientTag, clientOob, settings)
}

func NewClientWithTag(
	ctx context.Context,
	clientId Id,
	clientTag string,
	clientOob OutOfBandControl,
	settings *ClientSettings,
) *Client {
	cancelCtx, cancel := context.WithCancel(ctx)
	log := loggerOrDefault(settings.Log)
	client := &Client{
		ctx:              cancelCtx,
		cancel:           cancel,
		clientId:         clientId,
		clientTag:        clientTag,
		clientOob:        clientOob,
		log:              log,
		settings:         settings,
		receiveCallbacks: NewCallbackList[ReceiveFunction](),
		forwardCallbacks: NewCallbackList[ForwardFunction](),
		loopback:         make(chan *SendPack),
		ready:            make(chan struct{}),
	}

	client.platformClock = NewPlatformClock(nil)
	if control, ok := clientOob.(*ApiOutOfBandControl); ok && control != nil && control.api != nil {
		control.api.SetPlatformClock(client.platformClock)
	}
	routeManager := NewRouteManagerWithLogger(ctx, clientTag, log)
	contractManager := NewContractManager(ctx, client, settings.ContractManagerSettings)
	webRtcManager := NewWebRtcManager(ctx, NewClientSignalSender(client), settings.WebRtcSettings)
	// The STUN reachability probe is process-wide and log-only, but it must
	// report the endpoints this client actually gathers from.
	SetActiveWebRtcSettings(settings.WebRtcSettings)
	streamManager := NewStreamManager(ctx, client, webRtcManager, settings.StreamManagerSettings)
	// ClientKeyManager must precede EncryptionSessionManager — the latter holds
	// a reference to sign the published TLS cert
	// (`EncryptedKey.ClientKeySignedTlsCertificate`) and per-peer identity proofs.
	clientKeyManager, err := NewClientKeyManager(client.ctx, client)
	if err != nil {
		log.Errorf("[key]%s could not initialize client key: %s\n", client.ClientTag(), err)
		clientKeyManager = nil
	}
	encryptionSessionManager := NewEncryptionSessionManager(client.ctx, client, clientKeyManager, client.settings.EncryptionSettings)

	// client.contractManagerUnsub = client.AddReceiveCallback(contractManager.Receive)
	client.webRtcManagerUnsub = ReceiveSignalsFromClient(client, webRtcManager)
	client.streamManagerUnsub = client.AddReceiveCallback(streamManager.Receive)

	client.initBuffers(routeManager, contractManager, webRtcManager, streamManager, clientKeyManager, encryptionSessionManager)

	go HandleError(client.run, cancel)

	// Mark the client fully constructed: manager goroutines started above (e.g.
	// `publishEncryptedKey`, `providePing`) gate their first send on this so they
	// don't race the wiring above.
	close(client.ready)

	return client
}

// ReadyNotify returns a channel closed once `NewClientWithTag` has finished
// wiring the client (managers, callbacks, buffers, `run` loop). Any goroutine
// launched during construction must wait on it (or `ctx.Done()`) before its
// first send into the client's send path.
func (self *Client) ReadyNotify() <-chan struct{} {
	return self.ready
}

// Log is the logger used by this client and its nested components.
func (self *Client) Log() Logger {
	return self.log
}

// initBuffers runs at the end of `NewClientWithTag`, before `ready` is
// closed: the send path must exist before manager goroutines gated on
// `ReadyNotify` (such as the encryption key publish) make their first send.
func (self *Client) initBuffers(
	routeManager *RouteManager,
	contractManager *ContractManager,
	webRtcManager *WebRtcManager,
	streamManager *StreamManager,
	clientKeyManager *ClientKeyManager,
	encryptionSessionManager *EncryptionSessionManager,
) {
	self.routeManager = routeManager
	self.contractManager = contractManager
	self.webRtcManager = webRtcManager
	self.streamManager = streamManager
	self.clientKeyManager = clientKeyManager
	self.encryptionSessionManager = encryptionSessionManager

	// sendBuffer / receiveBuffer / forwardBuffer come first because
	// `EncryptionSessionManager` publishes its cert (via `EncryptedKey`)
	// at construction time, and the publish path goes through
	// `sendBuffer.Pack`.
	self.sendBuffer = NewSendBuffer(self.ctx, self, self.settings.SendBufferSettings)
	self.receiveBuffer = NewReceiveBuffer(self.ctx, self, self.settings.ReceiveBufferSettings)
	self.forwardBuffer = NewForwardBuffer(self.ctx, self, self.settings.ForwardBufferSettings)
}

func (self *Client) EncryptionSessionManager() *EncryptionSessionManager {
	return self.encryptionSessionManager
}

// unwrapFrame opens an outer-wrapped TransferFrame from `sourceId`. `roleHint`
// (the sender's session role; may be `SequenceRoleUnknown`) selects the
// complement local session to try first; `companionHint` (the sender's session
// companion; nil when the sender omitted it) further pins the exact companion
// session. With a role hint but no companion hint, both companion sessions of
// the complement role are tried; with no role hint, every per-peer session is
// tried. Each candidate session's ciphers are tried (established plus, briefly
// during a rekey, the prior established) until one authenticates. Returns the
// plaintext inner bytes and the local session role and companion that
// decrypted them (used as the receive sequence's role/companion). Wait-free:
// it never blocks the receive loop.
func (self *Client) unwrapFrame(sourceId Id, roleHint protocol.SequenceRole, companionHint *bool, wrapped []byte) ([]byte, sequenceTlsRole, bool, error) {
	if self.encryptionSessionManager == nil {
		return nil, sequenceTlsRoleServer, false, fmt.Errorf("encryption disabled")
	}
	// A wrapped frame can only be opened by the complement of the sender's
	// session role (the other local session is the opposite TLS direction
	// with a different key), so a present role hint narrows us to that role —
	// and a present companion hint pins exactly one session (Option 1). A role
	// hint without a companion hint leaves both companion sessions as
	// candidates. With no role hint — the sender omitted it for on-wire
	// anonymity — trial-decrypt against every per-peer session (Option 2).
	var ordered []*peerEncryptionSession
	if senderRole, ok := sequenceTlsRoleFromProtobuf(roleHint); ok {
		complement := senderRole.complement()
		if companionHint != nil {
			if s := self.encryptionSessionManager.Lookup(sourceId, complement, *companionHint); s != nil {
				ordered = append(ordered, s)
			}
		} else {
			ordered = self.encryptionSessionManager.sessionsForPeerRole(sourceId, complement)
		}
	} else {
		ordered = self.encryptionSessionManager.sessionsForPeer(sourceId)
	}
	if len(ordered) == 0 {
		return nil, sequenceTlsRoleServer, false, fmt.Errorf("no encryption session for peer %s", sourceId)
	}
	for _, session := range ordered {
		for _, cipher := range session.decryptCiphers() {
			if plaintext, err := cipher.Open(wrapped); err == nil {
				return plaintext, session.role, session.companion, nil
			}
		}
	}
	return nil, sequenceTlsRoleServer, false, fmt.Errorf("no encryption session for peer %s could decrypt", sourceId)
}

// ClientKeyManager returns the client's Ed25519 key manager. It may be nil:
// when key initialization fails, `NewClientWithTag` logs the error and
// continues without one.
func (self *Client) ClientKeyManager() *ClientKeyManager {
	return self.clientKeyManager
}

// WebRtcManager is the manager of this client's peer connections and of the
// signaling of the webrtc extender carrier.
func (self *Client) WebRtcManager() *WebRtcManager {
	return self.webRtcManager
}

func (self *Client) RouteManager() *RouteManager {
	return self.routeManager
}

func (self *Client) ContractManager() *ContractManager {
	return self.contractManager
}

func (self *Client) ClientId() Id {
	return self.clientId
}

func (self *Client) ClientTag() string {
	return self.clientTag
}

func (self *Client) ClientOob() OutOfBandControl {
	return self.clientOob
}

// ReportAbuse flags the peer that sent from `source` as abusive in a peer
// audit sent to the platform. It is called by the security layer when a
// peer's traffic trips an incident policy (for example a blocklisted
// protocol).
func (self *Client) ReportAbuse(source TransferPath) {
	peerAudit := NewSequencePeerAudit(self, source, 0)
	peerAudit.Update(func(peerAudit *PeerAudit) {
		peerAudit.Abuse = true
	})
	peerAudit.Complete()
}

// ForwardWithTimeout forwards pre-marshalled `TransferFrame` bytes toward the
// destination encoded in their TransferPath. It reports only the enqueue —
// not delivery: `true` means accepted, and the forward buffer then takes
// ownership of `transferFrameBytes` (returning them to the message pool after
// the write).
func (self *Client) ForwardWithTimeout(transferFrameBytes []byte, timeout time.Duration, opts ...any) bool {
	success, err := self.ForwardWithTimeoutDetailed(transferFrameBytes, timeout, opts...)
	return success && err == nil
}

// ForwardWithTimeoutDetailed is the Detailed form of ForwardWithTimeout. On
// success the forward buffer takes ownership of `transferFrameBytes`.
func (self *Client) ForwardWithTimeoutDetailed(transferFrameBytes []byte, timeout time.Duration, opts ...any) (bool, error) {
	select {
	case <-self.ctx.Done():
		return false, errors.New("Done")
	default:
	}

	path, err := FilteredTransferPath(transferFrameBytes)
	if err != nil {
		// bad protobuf
		return false, err
	}

	destination := path.DestinationMask()

	ctx := self.ctx
	for _, opt := range opts {
		switch v := opt.(type) {
		case transferCtx:
			ctx = v.Ctx
		}
	}

	forwardPack := &ForwardPack{
		Destination:        destination,
		TransferFrameBytes: transferFrameBytes,
		Ctx:                ctx,
	}

	return self.forwardBuffer.Pack(forwardPack, timeout)
}

// Forward is ForwardWithTimeout with no timeout: it waits indefinitely for
// the frame to be accepted into the forward queue.
func (self *Client) Forward(transferFrameBytes []byte, opts ...any) bool {
	return self.ForwardWithTimeout(transferFrameBytes, -1, opts...)
}

// SendWithTimeout sends `frame` to `destination` and reports whether it was
// accepted into the send queue; the acknowledgment is delivered asynchronously
// to `ackCallback` (see SendWithTimeoutDetailed).
func (self *Client) SendWithTimeout(
	frame *protocol.Frame,
	destination TransferPath,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) bool {
	success, err := self.SendWithTimeoutDetailed(frame, destination, ackCallback, timeout, opts...)
	return success && err == nil
}

// SendWithTimeoutDetailed sends `frame` to `destination` and returns whether
// it was accepted into the send queue. On acceptance the send sequence takes
// ownership of `frame.MessageBytes`. `ackCallback` (may be nil) is invoked
// asynchronously: once with nil when the message is acknowledged, or with a
// non-nil error if the send is abandoned (no contract, sequence closed).
func (self *Client) SendWithTimeoutDetailed(
	frame *protocol.Frame,
	destination TransferPath,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) (bool, error) {
	return self.sendWithTimeoutDetailed(
		frame,
		destination,
		MultiHopId{},
		ackCallback,
		timeout,
		opts...,
	)
}

// SendMultiHopWithTimeout sends `frame` through one or more intermediary
// hops toward the final destination in `destination`; the ack arrives
// asynchronously via `ackCallback` (see SendMultiHopWithTimeoutDetailed).
func (self *Client) SendMultiHopWithTimeout(
	frame *protocol.Frame,
	destination MultiHopId,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) bool {
	success, err := self.SendMultiHopWithTimeoutDetailed(frame, destination, ackCallback, timeout, opts...)
	return success && err == nil
}

// SendMultiHopWithTimeoutDetailed is the Detailed form of
// SendMultiHopWithTimeout. Ownership, ack, and timeout semantics match
// SendWithTimeoutDetailed.
func (self *Client) SendMultiHopWithTimeoutDetailed(
	frame *protocol.Frame,
	destination MultiHopId,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) (bool, error) {
	if destination.Len() == 0 {
		return false, errors.New("Must have at least one destination id.")
	}
	intermediaryIds, destinationId := destination.SplitTail()
	// note we do not force stream here
	// legacy no-intermediary will not use streams by default
	return self.sendWithTimeoutDetailed(
		frame,
		DestinationId(destinationId),
		intermediaryIds,
		ackCallback,
		timeout,
		opts...,
	)
}

func (self *Client) sendWithTimeout(
	frame *protocol.Frame,
	destination TransferPath,
	intermediaryIds MultiHopId,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) bool {
	success, err := self.sendWithTimeoutDetailed(frame, destination, intermediaryIds, ackCallback, timeout, opts...)
	return success && err == nil
}

// sendWithTimeoutDetailed is the core send path shared by
// SendWithTimeoutDetailed and SendMultiHopWithTimeoutDetailed. On
// acceptance the send sequence owns `frame.MessageBytes` and `ackCallback`
// fires asynchronously (nil on ack, a non-nil error if the send is
// abandoned).
func (self *Client) sendWithTimeoutDetailed(
	frame *protocol.Frame,
	destination TransferPath,
	intermediaryIds MultiHopId,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) (bool, error) {
	if !destination.IsDestinationMask() {
		panic(fmt.Errorf("Destination required for send: %s", destination))
	}
	if destination.IsStream() {
		panic(fmt.Errorf("Destination must not be a stream: %s", destination))
	}

	select {
	case <-self.ctx.Done():
		return false, errors.New("Done")
	default:
	}

	ctx := self.ctx
	transferOpts := decodeTransferOptions(self.settings.DefaultTransferOpts, opts, &ctx)
	encryptionRole, encryptionCompanion := decodeEncryptionSession(transferOpts, opts)

	messageByteCount := ByteCount(len(frame.MessageBytes))
	sendPack := &SendPack{
		TransferOptions:     transferOpts,
		Frame:               frame,
		Destination:         destination,
		IntermediaryIds:     intermediaryIds,
		AckCallback:         ackCallback,
		MessageByteCount:    messageByteCount,
		Ctx:                 ctx,
		EncryptionRole:      encryptionRole,
		EncryptionCompanion: encryptionCompanion,
	}

	if sendPack.Destination.DestinationId == self.clientId {
		// loopback
		if timeout < 0 {
			select {
			case <-ctx.Done():
				return false, errors.New("Done")
			case <-self.ctx.Done():
				return false, errors.New("Done")
			case self.loopback <- sendPack:
				return true, nil
			}
		} else if timeout == 0 {
			select {
			case <-ctx.Done():
				return false, errors.New("Done")
			case <-self.ctx.Done():
				return false, errors.New("Done")
			case self.loopback <- sendPack:
				return true, nil
			default:
				return false, nil
			}
		} else {
			select {
			case <-ctx.Done():
				return false, errors.New("Done")
			case <-self.ctx.Done():
				return false, errors.New("Done")
			case self.loopback <- sendPack:
				return true, nil
			case <-time.After(timeout):
				return false, nil
			}
		}
	} else {
		return self.sendBuffer.Pack(sendPack, timeout)
	}
}

// SendControlWithTimeout sends `frame` to the platform control channel
// (`ControlId`); ack and ownership semantics match SendWithTimeoutDetailed.
func (self *Client) SendControlWithTimeout(frame *protocol.Frame, ackCallback AckFunction, timeout time.Duration) bool {
	return self.SendWithTimeout(
		frame,
		DestinationId(ControlId),
		ackCallback,
		timeout,
	)
}

// Send sends `frame` to `destination`, waiting indefinitely for acceptance
// into the send queue; the ack arrives asynchronously via `ackCallback`
// (SendWithTimeout with no timeout).
func (self *Client) Send(frame *protocol.Frame, destination TransferPath, ackCallback AckFunction) bool {
	return self.SendWithTimeout(frame, destination, ackCallback, -1)
}

// SendControl sends `frame` to the platform control channel (`ControlId`),
// waiting indefinitely for acceptance into the send queue
// (SendControlWithTimeout with no timeout).
func (self *Client) SendControl(frame *protocol.Frame, ackCallback AckFunction) bool {
	return self.Send(
		frame,
		DestinationId(ControlId),
		ackCallback,
	)
}

// SendMultiHop sends `frame` along the hop chain in `destination`, waiting
// indefinitely for acceptance into the send queue (SendMultiHopWithTimeout
// with no timeout).
func (self *Client) SendMultiHop(frame *protocol.Frame, destination MultiHopId, ackCallback AckFunction) bool {
	return self.SendMultiHopWithTimeout(frame, destination, ackCallback, -1)
}

// ReceiveFunction
func (self *Client) receive(source TransferPath, frames []*protocol.Frame, peer Peer) {
	for _, receiveCallback := range self.receiveCallbacks.Get() {
		c := func() any {
			return HandleError(func() {
				receiveCallback(source, frames, peer)
			})
		}
		if self.log.V(2).Enabled() {
			TraceWithReturn(
				fmt.Sprintf("[c]receive callback %s %s", self.clientTag, CallbackName(receiveCallback)),
				c,
			)
		} else {
			c()
		}
	}
}

// ForwardFunction
// forward hands the frame to every registered forward callback and reports
// how many took it. Zero means the frame was discarded.
func (self *Client) forward(path TransferPath, transferFrameBytes []byte) int {
	forwardCount := 0
	for _, forwardCallback := range self.forwardCallbacks.Get() {
		forwardCount += 1
		c := func() any {
			return HandleError(func() {
				forwardCallback(path, transferFrameBytes)
			})
		}
		if self.log.V(2).Enabled() {
			TraceWithReturn(
				fmt.Sprintf("[c]forward callback %s %s", self.clientTag, CallbackName(forwardCallback)),
				c,
			)
		} else {
			c()
		}
	}
	return forwardCount
}

// AddReceiveCallback registers `receiveCallback` to be invoked for every
// in-order pack delivered to this client. The `frames` slice is valid only
// for the duration of the call. Callbacks run on the delivering sequence's
// goroutine (or the loopback goroutine) — never on the caller's goroutine.
// The returned function removes the callback and is safe to call more than
// once.
//
// A callback holds up its own sequence until it returns, and a newer sequence
// of the same peer waits for that sequence to exit. A callback can call Close,
// Cancel, Flush and ReceiveQueueSizeAndMessageTypes of this client, because the
// wait does not hold the receive buffer lock. A callback that never returns
// keeps its sequence, and the sequence that replaces it, from making progress.
//
// While a replacement waits, the receive loop that called the buffer does not
// read its next frame. That frame can belong to another peer, so a slow callback
// also delays the other peers of this client until it returns.
func (self *Client) AddReceiveCallback(receiveCallback ReceiveFunction) func() {
	callbackId := self.receiveCallbacks.Add(receiveCallback)
	return func() {
		self.receiveCallbacks.Remove(callbackId)
	}
}

// AddForwardCallback registers `forwardCallback` to be invoked for every
// message this client receives that is addressed to a destination other than
// itself (relay traffic). The run loop does not return `transferFrameBytes`
// to the message pool after dispatching, so a callback must not retain them
// past the call.
func (self *Client) AddForwardCallback(forwardCallback ForwardFunction) func() {
	callbackId := self.forwardCallbacks.Add(forwardCallback)
	return func() {
		self.forwardCallbacks.Remove(callbackId)
	}
}

// run is the client's main loop, launched by NewClientWithTag. It is
// started with the client's cancel as the HandleError error handler, so a
// panic in the loop cancels the client context, tearing down the managers,
// buffers, and sequences.
func (self *Client) run() {
	defer self.cancel()

	// receive
	multiRouteReader := self.routeManager.OpenMultiRouteReader(DestinationId(self.clientId))
	defer self.routeManager.CloseMultiRouteReader(multiRouteReader)

	updatePeerAudit := func(source TransferPath, callback func(*PeerAudit)) {
		// immediately send peer audits at this level
		peerAudit := NewSequencePeerAudit(self, source, 0)
		peerAudit.Update(callback)
		peerAudit.Complete()
	}

	// control ping
	if self.clientId != ControlId && 0 < self.settings.ControlPingTimeout {
		go HandleError(func() {
			for {
				// uniform timeout with mean `ControlPingTimeout`
				timeout := time.Duration(mathrand.Int63n(int64(2 * self.settings.ControlPingTimeout)))
				select {
				case <-self.ctx.Done():
					return
				case <-WakeupAfter(timeout, self.settings.ControlPingTimeout):
				}

				ack := make(chan error)
				frame, err := ToFrame(&protocol.ControlPing{}, self.settings.ProtocolVersion)
				if err != nil {
					self.log.Errorf("[c]could not create ping frame = %s", err)
					continue
				}

				self.SendControl(frame, func(err error) {
					select {
					case ack <- err:
					case <-self.ctx.Done():
					}
				})
				// wait for the ack before sending another ping
				select {
				case err := <-ack:
					if err == nil {
						if ok, suppressed := pingLogThrottle.Allow(time.Now()); ok {
							if suppressed > 0 {
								self.log.Infof("[c]ping (%d suppressed)\n", suppressed)
							} else {
								self.log.Infof("[c]ping\n")
							}
						}
					} else {
						if ok, suppressed := pingErrLogThrottle.Allow(time.Now()); ok {
							if suppressed > 0 {
								self.log.Infof("[c]ping err = %s (%d suppressed)\n", err, suppressed)
							} else {
								self.log.Infof("[c]ping err = %s\n", err)
							}
						}
					}
				case <-self.ctx.Done():
					return
				}
			}
		})
	}

	// loopback messages must be serialized
	go HandleError(func() {
		for {
			select {
			case <-self.ctx.Done():
				return
			case sendPack := <-self.loopback:
				HandleError(func() {
					self.receive(
						SourceId(self.clientId),
						[]*protocol.Frame{sendPack.Frame},
						Peer{
							ProvideMode: protocol.ProvideMode_Network,
							TransferKey: TransferKey{
								EncryptionRole:      sendPack.EncryptionRole.complement().toProtobuf(),
								EncryptionCompanion: sendPack.EncryptionCompanion,
							},
						},
					)
					safeAck(sendPack.AckCallback, nil)
					MessagePoolReturn(sendPack.Frame.MessageBytes)
				}, func(err error) {
					safeAck(sendPack.AckCallback, err)
				})
			}
		}
	}, self.cancel)

	for {
		select {
		case <-self.ctx.Done():
			return
		default:
		}

		var transferFrameBytes []byte
		var disposition transferReceiveDisposition
		var err error
		c := func() error {
			transferFrameBytes, disposition, err = multiRouteReader.(*MultiRouteSelector).readWithDisposition(self.ctx, self.settings.ReadTimeout)
			return err
		}
		if self.log.V(2).Enabled() {
			TraceWithReturn(
				fmt.Sprintf("[c]multi route read %s<-", self.clientTag),
				c,
			)
		} else {
			c()
		}
		if err != nil {
			continue
		}

		// at this point, the route is expected to have already parsed the transfer frame
		// and applied basic validation and source/destination checks
		// because of this, errors in parsing the `FilteredTransferFrame` are not expected
		// decode a minimal subset of the full message needed to make a routing decision
		path, err := FilteredTransferPath(transferFrameBytes)
		if err != nil {
			// bad protobuf (unexpected, see route note above)
			MessagePoolReturn(transferFrameBytes)
			continue
		}
		// The enforced half: on a direct peer-to-peer lane a frame naming the
		// platform, which only the platform may do, or naming this client, which
		// only its own traffic does, is forged. A relayed frame can never
		// legitimately name either.
		if kind := forgedSourceKind(disposition, self.clientId, path.SourceId); kind != "" && P2PForgedSourceDropEnabled() {
			self.recordForgedSourceDrop(kind)
			MessagePoolReturn(transferFrameBytes)
			continue
		}
		// The bound half: a frame on a lane bound to one peer naming another
		// source. It is dropped by default. Production streams are direct, so
		// the bound peer is the stream's other end. The platform tells a
		// multihop stream's endpoint only its adjacent hop, so such a stream
		// needs `count` or `off` until the origin is authenticated. A transit
		// hop relays the stream on its own route managers and never reaches
		// this check.
		var mismatch *p2pSourceMismatch
		if boundSourceMismatch(disposition, path.SourceId) {
			if mode := p2pSourceBindingMode(); mode == p2pSourceModeDrop {
				newP2PSourceMismatch(self, mode).dropped()
				MessagePoolReturn(transferFrameBytes)
				continue
			} else if mode == p2pSourceModeCount {
				mismatch = newP2PSourceMismatch(self, mode)
			}
		}
		if path.IsStream() {
			mismatch.dropped()
			if v := self.log.V(1); v.Enabled() {
				v.Infof("[cr] %s cannot route message with stream\n", self.clientTag)
			}
			MessagePoolReturn(transferFrameBytes)
			continue
		}

		source := path.SourceMask()

		if v := self.log.V(1); v.Enabled() {
			v.Infof("[cr] %s %s<-%s s(%s)\n", self.clientTag, path.DestinationId, path.SourceId, path.StreamId)
		}

		if path.DestinationId == self.clientId {
			// the transports have typically not parsed the full `TransferFrame`
			// on error, discard the message and report the peer
			transferFrame := &protocol.TransferFrame{}
			if !unmarshalTransferFrame(transferFrameBytes, transferFrame, false) {
				// bad protobuf
				mismatch.rejected()
				updatePeerAudit(source, func(a *PeerAudit) {
					a.badMessage(ByteCount(len(transferFrameBytes)))
				})
				MessagePoolReturn(transferFrameBytes)
				continue
			}

			// unwrapped tracks whether the frame arrived on the wire as
			// plaintext (true) or wrapped (false). Propagated through the
			// ReceivePack → receiveItem → ack path so an ack mirrors the
			// wrap state of the messages it acknowledges. Mirroring keeps
			// acks legible to peers whose ciphers haven't come up yet.
			unwrapped := true

			// receiveRole is the local per-peer session role that owns this
			// inbound stream, handed to the ReceiveBuffer so the
			// ReceiveSequence holds the right session. Default server: normal
			// peer data (the peer is the TLS client) decrypts under our
			// server session. Adjusted below to the role that actually
			// decrypted a wrapped frame, and to client for a plaintext
			// EncryptedControl carrier (the peer's server-role stream).
			receiveRole := sequenceTlsRoleServer
			// receiveCompanion is the local session identity companion owning
			// this inbound stream (not complemented). Default false; set below
			// from the decrypting session, the plaintext companion hint, or the
			// EncryptedControl.
			receiveCompanion := false

			// outer encrypted wrap: the inner bytes are themselves a
			// `TransferFrame`. A per-peer session for `source` carries the
			// cipher. Forwarders never see this branch — they only look at
			// the outer TransferPath, which is plaintext.
			if 0 < len(transferFrame.EncryptedTransferFrame) {
				unwrapped = false
				// Unwrap is fully non-blocking: if no session can decrypt
				// yet, drop the frame and let the sender's resend recover. A
				// client-role send sequence restarts the handshake on its
				// next burst, so a peer that lost (or never built) its
				// responder session rebuilds it — the drop is transient, not
				// a wedge. Keeping the unwrap path wait-free means no single
				// peer can park the single-threaded, all-peers receive loop.
				unwrappedTransferFrameBytes, decryptRole, decryptCompanion, err := self.unwrapFrame(
					path.SourceId, transferFrame.GetSessionRole(), transferFrame.SessionCompanion, transferFrame.EncryptedTransferFrame)
				if err != nil {
					if v := self.log.V(1); v.Enabled() {
						v.Infof("[cr]unwrap err = %s\n", err)
					}
					mismatch.rejected()
					MessagePoolReturn(transferFrameBytes)
					continue
				}
				receiveRole = decryptRole
				receiveCompanion = decryptCompanion
				unwrappedTransferFrame := &protocol.TransferFrame{}
				if !unmarshalTransferFrame(unwrappedTransferFrameBytes, unwrappedTransferFrame, true) {
					mismatch.rejected()
					updatePeerAudit(source, func(a *PeerAudit) {
						a.badMessage(ByteCount(len(transferFrameBytes)))
					})
					MessagePoolReturn(transferFrameBytes)
					MessagePoolReturn(unwrappedTransferFrameBytes)
					continue
				}
				// the inner TransferPath is AEAD-authenticated; the outer
				// is only the routing hint. A mismatch implies tampering
				// in flight or a routing/sender bug. Drop and audit.
				unwrappedPath, err := TransferPathFromProtobuf(unwrappedTransferFrame.TransferPath)
				if err != nil || unwrappedPath != path {
					if v := self.log.V(1); v.Enabled() {
						v.Infof("[cr] %s outer/inner TransferPath mismatch from %s\n", self.clientTag, path.SourceId)
					}
					mismatch.rejected()
					updatePeerAudit(source, func(a *PeerAudit) {
						a.badMessage(ByteCount(len(transferFrameBytes)))
					})
					MessagePoolReturn(transferFrameBytes)
					MessagePoolReturn(unwrappedTransferFrameBytes)
					continue
				}
				MessagePoolReturn(transferFrameBytes)
				transferFrameBytes = unwrappedTransferFrameBytes
				transferFrame = unwrappedTransferFrame
			}
			// The frame and the wrap it carried are parsed, but that is not the
			// same as accepted: the ack branch below records the outcome once
			// the send buffer took the ack, and the pack branch hands the record
			// to the receive sequence, which decides it at delivery.

			// A plaintext pack with a sender-role hint is the peer's
			// EncryptedControl carrier (its server-role stream). Map the whole
			// sequence to the complement local session — across both the EC packs
			// and the non-EC open/contract packs — so they share one receive
			// sequence; deriving the role per-pack (from the EC frames below)
			// would split the open pack off and gap the handshake. Wrapped packs
			// use the decrypt role from above; the no-hint default is server. The
			// companion hint, when present, pins the companion session (shared by
			// both peers, so taken as-is, not complemented).
			if unwrapped {
				if senderRole, ok := sequenceTlsRoleFromProtobuf(transferFrame.GetSessionRole()); ok {
					receiveRole = senderRole.complement()
				}
				if transferFrame.SessionCompanion != nil {
					receiveCompanion = transferFrame.GetSessionCompanion()
				}
			}

			ack := transferFrame.Ack
			pack := transferFrame.Pack

			if frame := transferFrame.GetFrame(); frame != nil {

				switch frame.GetMessageType() {
				case protocol.MessageType_TransferAck:
					ack = &protocol.Ack{}
					if err := ProtoUnmarshal(frame.GetMessageBytes(), ack); err != nil {
						// bad protobuf
						mismatch.rejected()
						updatePeerAudit(source, func(a *PeerAudit) {
							a.badMessage(ByteCount(len(transferFrameBytes)))
						})
						MessagePoolReturn(transferFrameBytes)
						continue
					}

				case protocol.MessageType_TransferPack:
					var ok bool
					pack, ok = decodePack(frame.GetMessageBytes())
					if !ok {
						// bad protobuf
						mismatch.rejected()
						updatePeerAudit(source, func(a *PeerAudit) {
							a.badMessage(ByteCount(len(transferFrameBytes)))
						})
						MessagePoolReturn(transferFrameBytes)
						continue
					}

				default:
					mismatch.rejected()
					updatePeerAudit(source, func(a *PeerAudit) {
						a.badMessage(ByteCount(len(transferFrameBytes)))
					})
					MessagePoolReturn(transferFrameBytes)
					continue
				}
			}

			if ack == nil && pack == nil {
				// An envelope with neither an ack nor a pack has nothing for a
				// consumer to take, so it was not accepted.
				mismatch.rejected()
				MessagePoolReturn(transferFrameBytes)
				continue
			}

			if ack != nil {
				c := func() bool {
					defer MessagePoolReturn(transferFrameBytes)
					return self.sendBuffer.Ack(
						source.Reverse(),
						ack,
						self.settings.BufferTimeout,
					)
				}
				var accepted bool
				if self.log.V(2).Enabled() {
					accepted = TraceWithReturn(
						fmt.Sprintf("[cr]ack %s %s<-%s s(%s)", self.clientTag, path.DestinationId, path.SourceId, path.SourceId),
						c,
					)
				} else {
					accepted = c()
				}
				// Only an ack the buffer matched to a pending send was accepted
				if accepted {
					mismatch.decoded()
				} else {
					mismatch.rejected()
				}
			}
			if pack != nil {
				sequenceId, err := IdFromBytes(pack.SequenceId)
				if err != nil {
					// bad protobuf
					mismatch.rejected()
					MessagePoolReturn(transferFrameBytes)
					continue
				}
				// Optimistic EC apply: deliver EncryptedControl frames straight to
				// the per-peer session from the receive loop, bypassing the in-order
				// ReceiveSequence drain (which can stall on a sequence gap from a
				// transport reform or loss). EC frames only piggyback that ordering
				// to reuse the retransmit/route plumbing; each handler below is safe
				// to invoke off-order:
				//   - Handshake: the optimistic handler checks the role, epoch,
				//     handshake state and record prefix before delivering bytes.
				//   - IdentityProof: `receivePeerIdentityProof` short-circuits once
				//     verified, failed, or already buffered — safe to re-deliver.
				// The ReceiveSequence's later in-order delivery still runs and
				// short-circuits in both handlers (just a re-unmarshal). Gated on
				// `unwrapped` (EC packs are always ForceUnwrapped) to skip the
				// wrapped app-data hot path.
				if unwrapped && self.encryptionSessionManager != nil {
					for _, frame := range pack.Frames {
						if frame == nil || frame.MessageType != protocol.MessageType_TransferEncryptedControl {
							continue
						}
						ec := &protocol.EncryptedControl{}
						if err := ProtoUnmarshal(frame.MessageBytes, ec); err != nil {
							continue
						}
						senderRole, ok := sequenceTlsRoleFromProtobuf(ec.SessionRole)
						if !ok {
							continue
						}
						// This stream maps to the complement local session —
						// the one the EncryptedControl drives — keyed by the
						// EC's echoed identity companion. The receive sequence
						// holds it (keeping it alive through the handshake),
						// matching where the EC routes below.
						receiveRole = senderRole.complement()
						receiveCompanion = ec.GetCompanion()
						// Optimistically apply to the complement local session
						// if it already exists; the ReceiveSequence's in-order
						// delivery getOrCreates it otherwise.
						session := self.encryptionSessionManager.Lookup(path.SourceId, senderRole.complement(), ec.GetCompanion())
						if session == nil {
							continue
						}
						var controlEpochId Id
						if raw := ec.GetEpochId(); len(raw) > 0 {
							parsed, err := IdFromBytes(raw)
							if err != nil || parsed == (Id{}) {
								continue
							}
							controlEpochId = parsed
						}
						switch ec.ControlType {
						case protocol.EncryptedControlType_EncryptedControlHandshake:
							session.optimisticallyDeliverHandshakeForEpoch(ec.Payload, controlEpochId)
						case protocol.EncryptedControlType_EncryptedControlIdentityProof:
							// Optimistic path must not create epoch state from a
							// stale/reordered/retransmitted proof; only deliver
							// against an epoch that already exists. The in-order
							// path (DeliverEncryptedControl) still handles a proof
							// that races ahead of the local handshake by creating
							// the epoch to buffer it.
							if session.currentEpoch() != nil {
								session.receivePeerIdentityProofForEpoch(ec.Payload, controlEpochId)
							}
						}
					}
				}
				messageByteCount := MessageByteCount(pack.Frames)
				c := func() bool {
					owned, admitted, err := self.receiveBuffer.pack(&ReceivePack{
						Source:              source,
						SequenceId:          sequenceId,
						Pack:                pack,
						ReceiveCallback:     self.receive,
						MessageByteCount:    messageByteCount,
						TransferFrameBytes:  transferFrameBytes,
						Unwrapped:           unwrapped,
						EncryptionRole:      receiveRole,
						EncryptionCompanion: receiveCompanion,
						sourceMismatch:      mismatch,
					}, self.settings.BufferTimeout)
					if !owned {
						MessagePoolReturn(transferFrameBytes)
					}
					return admitted && err == nil
				}
				var accepted bool
				if self.log.V(2).Enabled() {
					accepted = TraceWithReturn(
						fmt.Sprintf("[cr]pack %s %s<-%s s(%s)", self.clientTag, path.DestinationId, path.SourceId, path.StreamId),
						c,
					)
				} else {
					accepted = c()
				}
				// An admitted pack belongs to its receive sequence, which records
				// the outcome where the pack is delivered or discarded: the
				// contract check and the fail-closed plaintext gate both run
				// there, after admission.
				if !accepted {
					mismatch.rejected()
				}
			}
		} else {
			// A frame for another destination. A forward callback takes it and
			// leaves this client, which neither decoded nor dropped it, so no
			// mismatch outcome is recorded. A frame no callback takes is
			// discarded here and counted as dropped.
			c := func() int {
				return self.forward(
					path,
					transferFrameBytes,
				)
			}
			var forwardCount int
			if self.log.V(1).Enabled() {
				forwardCount = TraceWithReturn(
					fmt.Sprintf("[cr]forward %s %s<-%s s(%s)", self.clientTag, path.DestinationId, path.SourceId, path.StreamId),
					c,
				)
			} else {
				forwardCount = c()
			}
			if forwardCount == 0 {
				mismatch.dropped()
			}
		}
	}
}

func (self *Client) ResendQueueSize(destination TransferPath, intermediaryIds MultiHopId, companionContract bool, forceStream bool) (int, ByteCount, Id) {
	count, byteSize, sequenceId, _ := self.ResendQueueSizeAndMessageTypes(destination, intermediaryIds, companionContract, forceStream)
	return count, byteSize, sequenceId
}

func (self *Client) ResendQueueSizeAndMessageTypes(
	destination TransferPath,
	intermediaryIds MultiHopId,
	companionContract bool,
	forceStream bool,
) (
	int,
	ByteCount,
	Id,
	[]protocol.MessageType,
) {
	if self.sendBuffer == nil {
		return 0, 0, Id{}, nil
	} else {
		return self.sendBuffer.ResendQueueSizeAndMessageTypes(destination, intermediaryIds, companionContract, forceStream)
	}
}

func (self *Client) ReceiveQueueSize(source TransferPath, sequenceId Id) (int, ByteCount) {
	count, byteSize, _ := self.ReceiveQueueSizeAndMessageTypes(source, sequenceId)
	return count, byteSize
}

func (self *Client) ReceiveQueueSizeAndMessageTypes(source TransferPath, sequenceId Id) (int, ByteCount, []protocol.MessageType) {
	if self.receiveBuffer == nil {
		return 0, 0, nil
	} else {
		return self.receiveBuffer.ReceiveQueueSizeAndMessageTypes(source, sequenceId)
	}
}

func (self *Client) IsDone() bool {
	select {
	case <-self.ctx.Done():
		return true
	default:
		return false
	}
}

func (self *Client) Done() <-chan struct{} {
	return self.ctx.Done()
}

func (self *Client) Ctx() context.Context {
	return self.ctx
}

// this does not need to be called if `Cancel` is called
func (self *Client) Close() {
	self.cancel()

	self.sendBuffer.Close()
	self.receiveBuffer.Close()
	self.forwardBuffer.Close()
	if self.encryptionSessionManager != nil {
		self.encryptionSessionManager.Close()
	}

	// self.contractManagerUnsub()
	self.webRtcManagerUnsub()
	self.streamManagerUnsub()
}

func (self *Client) Cancel() {
	self.cancel()

	self.sendBuffer.Cancel()
	self.receiveBuffer.Cancel()
	self.forwardBuffer.Cancel()
}

// Flush shuts down all pending transfers, discarding queued items rather
// than delivering them. It also flushes the contract manager's queued
// contracts without resetting the used-contract tracking
// (ContractManager.Flush is called with resetUsedContractIds=false).
func (self *Client) Flush() {
	self.sendBuffer.Flush()
	self.receiveBuffer.Flush()
	self.forwardBuffer.Flush()

	self.contractManager.Flush(false)
}

type SendBufferSettings struct {
	CreateContractTimeout       time.Duration
	CreateContractRetryInterval time.Duration
	// The retry interval doubles from CreateContractRetryInterval up to this.
	// Nonpositive keeps it fixed.
	CreateContractRetryMaxInterval time.Duration
	// Each retry wait is drawn around its interval by this fraction, so
	// sequences refused together do not ask again together.
	CreateContractRetryJitter  float64
	contractRetryDrawForTest   func(int64) int64
	contractWaitStartedForTest func()

	// resend timeout is the initial time between successive send attempts. Does linear backoff
	MinResendInterval           time.Duration
	RttMinResendInterval        time.Duration
	MaxResendInterval           time.Duration
	UnreliableMaxResendInterval time.Duration
	// ResendBackoffScale float32

	RttScale         float32
	RttWindowSize    int
	RttWindowTimeout time.Duration

	// on ack timeout, no longer attempt to retransmit and notify of ack failure
	AckTimeout           time.Duration
	UnreliableAckTimeout time.Duration
	// RetainedAckTimeout bounds a sequence holding retained items (provider
	// TCP and prepared datagram returns). It is how long the destination may
	// acknowledge nothing, measured from the first write after its last
	// acknowledgement; any acknowledgement restarts it, so a slow live peer is
	// never cut off. When it runs out the sequence exits as an ordinary ACK
	// timeout does and fails every retained owner. Zero leaves retained items
	// bound only by their per-item backstop.
	RetainedAckTimeout time.Duration
	// IdleTimeout bounds every send sequence and is the default for
	// client-role lane zero to a peer (300 s). Class timeouts below
	// (ControlIdleTimeout, DataLaneIdleTimeout, ServerIdleTimeout) shorten
	// their class when positive and below IdleTimeout.
	IdleTimeout         time.Duration
	ControlIdleTimeout  time.Duration
	DataLaneIdleTimeout time.Duration
	ServerIdleTimeout   time.Duration

	SelectiveAckTimeout      time.Duration
	SelectiveAckGapThreshold int
	SelectiveAckGapBurstSize int
	AckTailProbeLimit        int

	// ReliableLaneProvenRecovery reads a reliable lane's silence as a lane
	// event rather than as one per item (FLIGHTGATEFIX 26.2). A reliable
	// carrier retransmits below Transfer, so an item unacknowledged while
	// later items on the same route are acknowledged was dropped at an
	// endpoint, and one unacknowledged while nothing later on that route is
	// acknowledged is queued or stalled, never lost. So gap recovery of a
	// reliable-carried hole counts only later acknowledgements from its own
	// route, with no time grace, and a hole that is its route's only
	// outstanding item is probed at the window minimum instead of waiting
	// for the head probe.
	//
	// Off by default. It changes retransmit selection, so it is landed
	// behind this flag to be measured before it is enabled anywhere. With it
	// off no per-route slot is ever assigned and both decision points keep
	// the merged rule exactly.
	ReliableLaneProvenRecovery bool

	UnreliableInitialFlightByteCount     ByteCount
	UnreliableMinimumFlightByteCount     ByteCount
	UnreliableMaximumFlightByteCount     ByteCount
	UnreliableInitialFlightMessageCount  int
	UnreliableMinimumFlightMessageCount  int
	UnreliableMaximumFlightMessageCount  int
	UnreliableSlowStartGrowthDivisor     int
	UnreliableFlightIncreaseByteCount    ByteCount
	UnreliableFlightIncreaseMessageCount int
	UnreliableFloorSingleFlight          bool

	beforeResendCapacityWaitForTest func(sendSequenceId)

	// SendSequenceLoopStartedForTest, when set, runs once just before a send
	// sequence's main loop enters its first iteration: a test that cancels a
	// bare sequence waits for it, so the cancel cannot land in the start-up
	// path and record the exit under another reason. Nil in production.
	SendSequenceLoopStartedForTest func()

	// SendSequenceExitRecorderForTest, when set, observes every send-sequence
	// exit at record time, with the sequence the record is for. Nil in
	// production.
	SendSequenceExitRecorderForTest func(seq *SendSequence, reason int)

	SequenceBufferSize int
	AckBufferSize      int

	MinMessageByteCount ByteCount

	WriteTimeout time.Duration

	ResendQueueMaxByteCount ByteCount
	ResendQueueMinByteCount ByteCount
	ResendQueueBudget       *TransferMemoryBudget
	// ResendQueueRetainedByteAccounting charges pooled roots and retained owners
	// with exact, shared lifetime admission. Floors and an empty sequence cannot
	// overdraw this budget. Off preserves the historical per-byte reserve path;
	// a parented ResendQueueBudget forces it on in NewSendSequence.
	ResendQueueRetainedByteAccounting bool

	// as this ->1, there is more risk that noack messages will get dropped due to out of sync contracts
	ContractFillFraction float32

	ProtocolVersion int

	// MaxResendCount caps the number of times a packet is retransmitted before
	// being dropped from the resend queue. 0 means unlimited (legacy behavior).
	MaxResendCount int

	// RetentionEventCallback is called when a retained item is acked or
	// backstop-dropped. The provider wires this to the persistent health
	// event log so retention telemetry survives restarts.
	RetentionEventCallback func(event string)
}

type sendSequenceId struct {
	Destination       TransferPath
	IntermediaryIds   MultiHopId
	CompanionContract bool
	ForceStream       bool
	// EncryptionRole separates the client-role send sequence (normal
	// application data, which restarts the handshake) from the server-role
	// send sequence (EncryptedControl carriers + server replies, which never
	// restart). Zero value is client.
	EncryptionRole sequenceTlsRole
	// EncryptionCompanion is the per-peer session identity companion, distinct
	// from `CompanionContract`: a server-role reply carrier echoes the
	// initiator's bit while riding EncryptionControlUseCompanion, so it must key
	// the sequence separately to keep each session's carrier distinct.
	EncryptionCompanion bool
}

type SendBuffer struct {
	ctx    context.Context
	client *Client
	log    Logger

	sendBufferSettings *SendBufferSettings

	beforeResendCapacityWaitForTest func(sendSequenceId)

	mutex                      sync.Mutex
	sendSequences              map[sendSequenceId]*SendSequence
	sendSequencesByDestination map[TransferPath]map[*SendSequence]bool
	sendSequenceDestinations   map[*SendSequence]map[TransferPath]bool

	// destination -> *destinationYield, see transfer_dest_yield.go
	yields             sync.Map
	nextYieldPruneNano atomic.Int64
}

func NewSendBuffer(ctx context.Context,
	client *Client,
	sendBufferSettings *SendBufferSettings) *SendBuffer {
	return &SendBuffer{
		ctx:                             ctx,
		client:                          client,
		log:                             client.log,
		sendBufferSettings:              sendBufferSettings,
		beforeResendCapacityWaitForTest: sendBufferSettings.beforeResendCapacityWaitForTest,
		sendSequences:                   map[sendSequenceId]*SendSequence{},
		sendSequencesByDestination:      map[TransferPath]map[*SendSequence]bool{},
		sendSequenceDestinations:        map[*SendSequence]map[TransferPath]bool{},
	}
}

// Pack enqueues `sendPack` for delivery on the send sequence keyed by its
// destination. On success the sequence takes ownership of the pack's frame
// message bytes (returned to the message pool once the pack is sent or the
// sequence shuts down); on failure the caller retains ownership.
func (self *SendBuffer) Pack(sendPack *SendPack, timeout time.Duration) (bool, error) {
	sendSequenceId := sendSequenceId{
		Destination:         sendPack.Destination,
		IntermediaryIds:     sendPack.IntermediaryIds,
		CompanionContract:   sendPack.TransferOptions.CompanionContract,
		ForceStream:         sendPack.TransferOptions.ForceStream,
		EncryptionRole:      sendPack.EncryptionRole,
		EncryptionCompanion: sendPack.EncryptionCompanion,
	}

	initSendSequence := func(skip *SendSequence) *SendSequence {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		sendSequence, ok := self.sendSequences[sendSequenceId]
		if ok {
			if skip == nil || skip != sendSequence {
				return sendSequence
			} else {
				sendSequence.Cancel()
				// delete(self.sendSequences, sendSequenceId)
			}
		}
		sendSequence = NewSendSequence(
			self.ctx,
			self.client,
			self,
			sendPack.Destination,
			sendPack.IntermediaryIds,
			sendPack.TransferOptions.CompanionContract,
			sendPack.TransferOptions.ForceStream,
			sendPack.EncryptionRole,
			sendPack.EncryptionCompanion,
			self.sendBufferSettings,
		)
		if sendSequence.session == nil && sendSequence.ctx.Err() != nil {
			sendSequence.resendQueue.Clear()
			return nil
		}
		self.sendSequences[sendSequenceId] = sendSequence
		// note we do not associate destination here
		// the sequence will call `AssociateDestination` before it writes
		go HandleError(func() {
			defer func() {
				self.mutex.Lock()
				defer self.mutex.Unlock()
				sendSequence.Close()
				// clean up
				if sendSequence == self.sendSequences[sendSequenceId] {
					delete(self.sendSequences, sendSequenceId)
				}
				if destinations, ok := self.sendSequenceDestinations[sendSequence]; ok {
					for destination, _ := range destinations {
						if sendSequences, ok := self.sendSequencesByDestination[destination]; ok {
							delete(sendSequences, sendSequence)
							if len(sendSequences) == 0 {
								delete(self.sendSequencesByDestination, destination)
							}
						}
					}
					delete(self.sendSequenceDestinations, sendSequence)
				}
			}()
			sendSequence.Run()
		})
		return sendSequence
	}

	var sendSequence *SendSequence
	var success bool
	var err error
	for i := 0; i < 2; i += 1 {
		select {
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		default:
		}
		sendSequence = initSendSequence(sendSequence)
		if sendSequence == nil {
			return false, errors.New("Done.")
		}
		if success, err = sendSequence.Pack(sendPack, timeout); err == nil {
			return success, nil
		}
		if errors.Is(err, ErrEncryptionRequiredNotEstablished) {
			// Not a sequence problem: the Required entry gate refused the
			// send. Retrying on a recreated sequence would wait the same
			// budget again against the same unestablished session.
			return false, err
		}
		// sequence closed
	}
	return success, err
}

// SendEncryptedControl enqueues an `EncryptedControl` to `destination` as a
// regular Pack Frame (`MessageType = TransferEncryptedControl`); routing,
// retransmit, and in-order delivery reuse the sequence machinery, and the
// destination's ReceiveSequence intercepts these frames into the per-peer
// session.
//
// `ctx` gates whether the spawned goroutine may enqueue (it bails if done). The
// pack uses the SendBuffer's ctx — the session ctx must not propagate into
// `SendPack.Ctx`, since SendBuffer.Pack treats a canceled `SendPack.Ctx` as a
// sequence problem and cancels the SendSequence.
func (self *SendBuffer) SendEncryptedControl(ctx context.Context, peerId Id, role sequenceTlsRole, ec *protocol.EncryptedControl, encryptionCompanion bool, contractCompanion bool) bool {
	select {
	case <-ctx.Done():
		return false
	default:
	}
	ecBytes, err := ProtoMarshal(ec)
	if err != nil {
		return false
	}
	frame := &protocol.Frame{
		MessageType:  protocol.MessageType_TransferEncryptedControl,
		MessageBytes: ecBytes,
	}
	// Mirror the client's default TransferOptions — especially
	// `ForceStream` — so the SendSequence chosen by `SendBuffer.Pack`
	// matches the one the application's `Client.Send` chooses for this
	// destination.
	//
	// The carrier rides one send sequence per (peer, companion, role).
	// `contractCompanion` (the session's carrierCompanion) is which contract it
	// rides; `encryptionCompanion` (the session identity bit) keys the
	// sequence/session. They differ only for a server reply, where the identity
	// is the initiator's echoed bit but the contract is
	// EncryptionControlUseCompanion. Symmetric config: both false.
	opts := self.client.settings.DefaultTransferOpts
	opts.Ack = true
	opts.CompanionContract = contractCompanion
	// V(2) diagnostic: in symmetric mode no encryption-control carrier should
	// be a companion. Log the decision so a companion carrier (whose Stream-mode
	// contract the platform rejects → handshake stalls) can be caught.
	self.log.V(2).Infof(
		"[sb][enc-ctrl]%s peer=%s role=%v companion=%t contract-companion=%t\n",
		self.client.ClientTag(), peerId, role, encryptionCompanion, contractCompanion,
	)
	sendPack := &SendPack{
		TransferOptions:  opts,
		Frame:            frame,
		Destination:      DestinationId(peerId),
		AckCallback:      func(error) {},
		MessageByteCount: ByteCount(len(ecBytes)),
		Ctx:              self.ctx,
		// Pin to plaintext on every (re)send. These frames bootstrap the
		// per-peer cipher; sending them wrapped would deadlock the
		// handshake whenever the local cipher becomes available before
		// the peer's side completes its half. See writeMaybeWrappedBytes.
		ForceUnwrapped: true,
		// Carry EncryptedControl on the send sequence of the originating
		// session's role (client-session handshake bytes on the (peer,client)
		// sequence, server-session bytes on the (peer,server) one). For the
		// client role this is the same sequence the application data uses, so
		// the ClientHello produced by that sequence's own restart rides it
		// without spawning a second sequence (no recursion); the restart is a
		// no-op while a handshake is already in flight. The EncryptedControl's
		// `session_role` + `companion` tell the receiver which complement
		// session to route each frame to.
		EncryptionRole:      role,
		EncryptionCompanion: encryptionCompanion,
	}
	for {
		if success, _ := self.Pack(sendPack, self.client.settings.BufferTimeout); success {
			// Pack accepted the frame: the send sequence now owns
			// MessageBytes and returns it to the pool after transmission.
			return true
		}
		select {
		case <-ctx.Done():
			// Pack never accepted the frame, so ownership of ecBytes stayed
			// with this caller; return it to the pool instead of leaking one
			// buffer per teardown race. (MessagePoolReturn no-ops safely if
			// MarshalAppend reallocated and ecBytes is not a pooled buffer.)
			MessagePoolReturn(ecBytes)
			return false
		case <-self.ctx.Done():
			MessagePoolReturn(ecBytes)
			return false
		default:
		}
	}
}

func (self *SendBuffer) Ack(destination TransferPath, ack *protocol.Ack, timeout time.Duration) bool {
	sendSequences := func() []*SendSequence {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if sendSequences, ok := self.sendSequencesByDestination[destination]; ok {
			return maps.Keys(sendSequences)
		} else {
			return []*SendSequence{}
		}
	}

	anyFound := false
	anySuccess := false
	for _, seq := range sendSequences() {
		anyFound = true
		if success, err := seq.Ack(ack, timeout); success && err == nil {
			anySuccess = true
			break
		}
	}
	if !anyFound {
		self.log.V(1).Infof("[sb]ack miss sequence does not exist %s\n", destination)
	}
	return anySuccess
}

func (self *SendBuffer) ResendQueueSizeAndMessageTypes(destination TransferPath, intermediaryIds MultiHopId, companionContract bool, forceStream bool) (int, ByteCount, Id, []protocol.MessageType) {
	sendSequence := func() *SendSequence {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		return self.sendSequences[sendSequenceId{
			Destination:       destination,
			IntermediaryIds:   intermediaryIds,
			CompanionContract: companionContract,
			ForceStream:       forceStream,
		}]
	}

	if seq := sendSequence(); seq != nil {
		return seq.ResendQueueSizeAndMessageTypes()
	}
	return 0, 0, Id{}, nil
}

// called before a send sequence writes a transfer frame with a stream id,
// once per destination
func (self *SendBuffer) AssociateDestination(sendSequence *SendSequence, destination TransferPath) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	sendSequences, ok := self.sendSequencesByDestination[destination]
	if !ok {
		sendSequences = map[*SendSequence]bool{}
		self.sendSequencesByDestination[destination] = sendSequences
	}
	sendSequences[sendSequence] = true

	destinations, ok := self.sendSequenceDestinations[sendSequence]
	if !ok {
		destinations = map[TransferPath]bool{}
		self.sendSequenceDestinations[sendSequence] = destinations
	}
	destinations[destination] = true
}

func (self *SendBuffer) Close() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	// cancel all open sequences
	// the control of the sequence will close it
	for _, sendSequence := range self.sendSequences {
		sendSequence.Cancel()
	}
}

func (self *SendBuffer) Cancel() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	// cancel all open sequences
	for _, sendSequence := range self.sendSequences {
		sendSequence.Cancel()
	}
}

func (self *SendBuffer) Flush() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	// cancel all open sequences
	for _, sendSequence := range self.sendSequences {
		// if !sendSequenceId.Destination.IsControlDestination() {
		sendSequence.Cancel()
		// }
	}
}

type SendSequence struct {
	ctx    context.Context
	cancel context.CancelFunc

	client     *Client
	sendBuffer *SendBuffer
	log        Logger

	destination       TransferPath
	intermediaryIds   MultiHopId
	companionContract bool
	forceStream       bool
	// encryptionRole is the per-peer session role this send sequence uses:
	// client for normal application data (the default), server for
	// EncryptedControl carriers and server-session replies.
	encryptionRole sequenceTlsRole
	// encryptionCompanion is the per-peer session identity companion this
	// sequence uses (distinct from `companionContract`). Keys the acquired
	// session and is stamped on every pack as the `session_companion` wire hint.
	encryptionCompanion bool
	sequenceId          Id

	sendBufferSettings *SendBufferSettings

	// the head contract. this contract is also in `openSendContracts`
	sendContract      *sequenceContract
	sendContractAcked bool
	// contracts are closed when the data are acked
	// these contracts are waiting for acks to close
	openSendContracts map[Id]*sequenceContract

	packMutex sync.RWMutex
	packs     chan *SendPack
	ackMutex  sync.Mutex
	acks      chan *protocol.Ack

	resendQueue        *resendQueue
	sendItems          []*sendItem
	nextSequenceNumber uint64

	// retainedByteCount is the aggregate bytes of currently-queued retained
	// items (those with retainAfterAckTimeout). Bounded to a fraction of
	// ResendQueueMaxByteCount at admission so retained bytes from one dead
	// flow cannot consume the whole send window and stall unrelated traffic
	// on this sequence (R-5).
	retainedByteCount ByteCount
	// nextRetainScan is the earliest time a retained item can be expired
	nextRetainScan time.Time
	// retainedSilenceStart is the first write since the destination last
	// acknowledged anything, zero while nothing written is unanswered. Owned
	// by the send worker; RetainedAckTimeout runs from here.
	retainedSilenceStart time.Time

	idleCondition *IdleCondition

	rttWindow *RttWindow

	sendWindow sendWindowState

	contractMultiRouteWriter            MultiRouteWriter
	contractMultiRouteWriterDestination TransferPath

	contractSeqIndex uint64

	// session is the per-peer TLS session shared by every local SendSequence
	// and ReceiveSequence to the same peer/stream. Acquired from the
	// `EncryptionSessionManager` at construction; released when the sequence
	// terminates. Nil when encryption is disabled on this client.
	session *peerEncryptionSession

	flightController           *sendFlightController
	selectiveGapRecoveryActive bool

	// laneAcks is the per-carrier-route acknowledgement table. It is written
	// only through observeLaneSend and laneSlotFor, and both return before
	// touching it unless ReliableLaneProvenRecovery is on, so a default
	// construction never assigns a slot and never counts an acknowledgement
	// by route.
	laneAcks [laneAckSlotCount]laneAckSlot
}

func (self *SendSequence) id() sendSequenceId {
	return sendSequenceId{
		Destination:         self.destination,
		IntermediaryIds:     self.intermediaryIds,
		CompanionContract:   self.companionContract,
		ForceStream:         self.forceStream,
		EncryptionRole:      self.encryptionRole,
		EncryptionCompanion: self.encryptionCompanion,
	}
}

func (self *SendSequence) transferFlightPolicy() transferFlightPolicySnapshot {
	if self.contractMultiRouteWriter != nil {
		if provider, ok := self.contractMultiRouteWriter.(transferFlightPolicyProvider); ok {
			return provider.transferFlightPolicy()
		}
	}
	if self.client != nil && self.client.RouteManager() != nil {
		writer := self.openContractMultiRouteWriter()
		if provider, ok := writer.(transferFlightPolicyProvider); ok {
			return provider.transferFlightPolicy()
		}
	}
	return transferFlightPolicySnapshot{}
}

func (self *SendSequence) unreliableFlightGates(policies ...transferFlightPolicySnapshot) bool {
	if self.flightController == nil || !self.flightController.limited {
		return false
	}
	var policy transferFlightPolicySnapshot
	if len(policies) > 0 {
		policy = policies[0]
	} else {
		policy = self.transferFlightPolicy()
	}
	return self.flightController.limited && !policy.reliableRouteAvailable
}

func (self *SendSequence) reliableOnlyWrite(policies ...transferFlightPolicySnapshot) bool {
	if self.flightController == nil || !self.flightController.limited {
		return false
	}
	var policy transferFlightPolicySnapshot
	if len(policies) > 0 {
		policy = policies[0]
	} else {
		policy = self.transferFlightPolicy()
	}
	if !policy.reliableRouteAvailable {
		return false
	}
	if !self.flightController.canSend() {
		return true
	}
	return self.sendBufferSettings.UnreliableFloorSingleFlight &&
		self.flightController.atFloor() &&
		0 < self.flightController.messageCount
}

// When a sequence holding retained items must stop rewriting them. Only a
// sequence with retained items qualifies; every other sequence is already
// bounded by its items' ordinary ACK timeouts.
func (self *SendSequence) retainedSilenceDeadline() (time.Time, bool) {
	timeout := self.sendBufferSettings.RetainedAckTimeout
	if timeout <= 0 || self.retainedSilenceStart.IsZero() || self.retainedByteCount <= 0 {
		return time.Time{}, false
	}
	return self.retainedSilenceStart.Add(timeout), true
}

// restartRetainedSilence runs once an acknowledgement has been applied. The
// acknowledgement proves the destination live, so the silence window restarts
// from now while retained bytes are still unanswered; with none left there is
// nothing to bound and the clock is cleared. Restarting at the acknowledgement,
// and not at the next carrier write, keeps the bound from stretching to a parked
// resend's wait when some retained items are acknowledged and others are not.
func (self *SendSequence) restartRetainedSilence() {
	if 0 < self.retainedByteCount {
		self.retainedSilenceStart = time.Now()
	} else {
		self.retainedSilenceStart = time.Time{}
	}
}

// A destination that has acknowledged nothing written to it for
// RetainedAckTimeout is unreachable for this sequence. Retention promises to
// keep socket-owned bytes through slow and lossy delivery, not to rewrite them
// forever: a retired window, a removed probe client or a lease the platform
// refuses would otherwise keep the whole retained window on the wire every
// MaxResendInterval. The ordinary exit then fails every retained owner.
func (self *SendSequence) retainedDestinationSilent(now time.Time) bool {
	if self.resendQueue.IsEmpty() {
		// nothing written is unanswered, so no earlier silence carries over
		self.retainedSilenceStart = time.Time{}
		return false
	}
	deadline, ok := self.retainedSilenceDeadline()
	if !ok || now.Before(deadline) {
		return false
	}
	if v := self.log.V(1); v.Enabled() {
		v.Infof("[s]%s->%s...%s s(%s) exit retained silence (%s)\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId, self.sendBufferSettings.RetainedAckTimeout)
	}
	if self.sendBufferSettings.RetentionEventCallback != nil {
		self.sendBufferSettings.RetentionEventCallback(fmt.Sprintf(
			"retain_silence timeout=%s retained_bytes=%d", self.sendBufferSettings.RetainedAckTimeout, self.retainedByteCount))
	}
	return true
}

func (self *SendSequence) observeCarrierWrite(
	item *sendItem,
	disposition transferWriteDisposition,
) {
	if item == nil {
		return
	}
	// a written item awaits an answer; silence runs until any acknowledgement
	if self.retainedSilenceStart.IsZero() {
		self.retainedSilenceStart = time.Now()
	}
	if item.carrierRoute != nil && item.carrierRoute != disposition.route {
		// A changed-carrier item no longer speaks for the lane it left: the
		// copy that is acknowledged first decides it, so neither route's
		// silence is evidence about it.
		item.carrierChanged = true
	}
	item.carrierRoute = disposition.route
	self.observeLaneSend(item)
	if !disposition.unreliable {
		if disposition.reliable && !item.unreliableCarrierObserved {
			item.reliableCarrierObserved = true
			item.reliableRoute = disposition.route
			item.hybridReliableCarrierObserved = disposition.hybridReliable
		} else {
			item.reliableCarrierObserved = false
			item.reliableRoute = nil
			item.hybridReliableCarrierObserved = false
		}
		return
	}
	item.reliableCarrierObserved = false
	item.reliableRoute = nil
	item.hybridReliableCarrierObserved = false
	item.unreliableCarrierObserved = true
	if self.sendBufferSettings != nil && 0 < self.sendBufferSettings.UnreliableAckTimeout {
		item.ackTimeout = max(item.ackTimeout, self.sendBufferSettings.UnreliableAckTimeout)
	}
	self.trackUnreliableFlight(item)
}

func (self *SendSequence) trackUnreliableFlight(item *sendItem) {
	if item == nil || item.unreliableFlightTracked || self.flightController == nil {
		return
	}
	item.unreliableFlightTracked = true
	item.unreliableFlowReserve = self.flightController.sendForKey(
		item.MessageByteCount(),
		item.schedulingKey,
	)
	if self.client != nil {
		self.client.observeUnreliableFlight(self.flightController)
	}
}

func (self *SendSequence) releaseUnreliableFlight(item *sendItem) {
	if item == nil || !item.unreliableFlightTracked || self.flightController == nil {
		return
	}
	item.unreliableFlightTracked = false
	self.flightController.acknowledgeForKey(
		item.MessageByteCount(),
		item.schedulingKey,
		item.unreliableFlowReserve,
	)
	item.unreliableFlowReserve = false
	if self.client != nil {
		self.client.observeUnreliableFlight(self.flightController)
	}
}

func (self *SendSequence) observeAckRtt(item *sendItem, tag any) {
	if item == nil || item.unreliableCarrierObserved {
		return
	}
	switch t := tag.(type) {
	case sequenceTag:
		if t.set {
			self.rttWindow.CloseSendTime(t.sendTime)
		}
	case *protocol.Tag:
		if t != nil {
			self.rttWindow.CloseSendTime(t.SendTime)
		}
	}
}

func (self *SendSequence) observeUnreliableResendTimeout(
	item *sendItem,
	policy transferFlightPolicySnapshot,
) bool {
	if self.client != nil {
		self.client.unreliableFlightTimeoutCount.Add(1)
	}
	if self.flightController.reduceForLoss() && self.client != nil {
		self.client.unreliableFlightReductionCount.Add(1)
	}
	if !policy.reliableRouteAvailable {
		if self.client != nil {
			self.client.observeUnreliableFlight(self.flightController)
		}
		return false
	}
	self.forgetUnreliableFlight(item)
	return true
}

// forgetUnreliableFlight drops a timed-out item from the unreliable flight
// so the reliable lane can carry its resend; unlike releaseUnreliableFlight
// it credits no delivery, so the window that reduceForLoss just halved
// does not grow back on the same timeout.
func (self *SendSequence) forgetUnreliableFlight(item *sendItem) {
	if item == nil || !item.unreliableFlightTracked || self.flightController == nil {
		return
	}
	item.unreliableFlightTracked = false
	self.flightController.forget(
		item.MessageByteCount(),
		item.schedulingKey,
		item.unreliableFlowReserve,
	)
	item.unreliableFlowReserve = false
	if self.client != nil {
		self.client.observeUnreliableFlight(self.flightController)
	}
}

// laneAckSlotCount bounds the per-route acknowledgement table. A route
// snapshot publishes a handful of carriers, and a linear scan of eight is
// cheaper than any map and allocates nothing (FLIGHTGATEFIX 26.2).
const laneAckSlotCount = 8

// laneAckSlot is one carrier route's place in the table. A lane has exactly
// one item that is both the oldest outstanding on it and the newest it
// carried, and that item is the only one a silent lane probes
// (FLIGHTGATEFIX 29.3).
type laneAckSlot struct {
	route Route
	// highestSentSequenceNumber is the newest item this route has carried.
	highestSentSequenceNumber uint64
	set                       bool
}

// laneCountingActive reports whether per-route acknowledgement counting is
// on. It is the single gate in front of the lane table: laneSlotFor,
// observeLaneSend and laneHighestSent each return early when it is false, so
// with the setting off no slot is assigned, no route is compared and no
// count is kept. Both callers in scheduleSelectiveAckRecovery are also
// guarded by laneRuleActive, which reads the same setting.
func (self *SendSequence) laneCountingActive() bool {
	return self.sendBufferSettings != nil &&
		self.sendBufferSettings.ReliableLaneProvenRecovery
}

// laneSlotFor finds or assigns this route's slot, or -1 when the table is
// off or full. A snapshot with more than laneAckSlotCount carriers reaches
// the full case; the rule then falls back to counting every later
// acknowledgement, which is the merged behaviour.
func (self *SendSequence) laneSlotFor(route Route) int {
	if !self.laneCountingActive() || route == nil {
		return -1
	}
	free := -1
	for index := range self.laneAcks {
		slot := &self.laneAcks[index]
		if !slot.set {
			if free < 0 {
				free = index
			}
			continue
		}
		if slot.route == route {
			return index
		}
	}
	if 0 <= free {
		self.laneAcks[free] = laneAckSlot{route: route, set: true}
		return free
	}
	return -1
}

// observeLaneSend records that this route has now carried up to at least
// this sequence number, which with the oldest-outstanding test identifies a
// lane's one tail (FLIGHTGATEFIX 29.3).
func (self *SendSequence) observeLaneSend(item *sendItem) {
	if item == nil || item.carrierRoute == nil {
		return
	}
	if slot := self.laneSlotFor(item.carrierRoute); 0 <= slot {
		if self.laneAcks[slot].highestSentSequenceNumber < item.sequenceNumber {
			self.laneAcks[slot].highestSentSequenceNumber = item.sequenceNumber
		}
	}
}

// laneHighestSent reports the newest sequence number this route carried.
func (self *SendSequence) laneHighestSent(route Route) (uint64, bool) {
	if !self.laneCountingActive() || route == nil {
		return 0, false
	}
	for index := range self.laneAcks {
		slot := &self.laneAcks[index]
		if slot.set && slot.route == route {
			return slot.highestSentSequenceNumber, true
		}
	}
	return 0, false
}

// laneOldestOutstanding reports the oldest item still awaiting
// acknowledgement on this route, which is the only item a silent lane
// probes. An item that has changed carrier is excluded: it is acknowledged
// by whichever copy arrives, so it no longer speaks for the lane it left.
func (self *SendSequence) laneOldestOutstanding(route Route) *sendItem {
	if route == nil {
		return nil
	}
	for _, item := range self.sendItems {
		if item == nil || item.selectiveAcked || item.carrierChanged {
			continue
		}
		if item.carrierRoute == route {
			return item
		}
	}
	return nil
}

// laneLoneTail reports whether this item is the only thing outstanding on
// its route: the oldest outstanding on it and the newest it carried. A lane
// has exactly one such item, so a probe conditioned on it cannot storm
// however deep the window (FLIGHTGATEFIX 29.3).
func (self *SendSequence) laneLoneTail(item *sendItem) bool {
	if !self.laneProvenRecovery(item) {
		return false
	}
	if highest, ok := self.laneHighestSent(item.carrierRoute); !ok ||
		highest != item.sequenceNumber {
		return false
	}
	return self.laneOldestOutstanding(item.carrierRoute) == item
}

// laneProvenRecovery reports whether this sequence reads a reliable lane's
// silence by lane. A hole the direct lane carried keeps the merged rule
// either way, since that lane does not retransmit below Transfer.
func (self *SendSequence) laneProvenRecovery(item *sendItem) bool {
	return self.sendBufferSettings != nil &&
		self.sendBufferSettings.ReliableLaneProvenRecovery &&
		item != nil && item.carrierRoute != nil && !item.carrierChanged &&
		item.reliableCarrierObserved && !item.unreliableFlightTracked
}

func (self *SendSequence) scheduleSelectiveAckRecovery(currentTime time.Time) bool {
	reschedule := func(item *sendItem, resendTime time.Time, recoveryKind sendRecoveryKind) {
		removed := self.resendQueue.RemoveByMessageId(item.messageId)
		if removed != item {
			panic(errors.New("Missing selective recovery item"))
		}
		item.resendTime = resendTime
		item.recoveryKind = recoveryKind
		self.resendQueue.Add(item)
	}

	selectiveAckCount := 0
	// 26.2: acknowledgements counted per carrier route, so a hole the
	// reliable lane carried is proven only by later acknowledgements from
	// its own route. A reliable carrier retransmits below Transfer, so an
	// acknowledgement that overtook this hole on another lane says nothing
	// about it. laneSlotFor assigns nothing while the setting is off, so
	// this loop is the merged count in that case.
	laneAckCounts := [laneAckSlotCount]int{}
	laneRuleActive := self.sendBufferSettings != nil &&
		self.sendBufferSettings.ReliableLaneProvenRecovery
	for _, item := range self.sendItems {
		if item != nil && item.selectiveAcked {
			selectiveAckCount += 1
			if laneRuleActive && !item.carrierChanged {
				if slot := self.laneSlotFor(item.carrierRoute); 0 <= slot {
					laneAckCounts[slot] += 1
				}
			}
		}
	}

	var firstItem *sendItem
	var gapItem *sendItem
	threshold := self.sendBufferSettings.SelectiveAckGapThreshold
	burstSize := self.sendBufferSettings.SelectiveAckGapBurstSize
	gapRecoveryCount := 0
	unreliableGapRecovery := false
	remainingSelectiveAckCount := selectiveAckCount
	for _, item := range self.sendItems {
		if item == nil {
			continue
		}
		if firstItem == nil {
			firstItem = item
		}
		if item.selectiveAcked {
			remainingSelectiveAckCount -= 1
			if laneRuleActive && !item.carrierChanged {
				if slot := self.laneSlotFor(item.carrierRoute); 0 <= slot {
					laneAckCounts[slot] -= 1
				}
			}
			continue
		}
		if gapItem == nil {
			gapItem = item
		}
		lateNotLost := self.flightController != nil && self.flightController.limited &&
			item.reliableCarrierObserved && !item.unreliableFlightTracked &&
			currentTime.Before(item.sendTime.Add(self.rttWindow.ScaledRtt()))
		// 26.2: a hole the reliable lane carried is proven by later
		// acknowledgements from its own route and by nothing else, and needs
		// no time grace, because the lane's own acknowledgements say whether
		// it was dropped at an endpoint or is merely queued behind.
		provingAckCount := remainingSelectiveAckCount
		laneLoneTail := false
		if laneRuleActive && self.laneProvenRecovery(item) {
			lateNotLost = false
			provingAckCount = 0
			if slot := self.laneSlotFor(item.carrierRoute); 0 <= slot {
				provingAckCount = laneAckCounts[slot]
			}
			// 29.3: the information to tell a dropped tail from a stalled
			// one exists at neither end, but the response does not need it,
			// because a lane has exactly one tail. A hole that is its route's
			// only outstanding item, with the threshold's worth of later
			// acknowledgements from any lane, is probed at the window minimum
			// rather than waiting for the head probe: the probe heals through
			// the direct lane when it has room, and costs one duplicate when
			// it does not.
			laneLoneTail = provingAckCount < threshold &&
				threshold <= remainingSelectiveAckCount &&
				self.laneLoneTail(item)
		}
		if laneLoneTail && item.ackTailProbeCount < self.sendBufferSettings.AckTailProbeLimit {
			probeTime := item.sendTime.Add(self.rttWindow.probeRtt(currentTime))
			if probeTime.Before(currentTime) {
				probeTime = currentTime
			}
			if probeTime.Before(item.resendTime) {
				item.ackTailProbeCount += 1
				self.selectiveGapRecoveryActive = true
				reschedule(item, probeTime, sendRecoveryAckTailProbe)
			}
			continue
		}
		if 0 < threshold && gapRecoveryCount < burstSize && !lateNotLost &&
			!item.selectiveGapRecovered &&
			(item.ackTailProbeCount == 0 || item.recoveryKind != sendRecoveryNone) &&
			threshold <= provingAckCount {
			item.selectiveGapRecovered = true
			self.selectiveGapRecoveryActive = true
			reschedule(item, currentTime, sendRecoverySelectiveGap)
			gapRecoveryCount += 1
			unreliableGapRecovery = unreliableGapRecovery || item.unreliableFlightTracked
		}
	}
	if 0 < gapRecoveryCount {
		return unreliableGapRecovery
	}

	if firstItem == nil || !firstItem.selectiveAcked {
		if !self.selectiveGapRecoveryActive || gapItem == nil ||
			self.sendBufferSettings.AckTailProbeLimit <= gapItem.ackTailProbeCount {
			return false
		}
		probeTime := currentTime.Add(self.rttWindow.probeRtt(currentTime))
		if probeTime.Before(gapItem.resendTime) {
			gapItem.ackTailProbeCount += 1
			reschedule(gapItem, probeTime, sendRecoveryAckTailProbe)
		}
		return false
	}
	probeTime := firstItem.sendTime.Add(self.rttWindow.probeRtt(currentTime))
	if probeTime.Before(currentTime) {
		probeTime = currentTime
	}
	if probeTime.Before(firstItem.resendTime) {
		reschedule(firstItem, probeTime, sendRecoveryCumulativeProbe)
	}
	return false
}

func NewSendSequence(
	ctx context.Context,
	client *Client,
	sendBuffer *SendBuffer,
	destination TransferPath,
	intermediaryIds MultiHopId,
	companionContract bool,
	forceStream bool,
	encryptionRole sequenceTlsRole,
	encryptionCompanion bool,
	sendBufferSettings *SendBufferSettings) *SendSequence {
	cancelCtx, cancel := context.WithCancel(ctx)
	if sendBufferSettings.ResendQueueBudget != nil &&
		sendBufferSettings.ResendQueueBudget.Parent() != nil &&
		!sendBufferSettings.ResendQueueRetainedByteAccounting {
		// A composed budget cannot use check-then-Reserve or an uncharged
		// per-flow floor. Make parentage sufficient to select exact ownership
		// even if a future settings copier forgets the optional policy flag.
		copy := *sendBufferSettings
		copy.ResendQueueRetainedByteAccounting = true
		sendBufferSettings = &copy
	}

	rttWindow := NewRttWindow(
		client.log,
		sendBufferSettings.RttWindowSize,
		sendBufferSettings.RttWindowTimeout,
		sendBufferSettings.RttScale,
		sendBufferSettings.MinResendInterval,
		sendBufferSettings.RttMinResendInterval,
		sendBufferSettings.MaxResendInterval,
	)

	seq := &SendSequence{
		ctx:                 cancelCtx,
		cancel:              cancel,
		client:              client,
		sendBuffer:          sendBuffer,
		log:                 client.log,
		destination:         destination,
		intermediaryIds:     intermediaryIds,
		companionContract:   companionContract,
		forceStream:         forceStream,
		encryptionRole:      encryptionRole,
		encryptionCompanion: encryptionCompanion,
		sequenceId:          NewId(),
		sendBufferSettings:  sendBufferSettings,
		sendContract:        nil,
		sendContractAcked:   false,
		openSendContracts:   map[Id]*sequenceContract{},
		packs:               make(chan *SendPack, sendBufferSettings.SequenceBufferSize),
		acks:                make(chan *protocol.Ack, sendBufferSettings.AckBufferSize),
		resendQueue:         newResendQueue(sendBufferSettings.ResendQueueBudget, sendBufferSettings.ResendQueueMinByteCount),
		sendItems:           []*sendItem{},
		nextSequenceNumber:  0,
		idleCondition:       NewIdleCondition(),
		rttWindow:           rttWindow,
		flightController:    newSendFlightController(sendBufferSettings),
		contractSeqIndex:    0,
	}
	if sendBufferSettings.ResendQueueRetainedByteAccounting {
		seq.resendQueue.setLifetimeBudget()
	}
	// Never encrypt control-plane traffic. A SendSequence's data source is
	// always this client (sourceId == client.ClientId()) and its destination
	// is destination.DestinationId; when `SendNoSession` holds for either
	// endpoint, no session is acquired and traffic flows in plaintext.
	if client != nil && client.encryptionSessionManager != nil &&
		!client.encryptionSessionManager.SendNoSession(destination.DestinationId) {
		// Acquire the (peer, encryptionRole) session. A client-role send
		// sequence restarts the handshake (recovery: every new client send
		// re-initiates, rebuilding a peer's lost responder session); a
		// server-role send sequence (EncryptedControl carrier / server
		// reply) never restarts.
		seq.session = client.encryptionSessionManager.AcquireForSend(destination.DestinationId, encryptionRole, encryptionCompanion)
		if seq.session == nil && client.encryptionSessionManager.settings.Mode != EncryptionModeOff {
			seq.cancel()
		}
	}
	return seq
}

func (self *SendSequence) ResendQueueSizeAndMessageTypes() (int, ByteCount, Id, []protocol.MessageType) {
	unpackMessageTypes := func(item *sendItem) any {
		var messageTypes []protocol.MessageType
		var transferFrame protocol.TransferFrame
		err := proto.Unmarshal(item.transferFrameBytes, &transferFrame)
		if err == nil && transferFrame.Pack != nil {
			for _, frame := range transferFrame.Pack.Frames {
				messageTypes = append(messageTypes, frame.MessageType)
			}
		}
		return messageTypes
	}
	count, byteSize, summary := self.resendQueue.QueueSizeAndSummary(unpackMessageTypes)
	var messageTypes []protocol.MessageType
	for _, summaryMessageTypes := range summary {
		messageTypes = append(messageTypes, summaryMessageTypes.([]protocol.MessageType)...)
	}
	return count, byteSize, self.sequenceId, messageTypes
}

// Pack enqueues `sendPack` on the sequence's pack queue for its run loop to
// send, waiting up to `timeout` for room in the queue. On acceptance the
// sequence takes ownership of the pack's frame message bytes, returning them
// to the message pool once they are sent or the sequence shuts down.
// success, error
func (self *SendSequence) Pack(sendPack *SendPack, timeout time.Duration) (bool, error) {
	self.packMutex.RLock()
	defer self.packMutex.RUnlock()

	select {
	case <-sendPack.Ctx.Done():
		return false, errors.New("Done.")
	case <-self.ctx.Done():
		return false, errors.New("Done.")
	default:
	}

	if !self.idleCondition.UpdateOpen() {
		return false, errors.New("Done.")
	}
	defer self.idleCondition.UpdateClose()

	// Fail-closed entry gate (EncryptionModeRequired): an application pack does
	// not enter the sequence until the per-peer cipher is established. The gate
	// must run here — before a sequence number is assigned — because the
	// client-role handshake rides this same sequence
	// (`SendBuffer.SendEncryptedControl`): holding or dropping an
	// already-sequenced plaintext frame leaves a gap in the strictly-ordered
	// receive side, and the ClientHello queued behind the gap is never
	// delivered (the optimistic receive path deliberately skips initial
	// ClientHellos), deadlocking the very handshake that would clear the gate.
	// At entry, handshake controls (ForceUnwrapped) pass freely and claim the
	// first sequence numbers; application data waits within the caller's
	// timeout budget and is refused — unsent, never plaintext — if
	// establishment outlasts the budget. Holding the idle condition open while
	// waiting keeps the sequence (and the session it references) alive through
	// the establishment it is waiting on.
	//
	// Liveness invariant: the restartHandshake nudge below must run every poll
	// cycle — it is what delivers the handshake goroutine's Pack call before
	// the run loop's idle timer fires. The idle timer takes packMutex.Lock()
	// (writer-priority RWMutex), so a pending writer can momentarily block new
	// RLocks including the handshake's; that is bounded — the gate holds the
	// idle condition open so the sequence is never reaped mid-wait, and a
	// Close unblocks the parked send within one poll because Close cancels the
	// sequence ctx before taking the write lock. Server-role sequences never
	// carry application payload through this gate (only ForceUnwrapped
	// controls), so only the client role needs the restart nudge.
	if !sendPack.ForceUnwrapped && self.session != nil && self.session.RequireEncryption() {
		enterTime := time.Now()
		blockedNotified := false
		for self.session.Cipher() == nil {
			if timeout == 0 {
				// non-blocking contract: refuse rather than wait. The typed
				// error lets callers distinguish "encryption not established"
				// from transport backpressure (`false, nil`).
				self.session.NotifyRequiredSendBlocked(
					"application send refused: session not established",
				)
				return false, ErrEncryptionRequiredNotEstablished
			}
			if 0 < timeout && timeout <= time.Since(enterTime) {
				self.session.NotifyRequiredSendBlocked(fmt.Sprintf(
					"application send refused: session not established within %s",
					timeout,
				))
				return false, ErrEncryptionRequiredNotEstablished
			}
			// A wait that outlives the establishment bound is surfaced even
			// though the caller keeps waiting (e.g. an infinite-timeout Send):
			// past TlsTimeout the establishment attempts are failing and
			// retrying on cooldowns, which an operator watching logs should
			// see without waiting for the caller to give up.
			if tlsTimeout := self.session.TlsTimeoutSetting(); !blockedNotified &&
				0 < tlsTimeout && tlsTimeout <= time.Since(enterTime) {
				blockedNotified = true
				self.session.NotifyRequiredSendBlocked(fmt.Sprintf(
					"application send waiting past establishment bound %s",
					tlsTimeout,
				))
			}
			// A waiting send must also drive re-establishment: the parked Pack
			// holds the idle condition open, so the sequence never idles out
			// and `AcquireForSend` (the only other restart trigger) never runs
			// again. Without this nudge a failed first epoch would leave the
			// send parked forever with nothing retrying the handshake. The
			// restart is internally guarded — a no-op while an establishment
			// is in flight or the initial-retry cooldown holds — and only the
			// client role may initiate (the server role follows the peer's
			// ClientHello).
			if self.encryptionRole == sequenceTlsRoleClient {
				self.session.restartHandshake()
			}
			select {
			case <-sendPack.Ctx.Done():
				return false, errors.New("Done.")
			case <-self.ctx.Done():
				return false, errors.New("Done.")
			case <-time.After(self.session.RequiredCipherPollInterval()):
				// re-check the cipher; establishment is bounded by TlsTimeout
			}
		}
		if 0 < timeout {
			// spend the remaining budget on the enqueue; a fully consumed
			// budget degrades to the non-blocking fast path below
			timeout = max(time.Duration(0), timeout-time.Since(enterTime))
		}
	}

	if timeout < 0 {
		select {
		case <-sendPack.Ctx.Done():
			return false, errors.New("Done.")
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		case self.packs <- sendPack:
			return true, nil
		}
	} else if timeout == 0 {
		select {
		case <-sendPack.Ctx.Done():
			return false, errors.New("Done.")
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		case self.packs <- sendPack:
			return true, nil
		default:
			return false, nil
		}
	} else {
		select {
		case <-sendPack.Ctx.Done():
			return false, errors.New("Done.")
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		case self.packs <- sendPack:
			return true, nil
		case <-time.After(timeout):
			return false, nil
		}
	}
}

func (self *SendSequence) Ack(ack *protocol.Ack, timeout time.Duration) (bool, error) {
	self.ackMutex.Lock()
	defer self.ackMutex.Unlock()

	sequenceId, err := IdFromBytes(ack.SequenceId)
	if err != nil {
		return false, err
	}
	if self.sequenceId != sequenceId {
		// ack is for a different send sequence that no longer exists
		return false, nil
	}

	select {
	case <-self.ctx.Done():
		return false, errors.New("Done.")
	default:
	}

	if timeout < 0 {
		select {
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		case self.acks <- ack:
			return true, nil
		}
	} else if timeout == 0 {
		select {
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		case self.acks <- ack:
			return true, nil
		default:
			return false, nil
		}
	} else {
		select {
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		case self.acks <- ack:
			return true, nil
		case <-time.After(timeout):
			return false, nil
		}
	}
}

// resendBackoff computes the multiplicative resend timeout for an item that
// has been sent sendCount times. The first transmission (sendCount == 1) uses
// the plain scaled RTT; each repeated resend shifts it left by one more bit,
// capped at maxResendInterval so a large shift cannot overflow. Ported from
// upstream (urnetwork/connect): when acks are delayed (not lost) by queueing,
// a flat timeout re-sends the whole in-flight window every interval, and the
// duplicates feed the congestion that delayed the acks in the first place.
//
// The shift saturates at 16 rather than growing until the cap binds, so for a
// scaled RTT below roughly 122µs (maxResendInterval >> 16 at the 8s default)
// the interval plateaus BELOW maxResendInterval and stops growing, even though
// MaxResendCount == 0 permits unlimited retransmissions. That is upstream's
// behavior and is kept deliberately: this helper exists to align with upstream,
// and a saturating loop would fork the exact code the alignment is for. Real
// relay paths do not produce scaled RTTs that small, and the 8s cap was tuned
// against this shift design. If a transport ever does land in that range,
// changing it is an upstream conversation, not a local patch.
func resendBackoff(scaledRtt time.Duration, sendCount int, maxResendInterval time.Duration) time.Duration {
	if shift := uint(min(sendCount-1, 16)); 0 < shift {
		return min(scaledRtt<<shift, maxResendInterval)
	}
	return scaledRtt
}

func (self *SendBufferSettings) sequenceIdleTimeout(
	destination Id,
	encryptionRole sequenceTlsRole,
	logicalLane uint32,
) time.Duration {
	classIdleTimeout := time.Duration(0)
	switch {
	case destination == ControlId:
		classIdleTimeout = self.ControlIdleTimeout
	case logicalLane != 0:
		classIdleTimeout = self.DataLaneIdleTimeout
	case encryptionRole == sequenceTlsRoleServer:
		classIdleTimeout = self.ServerIdleTimeout
	}
	if 0 < classIdleTimeout && classIdleTimeout < self.IdleTimeout {
		return classIdleTimeout
	}
	return self.IdleTimeout
}

// dropExpiredRetained drops every retained item past its backstop deadline and
// sets the time of the next scan. A retained item added later has a deadline of
// at least its own send time plus ten ack timeouts, so no item can expire before
// the earlier of that and the earliest deadline queued now. Call it only from
// the run goroutine.
func (self *SendSequence) dropExpiredRetained(sendTime time.Time) {
	next := sendTime.Add(self.sendBufferSettings.AckTimeout * 10)
	// Snapshot first, mutate second: dropItem calls heap.Remove, which reorders
	// orderedItems and writes nil into the vacated slot.
	for _, retainedItem := range self.resendQueue.Snapshot() {
		if !retainedItem.retainAfterAckTimeout {
			continue
		}
		if sendTime.Before(retainedItem.backstopDeadline) {
			if retainedItem.backstopDeadline.Before(next) {
				next = retainedItem.backstopDeadline
			}
		} else {
			if v := self.log.V(1); v.Enabled() {
				v.Infof("[s]%s->%s...%s s(%s) retain backstop expired (scan), dropping retained item %x (sendCount=%d, lifetime=%s, overshoot=%s)\n",
					self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId, retainedItem.messageId, retainedItem.sendCount,
					sendTime.Sub(retainedItem.sendTime), sendTime.Sub(retainedItem.backstopDeadline))
			}
			if self.sendBufferSettings.RetentionEventCallback != nil {
				self.sendBufferSettings.RetentionEventCallback(fmt.Sprintf(
					"retain_drop lifetime=%s overshoot=%s msg=%x sendCount=%d",
					sendTime.Sub(retainedItem.sendTime), sendTime.Sub(retainedItem.backstopDeadline),
					retainedItem.messageId, retainedItem.sendCount))
			}
			self.dropItem(retainedItem, errors.New("Retain backstop expired."))
		}
	}
	self.nextRetainScan = next
}

func (self *SendSequence) Run() {
	defer self.sendWindow.release()
	// This fork has no logical data-lane subsystem, so lane zero is the only
	// client-role send sequence. Control and server-role sequences still take
	// their shorter class timeouts here; a logical-lane port passes its lane.
	idleTimeout := self.sendBufferSettings.sequenceIdleTimeout(
		self.destination.DestinationId,
		self.encryptionRole,
		0,
	)
	exitReason := sendExitClosed
	defer func() {
		if self.sendBufferSettings.SendSequenceExitRecorderForTest != nil {
			self.sendBufferSettings.SendSequenceExitRecorderForTest(self, exitReason)
		}
		recordSendSequenceExit(exitReason)
	}()
	defer func() {
		if r := recover(); r != nil {
			self.log.Errorf("[s]%s->%s...%s s(%s) abnormal exit =  %s\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId, r)
			panic(r)
		}
	}()
	ackWindow := newSequenceAckWindow()
	var ackDone chan struct{}
	defer func() {
		self.cancel()
		if ackDone != nil {
			<-ackDone
			self.drainAcceptedAcks(ackWindow)
			self.applyAckWindow(ackWindow)
		}

		// drain the buffer first: unack() below corrects openSendContracts'
		// unackedByteCount for undelivered items, and CloseContract must see
		// that correction — closing contracts before the drain would read
		// stale counts and lose the H1 billing fix (unack() runs too late to
		// matter).
		for _, item := range self.resendQueue.Clear() {
			if item.retainAfterAckTimeout {
				// R-H1: retained item dropped on sequence teardown — log
				// distinct from normal backstop expiry so telemetry can
				// measure how often this path fires vs backstop drops.
				if v := self.log.V(1); v.Enabled() {
					v.Infof("[s]%s->%s...%s s(%s) retain dropped on sequence exit (lifetime=%s, backstop_remaining=%s, msg=%x)\n",
						self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId,
						time.Since(item.sendTime), time.Until(item.backstopDeadline), item.messageId)
				}
				if self.sendBufferSettings.RetentionEventCallback != nil {
					self.sendBufferSettings.RetentionEventCallback(fmt.Sprintf(
						"retain_seq_exit lifetime=%s backstop_remaining=%s msg=%x sendCount=%d",
						time.Since(item.sendTime), time.Until(item.backstopDeadline),
						item.messageId, item.sendCount))
				}
			}
			if item.retainAfterAckTimeout {
				self.releaseRetained(item)
			}
			// Settle the contract without crediting ackedByteCount — these
			// bytes were never delivered (H1).
			if item.contractId != nil {
				if itemSendContract, ok := self.openSendContracts[*item.contractId]; ok {
					itemSendContract.unack(item.messageByteCount)
				}
			}
			safeAck(item.ackCallback, errors.New("Send sequence closed."))
			item.messagePoolReturn()
		}
		transferMoreCounters.retainedBytes.Add(-int64(self.retainedByteCount))
		self.retainedByteCount = 0

		// close contract — after the drain above so unack()'s correction to
		// unackedByteCount is reflected in what CloseContract reports.
		for _, sendContract := range self.openSendContracts {
			self.client.ContractManager().CloseContract(
				sendContract.contractId,
				sendContract.ackedByteCount,
				sendContract.unackedByteCount,
			)
			// flush queued contracts for already sent contracts
			// contractKey = ContractKey{
			// 	Destination:       sendContract.path.DestinationMask(),
			// 	IntermediaryIds:   self.intermediaryIds,
			// 	CompanionContract: self.companionContract,
			// 	ForceStream:       self.forceStream,
			// }
			// self.client.ContractManager().FlushContractQueue(contractKey, true)
		}

		// flush queued contracts (used ids were closed above). Keyed by
		// (EncryptionRole, EncryptionCompanion) so this exit-flush doesn't discard
		// a peer-paired sequence's pending contracts — the EC carrier and normal
		// data are separate sequences to the same destination.
		contractKey := ContractKey{
			Destination:         self.destination,
			IntermediaryIds:     self.intermediaryIds,
			CompanionContract:   self.companionContract,
			ForceStream:         self.forceStream,
			EncryptionRole:      self.encryptionRole,
			EncryptionCompanion: self.encryptionCompanion,
		}
		self.client.ContractManager().FlushContractQueue(contractKey, true)

		self.closeContractMultiRouteWriter()

		if self.session != nil {
			// No explicit close: a closing SendSequence must not tear down
			// the shared session (a concurrent ReceiveSequence may still be
			// using it) and must not emit anything on the wire. A future
			// initiator SendSequence resets the handshake when it resumes.
			self.session.Release()
		}
	}()

	ackDone = make(chan struct{})
	go HandleError(func() {
		defer close(ackDone)
		defer self.cancel()

		for {
			select {
			case <-self.ctx.Done():
				return
			case ack, ok := <-self.acks:
				if !ok {
					return
				}
				self.coalesceReceivedAck(ackWindow, ack)
			}
		}
	}, self.cancel)

	// reusable idle/resend timer: a per-iteration time.After would allocate a
	// timer per packet on this hot loop. created already-fired; the Reset before
	// each blocking select arms it (go1.23+ delivers no stale fire after Reset).
	idleTimer := time.NewTimer(0)
	defer idleTimer.Stop()

	// sendSequenceLoopStartedForTest, when set, runs once here, just before the
	// main loop's first iteration: a test that cancels a bare sequence must wait
	// for the loop to be entered, or the cancel lands in the start-up path and
	// the exit is recorded under another reason. Nil in production.
	if self.sendBufferSettings.SendSequenceLoopStartedForTest != nil {
		self.sendBufferSettings.SendSequenceLoopStartedForTest()
	}

	for {
		// apply the acks
		ackSnapshot := ackWindow.Snapshot(true)
		if 0 < ackSnapshot.ackUpdateCount {
			self.receiveAck(ackSnapshot.headAck.messageId, false, ackSnapshot.headAck.tag)
		}
		for messageId, ack := range ackSnapshot.selectiveAcks {
			self.receiveAck(messageId, true, ack.tag)
		}

		sendTime := time.Now()
		var timeout time.Duration

		if self.retainedDestinationSilent(sendTime) {
			return
		}

		if self.resendQueue.IsEmpty() {
			timeout = idleTimeout
			// one batch of acks can empty the queue with more data waiting
			if len(self.packs) == 0 {
				self.sendWindow.release()
			}
		} else {
			self.sendWindow.sample(sendTime, self.rttWindow)
			timeout = self.sendBufferSettings.AckTimeout

			for {
				item := self.resendQueue.PeekFirst()
				if item == nil {
					break
				}

				// Backstop: retained items past their deadline are force-dropped
				// even without a flow-teardown signal. Prevents indefinite queue
				// occupancy on dead flows where the signal never arrives.
				// Uses dropItem to remove from both resendQueue and sendItems,
				// settle contract bytes, release retained budget, and fire callback.
				if item.retainAfterAckTimeout && !sendTime.Before(item.backstopDeadline) {
					if v := self.log.V(1); v.Enabled() {
						v.Infof("[s]%s->%s...%s s(%s) retain backstop expired, dropping retained item %x (sendCount=%d, lifetime=%s, overshoot=%s)\n",
							self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId, item.messageId, item.sendCount,
							sendTime.Sub(item.sendTime), sendTime.Sub(item.backstopDeadline))
					}
					if self.sendBufferSettings.RetentionEventCallback != nil {
						self.sendBufferSettings.RetentionEventCallback(fmt.Sprintf(
							"retain_drop lifetime=%s overshoot=%s msg=%x sendCount=%d",
							sendTime.Sub(item.sendTime), sendTime.Sub(item.backstopDeadline),
							item.messageId, item.sendCount))
					}
					self.dropItem(item, errors.New("Retain backstop expired."))
					continue
				}

				itemAckTimeout := item.sendTime.Add(self.sendBufferSettings.AckTimeout).Sub(sendTime)
				if itemAckTimeout <= 0 && !item.retainAfterAckTimeout {
					self.log.V(1).Infof("[s]%s->%s...%s s(%s) exit ack timeout (%s)\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId, self.sendBufferSettings.AckTimeout)
					exitReason = sendExitAckTimeout
					return
				}
				if !item.retainAfterAckTimeout && itemAckTimeout < timeout {
					timeout = itemAckTimeout
				}

				if sendTime.Before(item.resendTime) {
					itemResendTimeout := item.resendTime.Sub(sendTime)
					if itemResendTimeout < timeout {
						timeout = itemResendTimeout
					}
					break
				}

				// resend
				var transferFrameBytes []byte
				// The rewrite that makes an item the head re-establishes the receiver;
				// it happens once per promotion and must never wait on the budget.
				promotingHead := self.sendItems[0].sequenceNumber == item.sequenceNumber && !item.head
				if promotingHead {
					// set `head=true`
					var err error
					transferFrameBytes, err = self.setHead(item)
					if err != nil {
						self.log.Errorf("[s]%s->%s...%s s(%s) exit could not set head = %s\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId, err)
						// Item is still in both resendQueue and sendItems.
						// dropItem handles: queue removal, sendItems removal,
						// retained-byte budget, contract unack, error callback,
						// and pool-return — all in one idempotent call.
						self.dropItem(item, err)
						exitReason = sendExitHeadError
						return
					}
					// setHead succeeded — now safe to remove from resendQueue.
					self.resendQueue.RemoveByMessageId(item.messageId)
					MessagePoolReturn(item.transferFrameBytes)
					item.head = true
					item.transferFrameBytes = transferFrameBytes
				} else {
					// var err error
					// transferFrameBytes, err = self.setTag(item)
					// if err != nil {
					// 	glog.Errorf("[s]%s->%s...%s s(%s) exit could not set tag = %s\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId, err)
					// 	return
					// }
					transferFrameBytes = item.transferFrameBytes
					// Remove from resendQueue before re-add at the bottom
					// of this loop with updated resendTime.
					self.resendQueue.RemoveByMessageId(item.messageId)
				}

				// Pay for the resend out of what first sends earned. A resend the
				// budget refuses is rescheduled, not sent and not counted as a send,
				// so a slow far end cannot make us send many times what we deliver.
				//
				// This must come BEFORE the unreliable-flight bookkeeping below: that
				// bookkeeping treats the resend as a timeout (it halves the flight
				// window and forgets the item's unreliable flight), which is wrong for
				// a resend that is not going to happen.
				//
				// The first resend of any frame is free, and so are the next few for
				// the frame at the head of the sequence, the one every later frame
				// waits behind: a frame lost once must always be recoverable, however
				// busy the rest of the host is. Only the deep resends, which are where
				// the amplification lives, are charged.
				resendDebit := 0
				if !promotingHead &&
					!resendIsFree(item.sendCount, self.sendItems[0].sequenceNumber == item.sequenceNumber) {
					allowed, debited := retryAllowed(len(transferFrameBytes))
					if !allowed {
						recordTransferResendDeferred(len(transferFrameBytes))
						deferredTimeout := resendBackoff(
							self.rttWindow.ScaledRtt(),
							item.sendCount+1,
							self.sendBufferSettings.MaxResendInterval,
						)
						if !item.retainAfterAckTimeout && itemAckTimeout <= deferredTimeout {
							item.resendTime = sendTime.Add(itemAckTimeout)
						} else {
							item.resendTime = sendTime.Add(deferredTimeout)
						}
						self.resendQueue.Add(item)
						continue
					}
					resendDebit = debited
				}

				reliableOnlyResend := false
				flightPolicy := self.transferFlightPolicy()
				if self.flightController != nil {
					if self.flightController.applyPolicy(flightPolicy) && self.client != nil {
						self.client.observeUnreliableFlight(self.flightController)
					}
				}
				if item.unreliableFlightTracked {
					reliableOnlyResend = self.observeUnreliableResendTimeout(item, flightPolicy)
				}

				// resend uses the same path the item was originally sent on
				resendPath := self.destination.AddSource(self.client.ClientId())
				resendBytes := transferFrameBytes
				self.pinContractControl(item)
				resendForceUnwrapped := item.forceUnwrapped
				var disposition transferWriteDisposition
				var resendWriteErr error
				c := func() error {
					disposition, resendWriteErr = self.writeMaybeWrappedBytes(resendBytes, resendPath, resendForceUnwrapped, reliableOnlyResend)
					return resendWriteErr
				}
				if self.log.V(2).Enabled() {
					TraceWithReturn(
						fmt.Sprintf(
							"[s]resend %d multi route write %s->%s...%s s(%s)",
							item.sequenceNumber,
							self.client.ClientTag(),
							self.intermediaryIds,
							self.destination.DestinationId,
							self.destination.StreamId,
						),
						c,
					)
				} else {
					err := c()
					if err != nil {
						self.log.V(1).Infof("[s]resend drop = %s", err)
					}
				}
				if resendWriteErr != nil {
					// the frame did not go out: give back what it was charged
					refundRetry(resendDebit)
				}
				if disposition.transportType != "" || disposition.unreliable || disposition.reliable {
					self.observeCarrierWrite(item, disposition)
					self.recordDestinationWrite(len(resendBytes), true)
				}

				recordTransferResend(len(resendBytes), item.sendCount+1)
				item.sendCount += 1
				maxResendCount := self.sendBufferSettings.MaxResendCount
				if maxResendCount > 0 && item.sendCount >= maxResendCount {
					self.log.V(1).Infof("[s]resend cap park after %d sends %s->%s...%s s(%s)\n", item.sendCount, self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId)
					item.resendTime = sendTime.Add(self.sendBufferSettings.AckTimeout)
					self.resendQueue.Add(item)
					continue
				}
				// back off the resend timeout multiplicatively with each resend
				// of the same item, up to `MaxResendInterval`. When acks are
				// delayed (not lost) by queueing, a flat timeout re-sends the
				// whole in-flight window every interval, and the duplicates
				// feed the congestion that delayed the acks in the first place.
				itemResendTimeout := resendBackoff(
					self.rttWindow.ScaledRtt(),
					item.sendCount,
					self.sendBufferSettings.MaxResendInterval,
				)
				if !item.retainAfterAckTimeout && itemAckTimeout <= itemResendTimeout {
					item.resendTime = sendTime.Add(itemAckTimeout)
				} else {
					item.resendTime = sendTime.Add(itemResendTimeout)
				}
				self.resendQueue.Add(item)
			}
		}

		// The inner loop above only checks the head of the queue (ordered by
		// resendTime), so retained items behind it need their own scan.
		if !sendTime.Before(self.nextRetainScan) {
			self.dropExpiredRetained(sendTime)
		}

		if deadline, ok := self.retainedSilenceDeadline(); ok {
			timeout = min(timeout, max(time.Until(deadline), time.Millisecond))
		}

		checkpointId := self.idleCondition.Checkpoint()

		flightPolicy := self.transferFlightPolicy()
		if self.flightController != nil {
			if self.flightController.applyPolicy(flightPolicy) && self.client != nil {
				self.client.observeUnreliableFlight(self.flightController)
			}
		}
		reliableRouteAvailable := flightPolicy.reliableRouteAvailable
		unreliableFlightGates := self.unreliableFlightGates(flightPolicy)

		// approximate since this cannot consider the next message byte size
		canQueue := func() bool {
			window, _ := self.sendWindow.limit(self.sendBufferSettings.ResendQueueMaxByteCount, self.sendWindow.holdClock())
			resendCapacity := self.resendQueue.CanAdd(0, window)
			if !unreliableFlightGates {
				return resendCapacity
			}
			if self.flightController != nil && !self.flightController.canSend() {
				if reliableRouteAvailable && self.flightController.atFloor() {
					return resendCapacity
				}
				return false
			}
			return resendCapacity
		}

		flightBlocked := unreliableFlightGates && self.flightController != nil && !self.flightController.canSend()
		if flightBlocked && self.client != nil {
			self.client.unreliableFlightWaitCount.Add(1)
		}
		if (!canQueue() || flightBlocked) && self.sendBuffer != nil && self.sendBuffer.beforeResendCapacityWaitForTest != nil {
			self.sendBuffer.beforeResendCapacityWaitForTest(self.id())
		}
		if !canQueue() {
			// wait for acks
			// only the window counts as blocked, not the unreliable flight
			window, windowByPeer := self.sendWindow.limit(self.sendBufferSettings.ResendQueueMaxByteCount, self.sendWindow.holdClock())
			windowFull := !self.resendQueue.CanAdd(0, window)
			var blockedStart time.Time
			if windowFull {
				blockedStart = time.Now()
			}
			idleTimer.Reset(timeout)
			select {
			case <-self.ctx.Done():
				exitReason = sendExitCancelled
				return
			case <-ackSnapshot.ackNotify:
				if windowFull {
					recordSendWindowBlocked(time.Since(blockedStart), windowByPeer)
				}
			case <-idleTimer.C:
				if windowFull {
					recordSendWindowBlocked(time.Since(blockedStart), windowByPeer)
				}
				if self.resendQueue.IsEmpty() {
					done := false
					func() {
						self.packMutex.Lock()
						defer self.packMutex.Unlock()
						// idle timeout
						if self.idleCondition.Close(checkpointId) {
							done = true
						}
						// else there are pending updates
					}()
					if done {
						// close the sequence
						self.log.V(2).Infof("[s]%s->%s...%s s(%s) exit idle timeout\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId)
						exitReason = sendExitIdle
						return
					}
				}
			}
		} else {
			idleTimer.Reset(timeout)
			select {
			case <-self.ctx.Done():
				exitReason = sendExitCancelled
				return
			case <-ackSnapshot.ackNotify:
			case sendPack, ok := <-self.packs:
				if !ok {
					return
				}

				// note messages of `size < MinMessageByteCount` get counted as `MinMessageByteCount` against the contract
				if self.updateContract(sendPack.MessageByteCount) {
					self.send(sendPack.Frame, sendPack.AckCallback, sendPack.Ack, sendPack.ForceUnwrapped, sendPack.RetainAfterAckTimeout)
					// ignore the error since there will be a retry
				} else {
					// no contract
					// close the sequence
					self.log.Errorf("[s]%s->%s...%s s(%s) exit could not create contract.\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId)
					safeAck(sendPack.AckCallback, errors.New("No contract"))
					MessagePoolReturn(sendPack.Frame.MessageBytes)
					exitReason = sendExitNoContract
					return
				}
			case <-idleTimer.C:
				if self.resendQueue.IsEmpty() {
					done := false
					func() {
						self.packMutex.Lock()
						defer self.packMutex.Unlock()
						// idle timeout
						if self.idleCondition.Close(checkpointId) {
							done = true
						}
						// else there are pending updates
					}()
					if done {
						// close the sequence
						self.log.V(2).Infof("[s]%s->%s...%s s(%s) exit idle timeout\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId)
						exitReason = sendExitIdle
						return
					}
				}
			}
		}
	}
}

func computeFillFraction(meanRtt time.Duration, fallback float32) float32 {
	if meanRtt == 0 {
		return fallback
	}
	ms := float64(meanRtt / time.Millisecond)
	const high = 0.85
	const low = 0.7
	if ms <= 100 {
		return float32(high)
	}
	if ms >= 1000 {
		return float32(low)
	}
	return float32(high - (high-low)*(ms-100)/900)
}

// contractFillFraction returns the fill fraction used to size this
// sequence's contracts. The fraction keeps a contract open while its
// follow-up is being created; as it approaches 1, no-ack messages are more
// likely to be dropped by out-of-sync contracts (see
// SendBufferSettings.ContractFillFraction).
func (self *SendSequence) contractFillFraction() float32 {
	meanRtt := self.rttWindow.MeanRtt()
	return computeFillFraction(meanRtt, self.sendBufferSettings.ContractFillFraction)
}

func (self *SendSequence) updateContract(messageByteCount ByteCount) bool {
	// `sendNoContract` is a mutual configuration
	// both sides must configure themselves to require no contract from each other
	if self.client.ContractManager().SendNoContract(self.destination.DestinationId) {
		return true
	}
	if self.sendContract != nil && self.sendContract.update(messageByteCount) {
		return true
	}

	createContract := func() bool {
		if self.sendBufferSettings.contractWaitStartedForTest != nil {
			self.sendBufferSettings.contractWaitStartedForTest()
		}
		// the max overhead of the pack frame
		// this is needed because the size of the contract pack is counted against the contract
		// maxContractMessageByteCount := ByteCount(256)

		effectiveContractTransferByteCount := ByteCount(float32(self.client.ContractManager().StandardContractTransferByteCount()) * self.contractFillFraction())
		if effectiveContractTransferByteCount < messageByteCount+self.sendBufferSettings.MinMessageByteCount /*+ maxContractMessageByteCount*/ {
			// this pack does not fit into a standard contract
			// TODO allow requesting larger contracts
			panic(fmt.Errorf("Message too large for contract. It can never be sent (%d).", messageByteCount))
		}

		setNextContract := func(contract *protocol.Contract) bool {
			nextSendContract, err := newSequenceContract(
				self.log,
				"s",
				contract,
				self.sendBufferSettings.MinMessageByteCount,
				self.contractFillFraction(),
			)
			if err != nil {
				// malformed
				self.log.Errorf("[s]%s->%s...%s s(%s) exit next contract malformed error = %s\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId, err)
				return false
			}

			if _, ok := self.openSendContracts[nextSendContract.contractId]; ok {
				return false
			}

			nextSendContract.platformClock = self.client.platformClock
			if nextSendContract.expired() {
				if v := self.log.V(1); v.Enabled() {
					v.Infof("[s]%s->%s...%s s(%s) taken contract already expired %s\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId, nextSendContract.contractId)
				}
				self.client.ContractManager().CloseContract(nextSendContract.contractId, 0, 0)
				return false
			}

			// note `update(0)` will use `MinMessageByteCount` byte count
			// the min message byte count is used to avoid spam
			if nextSendContract.update(0) && nextSendContract.update(messageByteCount) {
				self.setContract(nextSendContract)

				// Append the contract to the sequence. The contract-open
				// ride-along carries only the contract frame — no application
				// payload — so pre-cipher, and while a new handshake replaces
				// the cipher (the peer may have lost it), it is pinned plaintext
				// (ForceUnwrapped, sticky across resends like the handshake
				// controls): under EncryptionModeRequired the fail-closed
				// write path would otherwise refuse it, and a refused open
				// gaps the sequence ahead of the handshake controls and
				// wedges establishment. The pin also keeps a pre-cipher open
				// legible on resend after the local cipher comes up while the
				// peer's has not (the EC-frame rationale). Once the cipher is
				// up the open pack is queued unpinned and wraps normally,
				// re-sealed per write like any other frame.
				forceUnwrapped := self.session != nil && self.session.contractControlNeedsPlaintext()
				self.sendWithSetContract(
					nil,
					self.contractOpenAckCallback(nextSendContract),
					true,
					true,
					forceUnwrapped,
					false,
				)

				// FIXME
				if !QuietLog() {
					self.log.Infof("[s]%s->%s...%s s(%s) contract set %s\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId, nextSendContract.contractId)
				}

				return true

			} else {
				// this contract doesn't fit the message
				// the contract was requested with the correct size, so this is an error somewhere
				// just close it and let the platform time out the other side
				self.log.Errorf("[s]%s->%s...%s s(%s) contract too small %s\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId, nextSendContract.contractId)
				self.client.ContractManager().CloseContract(nextSendContract.contractId, 0, 0)
				return false
			}
		}

		nextContract := func(timeout time.Duration) bool {
			contractKey := ContractKey{
				Destination:         self.destination,
				IntermediaryIds:     self.intermediaryIds,
				CompanionContract:   self.companionContract,
				ForceStream:         self.forceStream,
				EncryptionRole:      self.encryptionRole,
				EncryptionCompanion: self.encryptionCompanion,
			}
			if contract := self.client.ContractManager().TakeContract(self.ctx, contractKey, timeout); contract != nil && setNextContract(contract) {
				self.contractSeqIndex += 1
				// async queue up the next contract
				self.client.ContractManager().CreateContract(
					contractKey,
					self.contractSeqIndex,
					ByteCount(32+float32(messageByteCount+self.sendBufferSettings.MinMessageByteCount)/self.contractFillFraction()),
				)
				return true
			} else {
				return false
			}
		}
		traceNextContract := func(timeout time.Duration) bool {
			if self.log.V(2).Enabled() {
				return TraceWithReturn(
					fmt.Sprintf("[s]%s->%s...%s s(%s) next contract", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId),
					func() bool {
						return nextContract(timeout)
					},
				)
			} else {
				return nextContract(timeout)
			}
		}

		endTime := time.Now().Add(self.sendBufferSettings.CreateContractTimeout)

		// retryInterval is recomputed before every wait, from the baseline:
		// back off when the backend is unreachable to reduce API storm, and
		// honor the per-destination denial backoff, which async
		// CreateContract callbacks can raise, clear or let expire between
		// retries. Keeping a running maximum instead held a 15-60s wait
		// after the denial had already cleared.
		scheduledInterval := self.sendBufferSettings.CreateContractRetryInterval
		retryInterval := func(degraded bool) time.Duration {
			interval := scheduledInterval
			if degraded {
				interval = 30 * time.Second
			}
			if denialBackoff := self.client.ContractManager().getDenialBackoff(self.destination.DestinationId); denialBackoff > interval {
				interval = denialBackoff
			}
			return interval
		}

		if self.sendContract != nil {
			// there should be a queued up contract
			degraded := isBackendDegraded()
			initialWait := min(self.sendBufferSettings.CreateContractTimeout, retryInterval(degraded))
			initialWait = capContractRetryInterval(initialWait, self.sendBufferSettings.CreateContractRetryInterval, degraded)
			if self.sendContract.expired() {
				initialWait = 0
			}
			if traceNextContract(initialWait) {
				return true
			}
		}

		for {
			select {
			case <-self.ctx.Done():
				return false
			default:
			}

			timeout := endTime.Sub(time.Now())
			if timeout <= 0 {
				return false
			}

			// async queue up the next contract; skip when backend is degraded
			// to avoid launching goroutines against a dead API
			skipped := isBackendDegraded()
			if !skipped {
				contractKey := ContractKey{
					Destination:         self.destination,
					IntermediaryIds:     self.intermediaryIds,
					CompanionContract:   self.companionContract,
					ForceStream:         self.forceStream,
					EncryptionRole:      self.encryptionRole,
					EncryptionCompanion: self.encryptionCompanion,
				}
				self.client.ContractManager().CreateContract(
					contractKey,
					self.contractSeqIndex,
					ByteCount(32+float32(messageByteCount+messageByteCount+self.sendBufferSettings.MinMessageByteCount)/self.contractFillFraction()),
				)
			}

			wait := jitterContractRetryWait(
				capContractRetryInterval(retryInterval(skipped), self.sendBufferSettings.CreateContractRetryInterval, skipped),
				self.sendBufferSettings.CreateContractRetryJitter,
				self.sendBufferSettings.contractRetryDrawForTest,
			)
			if traceNextContract(min(timeout, wait)) {
				return true
			}
			scheduledInterval = nextCreateContractRetryInterval(
				scheduledInterval,
				self.sendBufferSettings.CreateContractRetryMaxInterval,
			)
		}
	}

	if self.log.V(2).Enabled() {
		return TraceWithReturn(
			fmt.Sprintf("[s]create contract c=%t %s->%s...%s s(%s)", self.companionContract, self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId),
			createContract,
		)
	} else {
		return createContract()
	}
}

func (self *SendSequence) setContract(nextSendContract *sequenceContract) {
	// do not close the current contract unless it has no pending data
	// the contract is tracked in `openSendContracts` and will be closed on ack
	if self.sendContract != nil && self.sendContract.unackedByteCount == 0 {
		self.client.ContractManager().CloseContract(
			self.sendContract.contractId,
			self.sendContract.ackedByteCount,
			self.sendContract.unackedByteCount,
		)
		delete(self.openSendContracts, self.sendContract.contractId)
	}
	self.openSendContracts[nextSendContract.contractId] = nextSendContract
	self.sendContract = nextSendContract
	self.sendContractAcked = false
	nextSendContract.contractStatsEntry = self.client.ContractManager().registerContractStats(
		nextSendContract.contractId,
		false,
		self.companionContract,
		nextSendContract.path,
		nextSendContract.transferByteCount,
	)
	// The contract carries the destination's `ProvideTlsCertificate`
	// commitment (possibly empty). Fold the chain into the session's
	// trusted-peer-cert set so the peer's TLS-handshake cert can be matched
	// against any cert version the destination has ever published — both
	// the cert in this contract and any cert in a previously seen contract.
	// An empty chain turns off verification entirely (the destination is
	// not committing to a TLS identity).
	//
	// In addition, contracts carry the destination's long-lived client
	// public identity key plus the destination's signature over the cert
	// chain by that key. Pass the public key to the session so it can
	// (a) verify the cert chain before trusting it (defeats a platform
	// MITM that substitutes the cert), and (b) verify the post-handshake
	// identity proof exchanged inside the per-peer TLS session (defeats
	// an active MITM that re-handshakes TLS on each leg).
	if self.session != nil {
		if 0 < len(nextSendContract.destinationClientPublicKey) {
			self.session.SetPeerClientPublicKey(ed25519.PublicKey(nextSendContract.destinationClientPublicKey))
		}
		self.session.AddTrustedPeerCertChain(
			nextSendContract.provideTlsCertificate,
			nextSendContract.destinationClientKeySignedTlsCertificate,
		)
	}
}

// setContractAcked records whether `nextSendContract` has been
// acknowledged by the receiver. Until it is acked, sendWithSetContract
// forces ack=true on new items so no-ack messages cannot race ahead of the
// contract itself.
func (self *SendSequence) setContractAcked(nextSendContract *sequenceContract, ack bool) {
	if self.sendContract == nextSendContract {
		self.sendContractAcked = ack
	}
}

// A failed terminal disposition must not promote an opening contract. The
// current-contract guard also prevents a late callback from mutating its
// replacement.
func (self *SendSequence) contractOpenAckCallback(
	nextSendContract *sequenceContract,
) AckFunction {
	return func(err error) {
		self.setContractAcked(nextSendContract, err == nil)
	}
}

// send writes one transfer frame carrying `frame` to the sequence's
// destination (see sendWithSetContract). `ackCallback` fires with nil once
// the item is acked, or with an error when the item is dropped or the
// sequence shuts down.
func (self *SendSequence) send(
	frame *protocol.Frame,
	ackCallback AckFunction,
	ack bool,
	forceUnwrapped bool,
	retainAfterAckTimeout bool,
) {
	self.sendWithSetContract(frame, ackCallback, ack, false, forceUnwrapped, retainAfterAckTimeout)
}

// sendWithSetContract builds and writes one transfer frame for a message
// and tracks it for retransmission and ack. The message frame bytes are
// returned to the message pool once the wire frame is built; the resulting
// transfer frame bytes are owned by the send item until it is acked or
// dropped.
func (self *SendSequence) sendWithSetContract(
	frame *protocol.Frame,
	ackCallback AckFunction,
	ack bool,
	setContract bool,
	forceUnwrapped bool,
	retainAfterAckTimeout bool,
) {
	sendTime := time.Now()
	messageId := NewId()

	var contractId *Id
	if self.sendContract != nil {
		contractId = &self.sendContract.contractId

		if !self.sendContractAcked {
			// (see note above about contracts and nack)
			// send nack messages as ack until the send contract is acked
			// this avoid racing the messages with the contract
			ack = true
		}
	}

	var head bool
	var sequenceNumber uint64
	if ack {
		head = (0 == len(self.sendItems))
		sequenceNumber = self.nextSequenceNumber
		self.nextSequenceNumber += 1
	} else {
		head = false
		sequenceNumber = 0
	}

	var contractFrame *protocol.Frame
	if (head || setContract) && self.sendContract != nil {
		contractMessageBytes, _ := ProtoMarshal(self.sendContract.contract)
		contractFrame = &protocol.Frame{
			MessageType:  protocol.MessageType_TransferContract,
			MessageBytes: contractMessageBytes,
		}
		defer MessagePoolReturn(contractMessageBytes)
	}

	frames := []*protocol.Frame{}
	if frame != nil {
		frames = append(frames, frame)
	}
	defer func() {
		for _, frame := range frames {
			MessagePoolReturn(frame.MessageBytes)
		}
	}()

	// var path TransferPath
	// if self.sendContract == nil {
	// 	path = self.destination.AddSource(self.client.ClientId())
	// } else {
	// 	path = self.sendContract.path.LocalMask()
	// }
	path := self.destination.AddSource(self.client.ClientId())
	messageByteCount := MessageByteCount(frames)

	// Session role/companion stamping (applies to both encodings below):
	// A server-role sequence is the peer's EncryptedControl carrier. Stamp its
	// role on every pack — including the non-EC open/contract packs that carry no
	// EC frame to derive it from — so the receiver maps the whole sequence to one
	// complement session; otherwise the open pack splits into a separate receive
	// sequence and the handshake bytes (ServerHello, identity proof) gap forever.
	// Only the server role is marked: a client-role stream is the unencrypted
	// default, already the receiver's complement, so it stays off the wire.
	// Companion mirrors the role stamp (for either role): stamped only when true,
	// since false is the receiver's default and stays off the wire.

	var transferFrameBytes []byte
	if 2 <= self.sendBufferSettings.ProtocolVersion {
		// hand-rolled marshal of the hot TransferFrame{Pack}: wire-identical to
		// the proto structs in the legacy branch below (verified byte-for-byte in
		// frame_protobuf_test.go), without the intermediate Pack/TransferFrame/Tag/
		// TransferPath structs, the Id.Bytes() escapes, or reflection.
		spf := sendPackFrame{
			path:           path,
			messageId:      messageId,
			sequenceId:     self.sequenceId,
			sequenceNumber: sequenceNumber,
			head:           head,
			nack:           !ack,
			frames:         frames,
			contractFrame:  contractFrame,
			tagSendTime:    uint64(sendTime.UnixMilli()),
		}
		if !ack && contractId != nil {
			spf.contractId = contractId
		}
		if self.encryptionRole == sequenceTlsRoleServer {
			spf.sessionRole = self.encryptionRole.toProtobuf()
			spf.sessionRoleSet = true
		}
		if self.encryptionCompanion {
			spf.companion = true
		}
		transferFrameBytes = marshalSendPackTransferFrame(&spf)
	} else {
		// legacy (<v2) path: build and marshal via the proto structs.
		pack := &protocol.Pack{
			MessageId:      messageId.Bytes(),
			SequenceId:     self.sequenceId.Bytes(),
			SequenceNumber: sequenceNumber,
			Head:           head,
			Frames:         frames,
			ContractFrame:  contractFrame,
			Nack:           !ack,
			Tag:            self.rttWindow.OpenTag(),
		}
		if !ack && contractId != nil {
			pack.ContractId = contractId.Bytes()
		}
		packBytes, _ := ProtoMarshal(pack)
		defer MessagePoolReturn(packBytes)
		transferFrame := &protocol.TransferFrame{
			TransferPath: path.ToProtobuf(),
			Frame: &protocol.Frame{
				MessageType:  protocol.MessageType_TransferPack,
				MessageBytes: packBytes,
			},
		}
		if self.encryptionRole == sequenceTlsRoleServer {
			sessionRole := self.encryptionRole.toProtobuf()
			transferFrame.SessionRole = &sessionRole
		}
		if self.encryptionCompanion {
			sessionCompanion := true
			transferFrame.SessionCompanion = &sessionCompanion
		}
		transferFrameBytes, _ = ProtoMarshal(transferFrame)
	}

	item := &sendItem{
		transferItem: transferItem{
			messageId:        messageId,
			sequenceNumber:   sequenceNumber,
			messageByteCount: messageByteCount,
		},
		contractId:            contractId,
		sendTime:              sendTime,
		resendTime:            sendTime.Add(self.rttWindow.ScaledRtt()),
		sendCount:             1,
		head:                  head,
		hasContractFrame:      (contractFrame != nil),
		transferFrameBytes:    transferFrameBytes,
		ackCallback:           ackCallback,
		forceUnwrapped:        forceUnwrapped,
		contractControl:       frame == nil && setContract,
		retainAfterAckTimeout: retainAfterAckTimeout,
	}
	if retainAfterAckTimeout {
		item.backstopDeadline = sendTime.Add(self.sendBufferSettings.AckTimeout * 10)
	}

	reliableOnly := self.reliableOnlyWrite()
	var disposition transferWriteDisposition
	c := func() error {
		var writeErr error
		disposition, writeErr = self.writeMaybeWrappedBytes(item.transferFrameBytes, path, item.forceUnwrapped, reliableOnly)
		return writeErr
	}
	var err error
	if self.log.V(2).Enabled() {
		err = TraceWithReturn(
			fmt.Sprintf("[s]multi route write %s->%s...%s s(%s)", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId),
			c,
		)
	} else {
		err = c()
		if err != nil {
			if v := self.log.V(1); v.Enabled() {
				v.Infof("[s]drop = %s", err)
			}
		}
	}
	if err == nil {
		// a write that never reached the wire is not a first send; resends
		// already record only on success
		recordTransferFirstSend(len(item.transferFrameBytes))
		// a write that never reached a carrier says nothing about the destination,
		// and neither does one that asked for no acknowledgement: nothing is
		// expected back, so its silence is not evidence the client is gone.
		self.recordDestinationWrite(len(item.transferFrameBytes), ack)
		self.observeCarrierWrite(item, disposition)
	}

	if ack {
		// R-5 cap: bound the aggregate retained bytes on this sequence so a
		// dead flow's retained returns cannot consume the whole send window
		// and stall unrelated traffic sharing the sequence. If admitting this
		// retained item would exceed 25% of the queue ceiling, drop the
		// retention for THIS item (it falls back to the ordinary ack-timeout
		// drop). NOTE: an unacked non-retained item past AckTimeout exits the
		// ENTIRE SendSequence (itemAckTimeout <= 0 && !retainAfterAckTimeout
		// -> return), not just this item — under exactly the congested/dead-flow
		// conditions this cap protects against, a cap-denied retained item can
		// cascade into tearing down the whole sequence. This is intended (the
		// cap exists to shed a wedged flow), but the consequence is broader
		// than the per-item framing here suggests.
		// Charged here alongside queue insertion — inseparable from
		// the Add so the invariant "charge ⇔ in queue" cannot desync.
		if item.retainAfterAckTimeout {
			retainCapByteCount := ByteCount(float64(self.sendBufferSettings.ResendQueueMaxByteCount) * 0.25)
			// charged at what the queue holds (the wire frame), the same unit the
			// cap is a fraction of
			retainCharge := item.MessageByteCount()
			if self.retainedByteCount+retainCharge > retainCapByteCount {
				item.retainAfterAckTimeout = false
				item.backstopDeadline = time.Time{}
				// M3/L5: retention was denied by the R-5 cap. The item now
				// reverts to the ordinary ack-timeout path — under the
				// congested conditions that trigger the cap, it will likely
				// blow its ack deadline and tear down the whole sequence.
				// Fire the retention event so operators can see cap denials.
				if v := self.log.V(1); v.Enabled() {
					v.Infof("[s]%s->%s...%s s(%s) retain cap denied for item %x (retained=%d, cap=%d, bytes=%d)\n",
						self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId,
						item.messageId, self.retainedByteCount, retainCapByteCount, messageByteCount)
				}
				if self.sendBufferSettings.RetentionEventCallback != nil {
					self.sendBufferSettings.RetentionEventCallback(fmt.Sprintf(
						"retain_cap_denied msg=%x bytes=%d retained=%d cap=%d sendCount=%d",
						item.messageId, messageByteCount, self.retainedByteCount,
						retainCapByteCount, item.sendCount))
				}
			} else {
				item.retainedCharge = retainCharge
				self.retainedByteCount += retainCharge
				transferMoreCounters.retainedBytes.Add(int64(retainCharge))
			}
		}
		self.sendItems = append(self.sendItems, item)
		self.resendQueue.Add(item)
		// ignore the write error since the item will be resent
	} else {
		// immediately ack
		if err == nil {
			self.ackItemCounted(item, false)
		} else {
			safeAck(item.ackCallback, err)
			item.messagePoolReturn()
		}
	}
}

// setHead rebuilds the transfer frame of `item` for a head retransmission.
// The returned bytes are owned by the caller and are returned to the
// message pool with the item when it completes or is dropped.
func (self *SendSequence) setHead(item *sendItem) ([]byte, error) {
	if v := self.log.V(1); v.Enabled() {
		v.Infof("[s]set head %s->%s...%s s(%s)\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId)
	}

	var transferFrame protocol.TransferFrame
	err := ProtoUnmarshal(item.transferFrameBytes, &transferFrame)
	if err != nil {
		return nil, err
	}

	var pack *protocol.Pack
	if transferFrame.Pack != nil {
		pack = transferFrame.Pack
	} else {
		pack = &protocol.Pack{}
		err = ProtoUnmarshal(transferFrame.Frame.MessageBytes, pack)
		if err != nil {
			return nil, err
		}
	}

	pack.Head = true
	pack.Tag = self.rttWindow.OpenTag()
	// attach the contract frame to the head
	if item.contractId != nil && !item.hasContractFrame {
		sendContract := self.openSendContracts[*item.contractId]
		contractMessageBytes, _ := ProtoMarshal(sendContract.contract)
		pack.ContractFrame = &protocol.Frame{
			MessageType:  protocol.MessageType_TransferContract,
			MessageBytes: contractMessageBytes,
		}
		defer MessagePoolReturn(contractMessageBytes)
	}

	if transferFrame.Pack != nil {
		transferFrame.Pack = pack
	} else {
		packBytes, err := ProtoMarshal(pack)
		if err != nil {
			return nil, err
		}
		defer MessagePoolReturn(packBytes)
		transferFrame.Frame.MessageBytes = packBytes
	}

	transferFrameBytesWithHead, err := ProtoMarshal(&transferFrame)
	if err != nil {
		return nil, err
	}

	return transferFrameBytesWithHead, nil
}

/*
func (self *SendSequence) setTag(item *sendItem) ([]byte, error) {
	if v := self.log.V(1); v.Enabled() {
		v.Infof("[s]set tag %s->%s...%s s(%s)\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId)
	}

	var transferFrame protocol.TransferFrame
	err := proto.Unmarshal(item.transferFrameBytes, &transferFrame)
	if err != nil {
		return nil, err
	}

	var pack protocol.Pack
	err = proto.Unmarshal(transferFrame.Frame.MessageBytes, &pack)
	if err != nil {
		return nil, err
	}

	pack.Tag = self.rttWindow.OpenTag()

	packBytes, err := proto.Marshal(&pack)
	if err != nil {
		return nil, err
	}
	transferFrame.Frame.MessageBytes = packBytes

	transferFrameBytesWithTag, err := proto.Marshal(&transferFrame)
	if err != nil {
		return nil, err
	}

	return transferFrameBytesWithTag, nil
}
*/

// drainAcceptedAcks joins publishers after cancellation and takes their queued
// feedback after the worker has stopped. Applying it stays outside the lock.
func (self *SendSequence) drainAcceptedAcks(window *sequenceAckWindow) {
	self.ackMutex.Lock()
	defer self.ackMutex.Unlock()
	for len(self.acks) > 0 {
		self.coalesceReceivedAck(window, <-self.acks)
	}
}

func (self *SendSequence) coalesceReceivedAck(window *sequenceAckWindow, ack *protocol.Ack) {
	self.sendWindow.observeAdvertisement(ack)
	if messageId, err := IdFromBytes(ack.MessageId); err == nil {
		if sequenceNumber, ok := self.resendQueue.ContainsMessageId(messageId); ok {
			window.Update(&sequenceAck{messageId: messageId, sequenceNumber: sequenceNumber, selective: ack.Selective, tag: ack.Tag})
		}
	}
}

func (self *SendSequence) applyAckWindow(window *sequenceAckWindow) {
	snapshot := window.Snapshot(true)
	if snapshot.ackUpdateCount > 0 {
		self.receiveAck(snapshot.headAck.messageId, false, snapshot.headAck.tag)
	}
	for id, ack := range snapshot.selectiveAcks {
		self.receiveAck(id, true, ack.tag)
	}
}

// receiveAck applies an ack for `messageId` to the sequence's resend queue.
// A selective ack defers the item's retransmission, on the assumption that
// the receiver holds the message.
func (self *SendSequence) receiveAck(messageId Id, selective bool, tag *protocol.Tag) {
	item := self.resendQueue.GetByMessageId(messageId)
	if item == nil {
		if v := self.log.V(1); v.Enabled() {
			v.Infof("[s]ack miss %s->%s...%s s(%s)\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId)
		}
		// message not pending ack
		return
	}
	// the ack is admitted: the destination is receiving, whatever happens to the
	// item next. recording it here orders a release decision against this ack.
	self.noteYieldLive()
	var sTag sequenceTag
	if tag != nil {
		sTag = sequenceTag{sendTime: tag.SendTime, set: true}
	}
	self.observeAckRtt(item, sTag)

	if selective {
		if v := self.log.V(1); v.Enabled() {
			v.Infof("[s]ack selective %s->%s...%s s(%s)\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId)
		}
		removed := self.resendQueue.RemoveByMessageId(messageId)
		if removed == nil {
			// Already dropped by backstop — nothing to retransmit.
			if v := self.log.V(1); v.Enabled() {
				v.Infof("[s]ack selective %s->%s...%s s(%s) item already dropped\n", self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId)
			}
			return
		}
		if !item.selectiveAcked {
			self.releaseUnreliableFlight(item)
		}
		item.resendTime = time.Now().Add(self.sendBufferSettings.SelectiveAckTimeout)
		item.sendTime = time.Now()
		item.selectiveAcked = true
		self.resendQueue.Add(item)
		self.restartRetainedSilence()
		return
	}

	if v := self.log.V(1); v.Enabled() {
		v.Infof("[s]ack %d %s->%s...%s s(%s)\n", item.sequenceNumber, self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId)
	}

	// acks are cumulative
	// implicitly ack all earlier items in the sequence
	i := 0
	for ; i < len(self.sendItems); i += 1 {
		implicitItem := self.sendItems[i]
		// Nil check BEFORE any field access: dropItem uses slices.Delete
		// which removes the element, so this should not normally see nil.
		// But a defensive check here prevents a panic if any code path
		// leaves a hole — the old nil+compact approach did exactly that.
		if implicitItem == nil {
			if v := self.log.V(2); v.Enabled() {
				v.Infof("[s]ack %d <> slot %d (nil, skip) %s->%s...%s s(%s)\n", item.sequenceNumber, i, self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId)
			}
			continue
		}
		if item.sequenceNumber < implicitItem.sequenceNumber {
			if v := self.log.V(2); v.Enabled() {
				v.Infof("[s]ack %d <> %d/%d (stop) %s->%s...%s s(%s)\n", item.sequenceNumber, implicitItem.sequenceNumber, self.nextSequenceNumber-1, self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId)
			}
			break
		}

		var a int
		var b ByteCount
		if self.log.V(2).Enabled() {
			a, b = self.resendQueue.QueueSize()
		}
		removed := self.resendQueue.RemoveByMessageId(implicitItem.messageId)
		if removed == nil {
			// Already dropped by backstop (dropItem removed from resendQueue).
			// Contract, callback, and retained byte count already settled.
			// Only retained items can legitimately vanish from the resend
			// queue while still ahead of the ack head — the backstop drop is
			// the sole mid-sequence removal path for such items. Anything
			// else is a genuine resendQueue/sendItems desync and must not be
			// silently swallowed.
			if !implicitItem.retainAfterAckTimeout {
				self.log.Errorf("[s]%s->%s...%s s(%s) ack %d <> %d (non-retained item missing from resendQueue — desync) msg=%x sendCount=%d\n",
					self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId,
					item.sequenceNumber, implicitItem.sequenceNumber, implicitItem.messageId, implicitItem.sendCount)
			} else if v := self.log.V(2); v.Enabled() {
				v.Infof("[s]ack %d <> %d (retained already dropped) %s->%s...%s s(%s)\n", item.sequenceNumber, implicitItem.sequenceNumber, self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId)
			}
			self.sendItems[i] = nil
			continue
		}
		if !implicitItem.selectiveAcked {
			self.releaseUnreliableFlight(implicitItem)
		}
		// A retained item acknowledged here leaves the queue permanently —
		// release its share of the R-5 retained-byte budget.
		if removed.retainAfterAckTimeout {
			self.releaseRetained(removed)
			// held is how long the item outlived the ack timeout. An ack that
			// arrives before the timeout was not saved by retention, so it is
			// not a hold and must not report a negative held time.
			held := time.Since(removed.sendTime.Add(self.sendBufferSettings.AckTimeout))
			if 0 < held {
				if v := self.log.V(1); v.Enabled() {
					v.Infof("[s]%s->%s...%s s(%s) retain acked — retention saved %x (%dB held %s past ack timeout, sendCount=%d)\n",
						self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId,
						removed.messageId, removed.messageByteCount, held, removed.sendCount)
				}
				if self.sendBufferSettings.RetentionEventCallback != nil {
					self.sendBufferSettings.RetentionEventCallback(fmt.Sprintf(
						"retain_ack held=%s msg=%x bytes=%d sendCount=%d",
						held, removed.messageId, removed.messageByteCount, removed.sendCount))
				}
			}
		}

		self.ackItem(implicitItem)
		self.sendItems[i] = nil

		if self.log.V(2).Enabled() {
			c, d := self.resendQueue.QueueSize()
			self.log.Infof("[s]ack %d <> %d/%d (pass %d->%d %dB->%dB) %s->%s...%s s(%s)\n", item.sequenceNumber, implicitItem.sequenceNumber, self.nextSequenceNumber-1, a, c, b, d, self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId)
		}
	}
	self.sendItems = self.sendItems[i:]
	self.restartRetainedSilence()
	if self.log.V(2).Enabled() {
		a, b := self.resendQueue.QueueSize()
		self.log.Infof("[s]ack %d/%d (stop %d %dB %d) %s->%s...%s s(%s)\n", item.sequenceNumber, self.nextSequenceNumber-1, a, b, len(self.sendItems), self.client.ClientTag(), self.intermediaryIds, self.destination.DestinationId, self.destination.StreamId)
	}
}

func (self *SendSequence) ackItem(item *sendItem) {
	self.ackItemCounted(item, true)
}

// ackItemCounted settles an acknowledged item. countYield is false for a send
// that asked for no acknowledgement and is settled locally: that is not the far
// end confirming anything.
func (self *SendSequence) ackItemCounted(item *sendItem, countYield bool) {
	// the far end confirmed these bytes arrived; that is what earns resend budget
	if countYield {
		recordTransferAckedBytes(len(item.transferFrameBytes))
		if self.sendWindow.growthActive() {
			self.sendWindow.observeAcked(
				item.MessageByteCount(),
				time.Now(),
				self.sendBufferSettings.ResendQueueMaxByteCount,
				self.rttWindow.minRtt,
			)
		}
		self.noteYieldAckedBytes(len(item.transferFrameBytes))
	}
	self.releaseUnreliableFlight(item)
	if item.contractId != nil {
		if itemSendContract, ok := self.openSendContracts[*item.contractId]; ok {
			itemSendContract.ack(item.messageByteCount)
			if itemSendContract.contractStatsEntry != nil {
				itemSendContract.contractStatsEntry.updateUsedByteCount(itemSendContract.ackedByteCount)
			}
			// not current and closed
			if self.sendContract != itemSendContract && itemSendContract.unackedByteCount == 0 {
				self.client.ContractManager().CloseContract(
					itemSendContract.contractId,
					itemSendContract.ackedByteCount,
					itemSendContract.unackedByteCount,
				)
				delete(self.openSendContracts, itemSendContract.contractId)
			}
		}
	}
	safeAck(item.ackCallback, nil)
	// MessagePoolReturn(item.transferFrameBytes)
	// for _, frame := range item.frames {
	// 	MessagePoolReturn(frame.MessageBytes)
	// }
	item.messagePoolReturn()
}

// dropItem is the single code path for removing an item from the queue
// mid-sequence (backstop drop, etc.). It removes the item from both
// resendQueue and sendItems, settles its contract, releases any retained
// byte count, fires the error callback, and returns the frame to the pool.
// This prevents the sendItems desync that caused "Missing item" panics
// when a backstop-dropped item was later walked by a cumulative ack.
func (self *SendSequence) dropItem(item *sendItem, err error) {
	// Idempotent: if the item is already gone from the queue, the
	// contract/callback/retained-byte-count were already settled by the
	// first drop. Bail out to avoid double-ack, double-pool-return, and
	// negative retainedByteCount.
	if self.resendQueue.RemoveByMessageId(item.messageId) == nil {
		return
	}

	// Remove from sendItems via slices.Delete (not nil+compact-trailing)
	// so there are never interior nil holes. The old nil+compact approach
	// only removed trailing nils, leaving interior holes that caused nil
	// derefs in the cumulative-ack walk and the resend loop.
	for i, si := range self.sendItems {
		if si == item {
			self.sendItems = slices.Delete(self.sendItems, i, i+1)
			break
		}
	}

	// release retained byte budget
	if item.retainAfterAckTimeout {
		self.releaseRetained(item)
	}

	// settle contract bytes and fire the error callback + pool-return.
	// Dropped items release the contract's unacked debit WITHOUT crediting
	// ackedByteCount — the bytes were never delivered, so they must not
	// count as billing success.
	self.ackItemWithErrDropped(item, err)
}

// ackItemWithErrDropped is the error-path settle for a DROPPED item
// (backstop expiry, teardown). Unlike ackItem (which credits ackedByteCount)
// it releases the contract's unackedByteCount via unack (no ackedByteCount
// credit) so a delivery failure is not laundered into acked/billed bytes,
// then fires the error callback and returns the frame to the pool.
func (self *SendSequence) ackItemWithErrDropped(item *sendItem, err error) {
	self.releaseUnreliableFlight(item)
	if item.contractId != nil {
		if itemSendContract, ok := self.openSendContracts[*item.contractId]; ok {
			itemSendContract.unack(item.messageByteCount)
			// not current and closed
			if self.sendContract != itemSendContract && itemSendContract.unackedByteCount == 0 {
				self.client.ContractManager().CloseContract(
					itemSendContract.contractId,
					itemSendContract.ackedByteCount,
					itemSendContract.unackedByteCount,
				)
				delete(self.openSendContracts, itemSendContract.contractId)
			}
		}
	}
	safeAck(item.ackCallback, err)
	item.messagePoolReturn()
}

// pinContractControl pins a contract-only item to plaintext when a new
// handshake started after the item was queued. The peer may have lost the
// established cipher, and an item it cannot read would hold back the handshake
// frames behind it. Application data never gets this pin.
func (self *SendSequence) pinContractControl(item *sendItem) {
	if !item.forceUnwrapped && item.contractControl && self.session != nil &&
		self.session.contractControlNeedsPlaintext() {
		item.forceUnwrapped = true
	}
}

// writeMaybeWrappedBytes writes `transferFrameBytes` through the contract
// multi-route writer. When the per-peer session has a cipher, the bytes are
// outer-wrapped as `TransferFrame{TransferPath, encryptedTransferFrame:
// <ciphertext>}` before being written. Encryption is a binary property of
// the session: cipher set → wrap; cipher nil → pass-through. `path` is the
// wire TransferPath the outer wrap reproduces so forwarders see the same
// routing path either way.
//
// `forceUnwrapped` pins this frame to plaintext regardless of cipher
// state. TLS handshake EncryptedControl frames use this to keep the
// handshake bootstrap legible to the peer — including on retransmit,
// where the local cipher may have become available after the original
// send but the peer has not yet completed its half of the handshake.
//
// Before wrapping, the peer's TLS certificate is verified against the
// active contract's `ProvideTlsCertificate` commitment. A mismatch is a
// loud error: the frame is dropped (the SendSequence will retry, and
// eventually time out, rather than transmit application data sealed under
// the wrong identity).
func (self *SendSequence) writeMaybeWrappedBytes(transferFrameBytes []byte, path TransferPath, forceUnwrapped bool, reliableOnly bool) (transferWriteDisposition, error) {
	writer := self.openContractMultiRouteWriter()
	reliableOnly = reliableOnly || self.reliableOnlyWrite(self.transferFlightPolicy())
	var sealing sealingEpochState
	if self.session != nil && !forceUnwrapped {
		sealing = self.session.sealingState()
		if hook := self.session.afterSealingEpochForTest; hook != nil {
			hook()
		}
	}
	cipher := sealing.cipher
	if cipher == nil && self.session != nil && !forceUnwrapped && self.session.RequireEncryption() {
		// Fail-closed backstop (EncryptionModeRequired): an application frame
		// reached the writer without a cipher. The entry gate
		// (`SendSequence.Pack`) admits application packs only once the cipher
		// is established, and an established session keeps serving a cipher
		// through rekeys (`Cipher()`), so this fires only on a narrow race
		// (e.g. the session torn down between enqueue and write). Refuse the
		// write — the item stays queued for resend and the sequence winds down
		// via its own timeouts — rather than ever emitting plaintext.
		return transferWriteDisposition{}, fmt.Errorf(
			"encryption required but no cipher for peer %s (fail-closed; not sent)",
			self.destination.DestinationId,
		)
	}
	if cipher == nil {
		if v := self.log.V(2); v.Enabled() {
			self.log.Infof(
				"[s]%s->%s s(%s) write plaintext %d bytes (forceUnwrapped=%t, session=%t, cipher=nil)\n",
				self.client.ClientTag(),
				self.destination.DestinationId,
				self.destination.StreamId,
				len(transferFrameBytes),
				forceUnwrapped,
				self.session != nil,
			)
		}
		bytes := transferFrameBytes
		if DebugTransferCopyOnWrite {
			bytes = MessagePoolCopy(transferFrameBytes)
			defer MessagePoolReturn(bytes)
		}
		return writeMultiRouteWithCarrier(
			writer,
			self.ctx,
			MessagePoolShareReadOnly(bytes),
			self.sendBufferSettings.WriteTimeout,
			reliableOnly,
		)
	}
	if err := self.verifyPeerCertAgainstContract(sealing); err != nil {
		return transferWriteDisposition{}, err
	}
	ciphertext, err := cipher.Seal(transferFrameBytes)
	if err != nil {
		return transferWriteDisposition{}, fmt.Errorf("outer wrap seal: %w", err)
	}
	if self.session.role == sequenceTlsRoleClient && cipher.ShouldRekey() {
		// bound the number of messages sealed under one AEAD key (see
		// sequenceCipherMaxSeals); non-disruptive, established cipher keeps
		// serving until the new epoch's handshake completes
		self.session.restartHandshake()
	}
	// Carry the wrapping session's role + companion as the destination's
	// decrypt hint; the destination routes to its complement role / matching
	// companion session.
	wrapped, err := buildEncryptedOuterFrameBytes(path, ciphertext, self.session.role.toProtobuf(), self.session.companion)
	if err != nil {
		return transferWriteDisposition{}, fmt.Errorf("outer wrap marshal: %w", err)
	}
	if v := self.log.V(2); v.Enabled() {
		self.log.Infof(
			"[s]%s->%s s(%s) write wrapped %d -> %d bytes\n",
			self.client.ClientTag(),
			self.destination.DestinationId,
			self.destination.StreamId,
			len(transferFrameBytes), len(wrapped),
		)
	}
	defer MessagePoolReturn(wrapped)
	return writeMultiRouteWithCarrier(
		writer,
		self.ctx,
		MessagePoolShareReadOnly(wrapped),
		self.sendBufferSettings.WriteTimeout,
		reliableOnly,
	)
}

// writeMultiRouteWithCarrier consumes transferFrameBytes on every path, which
// is the same contract MultiRouteSelector.Write documents: on failure the
// frame has already gone back to the message pool. Callers must never return
// it themselves, or the buffer is freed twice and the pool hands live bytes to
// a second flow.
func writeMultiRouteWithCarrier(
	writer MultiRouteWriter,
	ctx context.Context,
	transferFrameBytes []byte,
	timeout time.Duration,
	reliableOnly bool,
) (transferWriteDisposition, error) {
	if reliableOnly {
		reliableWriter, ok := writer.(transferReliableOnlyMultiRouteWriter)
		if !ok {
			// The only failure that happens before a writer takes the frame,
			// so this is the only place the frame is ours to return.
			MessagePoolReturn(transferFrameBytes)
			return transferWriteDisposition{}, fmt.Errorf("reliableOnly requested but writer %T does not support it", writer)
		}
		success, disposition, err := reliableWriter.writeDetailedReliableOnly(
			ctx,
			transferFrameBytes,
			timeout,
		)
		if err != nil {
			return transferWriteDisposition{}, err
		}
		if !success {
			return transferWriteDisposition{}, errTransferRouteWriteTimeout
		}
		if disposition.transportType == "" {
			disposition.transportType = TransportTypeUnknown
		}
		return disposition, nil
	}
	if carrierWriter, ok := writer.(transferCarrierMultiRouteWriter); ok {
		success, disposition, err := carrierWriter.writeDetailedWithCarrier(
			ctx,
			transferFrameBytes,
			timeout,
		)
		if err != nil {
			return transferWriteDisposition{}, err
		}
		if !success {
			return transferWriteDisposition{}, errTransferRouteWriteTimeout
		}
		if disposition.transportType == "" {
			disposition.transportType = TransportTypeUnknown
		}
		return disposition, nil
	}
	if transportWriter, ok := writer.(TransportMultiRouteWriter); ok {
		success, transportType, err := transportWriter.WriteDetailedWithTransport(
			ctx,
			transferFrameBytes,
			timeout,
		)
		if err != nil {
			return transferWriteDisposition{}, err
		}
		if !success {
			return transferWriteDisposition{}, errTransferRouteWriteTimeout
		}
		if transportType == "" {
			transportType = TransportTypeUnknown
		}
		return transferWriteDisposition{transportType: transportType}, nil
	}
	return transferWriteDisposition{transportType: TransportTypeUnknown}, writer.Write(ctx, transferFrameBytes, timeout)
}

func writeAckMultiRoute(
	writer MultiRouteWriter,
	ctx context.Context,
	transferFrameBytes []byte,
	timeout time.Duration,
) error {
	if reliableWriter, ok := writer.(transferReliableOnlyMultiRouteWriter); ok {
		// writeDetailedReliableOnly returns the frame to the pool on every
		// failure, so returning it here too would free it twice.
		success, _, err := reliableWriter.writeDetailedReliableOnly(ctx, transferFrameBytes, timeout)
		if err != nil {
			return err
		}
		if !success {
			return errTransferRouteWriteTimeout
		}
		return nil
	}
	return writer.Write(ctx, transferFrameBytes, timeout)
}

// verifyPeerCertAgainstContract checks (and caches) that the peer's TLS cert
// matches a chain the destination committed to in some contract this session
// has seen. The trusted set is maintained by `AddTrustedPeerCertChain` (from
// `setContract`); every cert the peer has published is acceptable, so rotation
// is tolerated without breaking in-flight sessions. Skipped when:
//
//   - this is a companion-mode reply: the companion sender re-uses the session
//     cipher established by the original direction's handshake.
//   - the trusted set is empty (no contract seen, or all carried an empty
//     `ProvideTlsCertificate`): skip without latching, so a later contract with
//     a cert re-arms verification.
//
// A match is cached on the epoch whose cipher seals this frame.
func (self *SendSequence) verifyPeerCertAgainstContract(sealing sealingEpochState) error {
	if self.session == nil {
		return nil
	}
	if self.companionContract {
		self.log.V(1).Infof(
			"[s]%s->%s s(%s) companion reply: reusing per-peer session cipher; skipping cert verification\n",
			self.client.ClientTag(),
			self.destination.DestinationId,
			self.destination.StreamId,
		)
		return nil
	}
	if sealing.certVerified || sealing.noCommitment {
		return nil
	}
	expected := self.session.trustedPeerCertSnapshot()
	// V(2) diagnostic: verify against the established epoch (whose cipher seals
	// this frame), not the in-flight currentEpoch() whose ConnectionState() blocks
	// on the running handshake. Logged so reaching this path (trusted set armed) is
	// observable.
	self.log.V(2).Infof(
		"[s][cert-verify]%s->%s s(%s) verifying established-epoch peer certs (non-blocking); trustedSet=%d companion=%t\n",
		self.client.ClientTag(),
		self.destination.DestinationId,
		self.destination.StreamId,
		len(expected),
		self.companionContract,
	)
	peerCerts := peerCertificatesOfEpoch(self.session.client.log, sealing.epoch)
	ok, err := verifyPeerCertificateAgainstContract(peerCerts, expected)
	if err != nil {
		self.log.Errorf(
			"[s]%s->%s s(%s) sequence TLS cert verification failed: %s (peer presented %d cert(s); trusted set has %d)\n",
			self.client.ClientTag(),
			self.destination.DestinationId,
			self.destination.StreamId,
			err,
			len(peerCerts),
			len(expected),
		)
		return fmt.Errorf("sequence TLS cert verification failed: %w", err)
	}
	if !ok {
		self.log.Errorf(
			"[s]%s->%s s(%s) sequence TLS cert mismatch (peer presented %d cert(s); trusted set has %d)\n",
			self.client.ClientTag(),
			self.destination.DestinationId,
			self.destination.StreamId,
			len(peerCerts),
			len(expected),
		)
		return errors.New("sequence TLS cert verification failed")
	}
	if hook := self.session.beforeCertVerifiedMarkForTest; hook != nil {
		hook()
	}
	self.session.markCertVerifiedForEpoch(sealing.epoch)
	return nil
}

func (self *SendSequence) openContractMultiRouteWriter() MultiRouteWriter {
	var destination TransferPath
	if self.sendContract == nil {
		destination = self.destination
	} else {
		destination = self.sendContract.path.DestinationMask()
	}
	if self.contractMultiRouteWriter == nil || self.contractMultiRouteWriterDestination != destination {
		if self.contractMultiRouteWriter != nil {
			self.client.RouteManager().CloseMultiRouteWriter(self.contractMultiRouteWriter)
		}
		self.contractMultiRouteWriter = self.client.RouteManager().OpenMultiRouteWriter(destination)
		self.contractMultiRouteWriterDestination = destination

		// associate the destination with this sequence to receive acks
		self.sendBuffer.AssociateDestination(self, destination.LocalMask())
	}
	return self.contractMultiRouteWriter
}

func (self *SendSequence) closeContractMultiRouteWriter() {
	if self.contractMultiRouteWriter != nil {
		self.client.RouteManager().CloseMultiRouteWriter(self.contractMultiRouteWriter)
		self.contractMultiRouteWriter = nil
		self.contractMultiRouteWriterDestination = TransferPath{}
	}
}

func (self *SendSequence) Close() {
	self.cancel()

	func() {
		self.packMutex.Lock()
		defer self.packMutex.Unlock()
		close(self.packs)
	}()

	func() {
		self.ackMutex.Lock()
		defer self.ackMutex.Unlock()
		close(self.acks)
	}()

	// drain the channel
	func() {
		for {
			select {
			case sendPack, ok := <-self.packs:
				if !ok {
					return
				}
				safeAck(sendPack.AckCallback, errors.New("Send sequence closed."))
				MessagePoolReturn(sendPack.Frame.MessageBytes)
			default:
				return
			}
		}
	}()
}

func (self *SendSequence) Cancel() {
	self.cancel()
}

type sendRecoveryKind uint8

const (
	sendRecoveryNone sendRecoveryKind = iota
	sendRecoveryCarrierChange
	sendRecoverySelectiveGap
	sendRecoveryAckTailProbe
	sendRecoveryCumulativeProbe
	sendRecoveryContractMissing
)

type sendItem struct {
	transferItem

	contractId         *Id
	head               bool
	hasContractFrame   bool
	sendTime           time.Time
	resendTime         time.Time
	sendCount          int
	transferFrameBytes []byte
	ackCallback        AckFunction
	// forceUnwrapped pins this item to plaintext on every (re)send, so the
	// outer wrap is skipped even if the per-peer cipher becomes available
	// between the initial send and a retransmit.
	forceUnwrapped bool
	// contractControl marks an item that carries only a contract.
	contractControl bool
	// retainAfterAckTimeout keeps this item resending past the ack deadline.
	// Set for provider TCP return bytes whose only recoverable copy is in the
	// resend queue; dropping them at the ack deadline would lose the bytes
	// permanently.
	retainAfterAckTimeout bool
	// retainedCharge is exactly what was added to the sequence's retained-byte
	// budget when this item was admitted as retained, so exactly that is released
	// later. The wire frame can change size (a head rewrite) and is larger than the
	// payload, so releasing a recomputed size drifts the budget negative and
	// loosens the cap.
	retainedCharge   ByteCount
	retainedReleased bool
	// backstopDeadline is the absolute time after which a retained item is
	// force-dropped even without a flow-teardown signal. Set to sendTime +
	// 10*AckTimeout at creation. Prevents indefinite queue occupancy on dead
	// flows where the teardown signal never arrives.
	backstopDeadline time.Time

	// carrierChanged is set once a write of this item lands on a route other
	// than the one its previous write used. Such an item cannot speak for
	// either lane: whichever copy arrives first is the one acknowledged, so a
	// per-route reading of its silence would attribute one lane's delay to
	// the other.
	carrierChanged bool
	// carrierRoute is the route of the newest successful write, any carrier.
	// Nil until the item has been written. It is the key of the per-route
	// acknowledgement table, which only exists while
	// ReliableLaneProvenRecovery is on.
	carrierRoute Route

	unreliableCarrierObserved     bool
	reliableCarrierObserved       bool
	reliableRoute                 Route
	hybridReliableCarrierObserved bool
	unreliableFlightTracked       bool
	unreliableFlowReserve         bool
	schedulingKey                 sendSchedulingKey
	ackTimeout                    time.Duration
	selectiveAcked                bool
	recoveryKind                  sendRecoveryKind
	selectiveGapRecovered         bool
	gapFollowupScheduled          bool
	ackTailProbeCount             int
	promotedHead                  bool
}

func (self *sendItem) MessageByteCount() ByteCount {
	if len(self.transferFrameBytes) > 0 {
		return ByteCount(len(self.transferFrameBytes))
	}
	return self.messageByteCount
}

// Send queues use the encoded frame length for both their per-sequence limit
// and their shared resend budget. transferItem.QueueByteCount cannot delegate
// to this type's MessageByteCount through the embedded receiver, so implement
// the retained-accounting method explicitly instead of silently charging the
// base transferItem's (unused) messageByteCount field.
func (self *sendItem) QueueByteCount() ByteCount {
	return self.MessageByteCount()
}

func (self *sendItem) messagePoolReturn() {
	MessagePoolReturn(self.transferFrameBytes)
}

// a send event queue which is the union of:
// - resend times
// - ack timeouts
type resendQueue = transferQueue[*sendItem]

func newResendQueue(budget *TransferMemoryBudget, minByteCount ByteCount) *resendQueue {
	q := newTransferQueue[*sendItem](func(a *sendItem, b *sendItem) int {
		if a.resendTime.Before(b.resendTime) {
			return -1
		} else if b.resendTime.Before(a.resendTime) {
			return 1
		} else {
			return 0
		}
	})
	q.setBudget(budget, minByteCount)
	return q
}

// ReceiveHoldPolicyKind decides what a full receive hold does with an
// arrival that is earlier than what it holds (ported from upstream
// 609cb1b6, upstream connect THROUGHPUTFIX §37.20).
type ReceiveHoldPolicyKind int

const (
	// Keep the hold sequence-earliest by evicting the latest held item, and
	// acknowledge a held item only once it can no longer be evicted. The
	// default: an evicted item below the commit boundary is never
	// acknowledged, so its removal costs the sender a resend rather than a
	// withdrawal of a selective acknowledgement it is already leasing for
	// SelectiveAckTimeout.
	ReceiveHoldCommittedPrefix ReceiveHoldPolicyKind = iota
	// Evict the latest held item and acknowledge on admission. Kept as an
	// arm for comparison: an evicted item was already acknowledged, so its
	// removal is a withdrawal the sender learns of only from an
	// acknowledgement-tail probe or the SelectiveAckTimeout lease.
	ReceiveHoldEvict
	// Refuse the arrival and never evict. Truthful, and it starves at high
	// overrun because the only way a full hold empties is the head draining
	// its contiguous prefix, and a middle gap that would extend that prefix
	// is refused.
	ReceiveHoldRefuse
)

const (
	peerSlotLimitMin     = 4096
	peerSlotLimitMax     = 32768
	peerSlotBytesPerSlot = 1 << 20 // 1 MiB per peer slot
)

// peerSlotLimitForRAM computes the per-process peer slot bound from available
// memory, allowing one slot per MiB clamped to [4096, 32768]. Unknown or
// nonpositive memory readings fall back to the 4096 floor.
func peerSlotLimitForRAM(ramBytes int64, known bool) int {
	if !known || ramBytes <= 0 {
		return peerSlotLimitMin
	}
	slots := ramBytes / peerSlotBytesPerSlot
	if slots < peerSlotLimitMin {
		return peerSlotLimitMin
	}
	if slots > peerSlotLimitMax {
		return peerSlotLimitMax
	}
	return int(slots)
}

var (
	defaultPeerSlotLimitOnce  sync.Once
	defaultPeerSlotLimitValue int
)

// defaultPeerSlotLimit caches the memory-scaled peer slot bound for the
// process, reading the effective RAM limit once via EffectiveRAMLimitKnown.
func defaultPeerSlotLimit() int {
	defaultPeerSlotLimitOnce.Do(func() {
		ramBytes, known := EffectiveRAMLimitKnown()
		defaultPeerSlotLimitValue = peerSlotLimitForRAM(ramBytes, known)
	})
	return defaultPeerSlotLimitValue
}

type ReceiveBufferSettings struct {
	// Live ordinary peer workers, including retiring generations. A nonpositive
	// value uses the memory-scaled default. Platform control can still close or repair peers.
	MaxPeerSequenceCount int
	GapTimeout           time.Duration
	IdleTimeout          time.Duration

	SequenceBufferSize int
	// AckBufferSize int

	AckCompressTimeout time.Duration
	// Selective acks pending above the head in one compression interval that
	// end the wait early (a hole the sender can prove), and enable the early
	// wake on a head ack that advances past selectively acked items (a hole
	// filled, including the first head after a missing opening item). Should
	// match the sender's SelectiveAckGapThreshold. Each of the two reasons
	// ends at most one wait per AckCompressTimeout, measured from the early
	// write it caused. A wake inside that interval leaves its acks to the
	// timer. Zero keeps the fixed compression interval.
	AckGapWakeSelectiveCount int

	beforeAckCompressWaitForTest func(receiveSequenceId)
	afterAckWriteForTest         func(receiveSequenceId)

	MinMessageByteCount ByteCount

	// min number of resends before checking abuse
	// ResendAbuseThreshold int
	// max legit fraction of sends that are resends
	// ResendAbuseMultiple float64

	MaxPeerAuditDuration time.Duration

	WriteTimeout time.Duration

	ReceiveQueueMaxByteCount ByteCount
	ReceiveQueueMinByteCount ByteCount
	ReceiveQueueBudget       *TransferMemoryBudget
	// PackQueueRetainedByteAccounting charges PackQueueBudget for pooled outer
	// and decoded message roots plus the decoded owner envelope rather than
	// payload bytes alone. This tree has no PackQueueBudget yet, so the flag is
	// carried unused and false: it is the settings half of the pin's pack
	// handoff accounting, whose charging path lands with the retained-owner
	// envelope.
	PackQueueRetainedByteAccounting bool
	// ReceiveQueueRetainedByteAccounting charges the shared queue budget for
	// carrier/frame backing classes plus the decoded owner rather than payload
	// bytes alone. Per-sequence ReceiveQueueMaxByteCount remains a logical
	// payload window. Off preserves the historical per-byte reserve path; a
	// parented ReceiveQueueBudget forces it on in NewReceiveSequence.
	ReceiveQueueRetainedByteAccounting bool

	// Positive: the attached RX budget's term of the advertisement follows
	// its root's live limit (the sdk's memory brake or a measured reserve),
	// scaled by the root's total over its nominal total, but never below this
	// many bytes. A root limit below its nominal total then slows the peers
	// rather than refusing what they send: a full-speed transfer holds about
	// the RX leaf's backing, and a root below the leaf refused those packets
	// at physical admission while the window still promised them. Arrivals
	// are never judged against the advertisement, so data already sent under
	// a larger one is admitted as physical capacity allows.
	//
	// A sender admits a message while its unacknowledged bytes are below the
	// advertisement, so a positive floor always admits one message to a
	// sender with nothing outstanding, and its acknowledgement carries the
	// window back. The default, 16 KiB, is above one complete H1 Pack.
	// Nonpositive: the advertisement ignores the root, as before.
	AdvertisedReceiveWindowRootFloorByteCount ByteCount

	// H1PackHandoffTimeout applies bounded reader backpressure only after an
	// unclassified legacy H1 handoff is full. A positive value is a total wait
	// bound, not a per-retry delay. A negative value waits until capacity or
	// sequence/client cancellation, extending an already-reliable H1 stream's
	// backpressure without enlarging the channel. Zero keeps nonblocking loss.
	H1PackHandoffTimeout time.Duration
	// ReliablePackHandoffTimeout applies to an exact route explicitly
	// published as reliable (H1, H3/DNS QUIC stream, SCTP, or a framed server
	// exchange). A negative value waits for capacity or cancellation without
	// enlarging the queue. Zero keeps nonblocking behaviour for explicitly
	// customized settings.
	//
	// The selector that reads it, packHandoffTimeout, is carried here with the
	// pin's placement and default. This tree's receive path still selects its
	// handoff wait with ClientSettings.BufferTimeout, so wiring this value in
	// is a separate decision: a negative default would replace that existing
	// positive bound with an unbounded wait on reliable lanes. A negative value
	// must not become the default until the receive path is wired to this value
	// deliberately.
	ReliablePackHandoffTimeout time.Duration

	// ReceiveHoldPolicy decides what a full hold does with an arrival that
	// is earlier than what it holds (upstream connect THROUGHPUTFIX §37.20, ported from
	// upstream 609cb1b6). Defaults to ReceiveHoldCommittedPrefix (the zero
	// value).
	ReceiveHoldPolicy ReceiveHoldPolicyKind

	// whether to allow nacks without a contract_id
	AllowLegacyNack bool

	MaxOpenReceiveContract int

	ProtocolVersion int
}

// packHandoffTimeout selects the bounded reader backpressure for one inbound
// Pack. An exact route that publishes its reliability decides on its own; an
// unclassified legacy H1 stream falls back to its transport type; anything
// else stays nonblocking. A negative value is a wait until capacity or
// cancellation, zero is nonblocking loss, and a positive value is one total
// wait bound.
func (self *ReceiveBufferSettings) packHandoffTimeout(
	transportType TransportType,
	reliabilities ...CarrierReliability,
) time.Duration {
	if self == nil {
		return 0
	}
	if 0 < len(reliabilities) {
		switch reliabilities[0] {
		case CarrierReliabilityReliable:
			return self.ReliablePackHandoffTimeout
		case CarrierReliabilityUnreliable:
			return 0
		}
	}
	if transportType == TransportTypeH1 {
		return self.H1PackHandoffTimeout
	}
	return 0
}

type receiveSequenceId struct {
	Source     TransferPath
	SequenceId Id
	// EncryptionRole separates the inbound streams that map to our server
	// session (normal peer data — the default) from those that map to our
	// client session (the peer's EncryptedControl carrier + server replies).
	// SequenceId alone is already unique; the role makes the owning session
	// explicit and keys the per-role head tracking.
	EncryptionRole sequenceTlsRole
	// EncryptionCompanion separates the inbound streams owned by the companion
	// session from those owned by the regular session of the same role, so a
	// peer running both modes maps each stream to the right per-peer session.
	EncryptionCompanion bool
}

// receiveSequenceHeadKey identifies the head (newest) receive sequence for a
// given (source, companion, role). Supersession — drop-older / upgrade-newer
// by SequenceId — happens within a single (source, companion, role): the
// peer's client and server streams, and its companion and regular streams,
// reform independently, so they must not supersede each other.
type receiveSequenceHeadKey struct {
	Source              TransferPath
	EncryptionRole      sequenceTlsRole
	EncryptionCompanion bool
}

var receiveHeadMismatchThrottle = newLogThrottle(time.Minute)

func logReceiveHeadMismatch(log Logger, throttle *logThrottle, now time.Time, pack *ReceivePack) {
	if v := log.V(1); v.Enabled() {
		if allowed, suppressed := throttle.Allow(now); allowed {
			v.Infof("[r]drop pack with mismatched sequence head %s (%s %s c=%t, %d suppressed)\n",
				pack.SequenceId, pack.Source, pack.EncryptionRole, pack.EncryptionCompanion, suppressed)
		}
	}
}

type ReceiveBuffer struct {
	ctx    context.Context
	client *Client
	log    Logger

	receiveBufferSettings *ReceiveBufferSettings

	mutex sync.Mutex
	// the head receive sequences
	// source id -> receive sequence
	// Retiring ordinary workers count until exit; replacements can temporarily
	// put the count above the limit while those workers exit.
	liveOrdinaryWorkers    int
	receiveSequences       map[receiveSequenceId]*ReceiveSequence
	headReceiveSequenceIds map[receiveSequenceHeadKey]receiveSequenceId
	// Close, Cancel and Flush count here under the mutex. A replacement that
	// waits without the mutex compares the count afterwards and drops its pack
	// when it changed, because those calls could not see the pending replacement.
	cancelEpoch uint64
}

func NewReceiveBuffer(ctx context.Context,
	client *Client,
	receiveBufferSettings *ReceiveBufferSettings) *ReceiveBuffer {
	return &ReceiveBuffer{
		ctx:                    ctx,
		client:                 client,
		log:                    client.log,
		receiveBufferSettings:  receiveBufferSettings,
		receiveSequences:       map[receiveSequenceId]*ReceiveSequence{},
		headReceiveSequenceIds: map[receiveSequenceHeadKey]receiveSequenceId{},
	}
}

// Pack routes an inbound pack to the receive sequence keyed by its source,
// sequence id, encryption role, and encryption companion, creating the
// sequence if none exists. A newer sequence version cancels the previous
// head sequence and waits for it to exit before starting the replacement,
// so deliveries stay ordered across sequence versions. On success the
// pack's frame bytes are owned by the sequence (or already returned to the
// pool for a superseded pack); on failure the caller retains ownership.
func (self *ReceiveBuffer) Pack(receivePack *ReceivePack, timeout time.Duration) (bool, error) {
	owned, _, err := self.pack(receivePack, timeout)
	return owned, err
}

// pack reports buffer ownership separately from sequence admission. A pack
// discarded before handoff (such as an older sequence or head mismatch) has
// already returned its frame bytes to the pool, so owned is true while
// admitted is false.
func (self *ReceiveBuffer) pack(receivePack *ReceivePack, timeout time.Duration) (owned bool, admitted bool, err error) {
	receiveSequenceId := receiveSequenceId{
		Source:              receivePack.Source,
		SequenceId:          receivePack.SequenceId,
		EncryptionRole:      receivePack.EncryptionRole,
		EncryptionCompanion: receivePack.EncryptionCompanion,
	}
	// Head/supersession is tracked per (source, companion, role): the peer's
	// client and server streams, and its companion and regular streams, reform
	// independently and must not supersede each other.
	headKey := receiveSequenceHeadKey{
		Source:              receiveSequenceId.Source,
		EncryptionRole:      receiveSequenceId.EncryptionRole,
		EncryptionCompanion: receiveSequenceId.EncryptionCompanion,
	}

	initReceiveSequence := func(skip *ReceiveSequence) *ReceiveSequence {
		self.mutex.Lock()
		mismatch := false
		defer func() {
			self.mutex.Unlock()
			if mismatch {
				logReceiveHeadMismatch(self.log, receiveHeadMismatchThrottle, time.Now(), receivePack)
			}
		}()

		// A peer that replaces its own sequence keeps its slot. The replaced worker
		// still counts until it exits, so a replacement is not refused by the cap
		// alone. Replacements are refused once retiring workers double the limit.
		// The flag stays set when the lock is released to wait for the old sequence
		// below, so another peer that takes the freed slot does not cost this peer
		// its own.
		replacing := false
		for {
			receiveSequence, ok := self.receiveSequences[receiveSequenceId]
			if ok {
				replacing = true
				if skip == nil || skip != receiveSequence {
					return receiveSequence
				} else {
					receiveSequence.Cancel()
					// delete(self.receiveSequences, receiveSequenceId)
					// delete(self.headSequenceIds, headKey)
					if receiveSequence.replacementPending {
						// A newer generation waits for this sequence to exit. This is a
						// late pack of the replaced generation. Opening a second worker
						// for it would let the newer generation start before the original
						// callback returns. The sender resends, and the resend is dropped
						// as older once the newer generation is installed.
						MessagePoolReturn(receivePack.TransferFrameBytes)
						return nil
					}
				}
				if headReceiveSequenceId := self.headReceiveSequenceIds[headKey]; headReceiveSequenceId != receiveSequenceId {
					// The head index disagrees with the live sequence; drop the pack.
					mismatch = true
					MessagePoolReturn(receivePack.TransferFrameBytes)
					return nil
				}
			} else if headReceiveSequenceId, ok := self.headReceiveSequenceIds[headKey]; ok {
				if receivePack.SequenceId.LessThan(headReceiveSequenceId.SequenceId) {
					// drop older sequences for source
					// this case happens when a client closes a sequence, then opens a new one,
					// before messages from the first are received
					if v := self.log.V(2); v.Enabled() {
						v.Infof("[r]drop older sequence %s < %s\n", receivePack.SequenceId, headReceiveSequenceId.SequenceId)
					}
					MessagePoolReturn(receivePack.TransferFrameBytes)
					return nil
				} else {
					// newer sequence for source
					if headReceiveSequenceId.SequenceId == receivePack.SequenceId {
						// The id has no live sequence (looked up above), so an index naming
						// it is stale. Heal it and open the sequence, instead of panicking
						// the receive loop.
						delete(self.headReceiveSequenceIds, headKey)
					} else {
						if v := self.log.V(2); v.Enabled() {
							v.Infof("[r]upgrade older sequence %s < %s\n", headReceiveSequenceId.SequenceId, receivePack.SequenceId)
						}
						headReceiveSequence := self.receiveSequences[headReceiveSequenceId]
						if headReceiveSequence != nil {
							headReceiveSequence.Cancel()
							replacing = true
							// wait for exit to ensure receives are correctly ordered across sequence versions
							if !headReceiveSequence.exited() {
								// The old run loop calls receive callbacks, and a callback can call
								// a method of this buffer that takes the mutex (Close, Cancel,
								// Flush or ReceiveQueueSizeAndMessageTypes). Wait without the
								// mutex, then decide again from the current state, because the
								// sequences can change while it is released.
								cancelEpoch := self.cancelEpoch
								headReceiveSequence.replacementPending = true
								self.mutex.Unlock()
								headReceiveSequence.WaitForExit()
								self.mutex.Lock()
								headReceiveSequence.replacementPending = false
								if self.cancelEpoch != cancelEpoch {
									// A Close, Cancel or Flush ran while the mutex was free. It cancelled the
									// sequences it could see, so do not open the replacement. The sender keeps
									// the pack until it is acked.
									self.client.recordReceivePackHandoffDrop(receivePack.MessageByteCount)
									MessagePoolReturn(receivePack.TransferFrameBytes)
									return nil
								}
								continue
							}
							delete(self.receiveSequences, headReceiveSequenceId)
						} else {
							delete(self.headReceiveSequenceIds, headKey)
						}
					}
				}
			}

			limit := defaultPeerSlotLimit()
			if self.receiveBufferSettings != nil && self.receiveBufferSettings.MaxPeerSequenceCount > 0 {
				limit = self.receiveBufferSettings.MaxPeerSequenceCount
			}
			if !headKey.Source.IsControlSource() &&
				(self.liveOrdinaryWorkers >= 2*limit || (!replacing && self.liveOrdinaryWorkers >= limit)) {
				self.client.recordReceivePackHandoffDrop(receivePack.MessageByteCount)
				MessagePoolReturn(receivePack.TransferFrameBytes)
				return nil
			}

			if v := self.log.V(2); v.Enabled() {
				v.Infof("[r]new sequence %s\n", receivePack.SequenceId)
			}

			receiveSequence = NewReceiveSequence(
				self.ctx,
				self.client,
				receivePack.Source,
				receivePack.SequenceId,
				receivePack.EncryptionRole,
				receivePack.EncryptionCompanion,
				self.receiveBufferSettings,
			)
			if receiveSequence.session == nil && receiveSequence.ctx.Err() != nil {
				receiveSequence.receiveQueue.Clear()
				// A replaced head sequence is already gone, so do not leave the head
				// index naming it.
				if headId, ok := self.headReceiveSequenceIds[headKey]; ok {
					if _, live := self.receiveSequences[headId]; !live {
						delete(self.headReceiveSequenceIds, headKey)
					}
				}
				self.client.recordReceivePackHandoffDrop(receivePack.MessageByteCount)
				MessagePoolReturn(receivePack.TransferFrameBytes)
				return nil
			}
			self.receiveSequences[receiveSequenceId] = receiveSequence
			self.headReceiveSequenceIds[headKey] = receiveSequenceId
			ordinary := !headKey.Source.IsControlSource()
			if ordinary {
				self.liveOrdinaryWorkers++
			}
			go HandleError(func() {
				defer func() {
					self.mutex.Lock()
					defer self.mutex.Unlock()
					receiveSequence.Close()
					if ordinary {
						self.liveOrdinaryWorkers--
					}
					// clean up
					if receiveSequence == self.receiveSequences[receiveSequenceId] {
						delete(self.receiveSequences, receiveSequenceId)
						// `headKey`/`receiveSequenceId` are values (no pointer to receivePack)
						delete(self.headReceiveSequenceIds, headKey)
					}
				}()
				receiveSequence.Run()
			})
			return receiveSequence
		}
	}

	var receiveSequence *ReceiveSequence
	var success bool
	for i := 0; i < 2; i += 1 {
		select {
		case <-self.ctx.Done():
			return false, false, errors.New("Done.")
		default:
		}
		receiveSequence = initReceiveSequence(receiveSequence)
		if receiveSequence == nil {
			// drop: initReceiveSequence already returned the frame bytes
			return true, false, nil
		}
		if success, err = receiveSequence.Pack(receivePack, timeout); err == nil {
			return success, success, nil
		}
		// sequence closed
	}
	return success, false, err
}

func (self *ReceiveBuffer) ReceiveQueueSizeAndMessageTypes(source TransferPath, sequenceId Id) (int, ByteCount, []protocol.MessageType) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	// SequenceId already uniquely identifies the sequence; the caller does not
	// know the encryption role or companion, so check every per-(role,companion)
	// key.
	for _, role := range []sequenceTlsRole{sequenceTlsRoleClient, sequenceTlsRoleServer} {
		for _, companion := range []bool{false, true} {
			receiveSequenceId := receiveSequenceId{
				Source:              source,
				SequenceId:          sequenceId,
				EncryptionRole:      role,
				EncryptionCompanion: companion,
			}
			if receiveSequence, ok := self.receiveSequences[receiveSequenceId]; ok {
				return receiveSequence.ReceiveQueueSizeAndMessageTypes()
			}
		}
	}
	return 0, 0, nil
}

func (self *ReceiveBuffer) Close() {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.cancelEpoch += 1

	// cancel all open sequences
	// the control of the sequence will close it
	for _, receiveSequence := range self.receiveSequences {
		receiveSequence.Cancel()
	}
}

func (self *ReceiveBuffer) Cancel() {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.cancelEpoch += 1

	// cancel all open sequences
	for _, receiveSequence := range self.receiveSequences {
		receiveSequence.Cancel()
	}
}

func (self *ReceiveBuffer) Flush() {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.cancelEpoch += 1

	// cancel all open sequences
	for _, receiveSequence := range self.receiveSequences {
		// if !receiveSequenceId.Source.IsControlSource() {
		receiveSequence.Cancel()
		// }
	}
}

type ReceiveSequence struct {
	ctx    context.Context
	cancel context.CancelFunc

	client *Client
	log    Logger

	source     TransferPath
	sequenceId Id
	// replacementPending is set while a newer generation waits for this sequence
	// to exit without the buffer mutex. It is read and written under that mutex.
	replacementPending bool
	// encryptionRole is the local per-peer session role that owns this
	// inbound stream (complement of the sender's role): server for normal
	// peer data (the default), client for the peer's EncryptedControl
	// carrier + server replies.
	encryptionRole sequenceTlsRole
	// encryptionCompanion is the per-peer session identity companion that owns
	// this inbound stream (not complemented); with encryptionRole it selects
	// which session the sequence holds.
	encryptionCompanion bool

	receiveBufferSettings *ReceiveBufferSettings

	openReceiveContracts map[Id]*sequenceContract
	receiveContract      *sequenceContract

	packMutex sync.Mutex
	packs     chan *ReceivePack

	receiveQueue       *receiveQueue
	nextSequenceNumber uint64

	// the largest message the hold has taken, the conservative estimate of
	// what a missing item below the commit boundary would cost
	// (committed-prefix hold policy, ported from upstream 609cb1b6).
	maxHeldByteCount ByteCount
	// reused by commitHeldPrefix so walking the hold in order allocates
	// nothing per arrival.
	heldScratch []*receiveItem

	idleCondition *IdleCondition

	peerAudit *SequencePeerAudit

	ackWindow *sequenceAckWindow

	exit chan struct{}

	// session is the per-peer TLS session that decrypts this inbound stream,
	// of role `encryptionRole` (the complement of the sender's role).
	// Acquired from the `EncryptionSessionManager` at construction without
	// starting a handshake — a ReceiveSequence follows the peer's handshake,
	// it never initiates one. Holding it keeps the session (and its cipher)
	// alive for the stream's lifetime; released when the sequence terminates.
	// Nil when encryption is disabled or this is control-plane traffic.

	session *peerEncryptionSession
}

func (self *ReceiveSequence) id() receiveSequenceId {
	return receiveSequenceId{
		Source:         self.source,
		SequenceId:     self.sequenceId,
		EncryptionRole: self.encryptionRole,
	}
}

func NewReceiveSequence(
	ctx context.Context,
	client *Client,
	source TransferPath,
	sequenceId Id,
	encryptionRole sequenceTlsRole,
	encryptionCompanion bool,
	receiveBufferSettings *ReceiveBufferSettings) *ReceiveSequence {
	cancelCtx, cancel := context.WithCancel(ctx)
	if receiveBufferSettings.ReceiveQueueBudget != nil &&
		receiveBufferSettings.ReceiveQueueBudget.Parent() != nil &&
		!receiveBufferSettings.ReceiveQueueRetainedByteAccounting {
		// Same rule as the send side: a composed budget selects exact item
		// ownership, so a settings copy that forgets the flag cannot fall back
		// to an uncharged per-flow floor.
		copy := *receiveBufferSettings
		copy.ReceiveQueueRetainedByteAccounting = true
		receiveBufferSettings = &copy
	}
	seq := &ReceiveSequence{
		ctx:                   cancelCtx,
		cancel:                cancel,
		client:                client,
		log:                   client.log,
		source:                source,
		sequenceId:            sequenceId,
		encryptionRole:        encryptionRole,
		encryptionCompanion:   encryptionCompanion,
		receiveBufferSettings: receiveBufferSettings,
		openReceiveContracts:  map[Id]*sequenceContract{},
		receiveContract:       nil,
		packs:                 make(chan *ReceivePack, receiveBufferSettings.SequenceBufferSize),
		receiveQueue:          newReceiveQueue(receiveBufferSettings.ReceiveQueueBudget, receiveBufferSettings.ReceiveQueueMinByteCount),
		nextSequenceNumber:    0,
		idleCondition:         NewIdleCondition(),
		ackWindow:             newSequenceAckWindowWithGapWake(receiveBufferSettings.AckGapWakeSelectiveCount),
		exit:                  make(chan struct{}),
	}
	if receiveBufferSettings.ReceiveQueueRetainedByteAccounting {
		seq.receiveQueue.setLifetimeBudget()
	}
	// Never encrypt control-plane traffic. A ReceiveSequence's data source is
	// the peer (source.SourceId) and its destination is always this client
	// (client.ClientId()); when `ReceiveNoSession` holds for either endpoint,
	// no session is acquired and inbound traffic is taken in plaintext.
	if client != nil && client.encryptionSessionManager != nil &&
		!client.encryptionSessionManager.ReceiveNoSession(source.SourceId) {
		seq.session = client.encryptionSessionManager.Acquire(source.SourceId, encryptionRole, encryptionCompanion)
		if seq.session == nil && client.encryptionSessionManager.settings.Mode != EncryptionModeOff {
			seq.cancel()
		}
	}
	return seq
}

func (self *ReceiveSequence) ReceiveQueueSizeAndMessageTypes() (int, ByteCount, []protocol.MessageType) {
	unpackMessageTypes := func(item *receiveItem) any {
		var messageTypes []protocol.MessageType
		var transferFrame protocol.TransferFrame
		err := proto.Unmarshal(item.transferFrameBytes, &transferFrame)
		if err == nil && transferFrame.Pack != nil {
			for _, frame := range transferFrame.Pack.Frames {
				messageTypes = append(messageTypes, frame.MessageType)
			}
		}
		return messageTypes
	}
	count, byteSize, summary := self.receiveQueue.QueueSizeAndSummary(unpackMessageTypes)
	var messageTypes []protocol.MessageType
	for _, summaryMessageTypes := range summary {
		messageTypes = append(messageTypes, summaryMessageTypes.([]protocol.MessageType)...)
	}
	return count, byteSize, messageTypes
}

// success, error
func (self *ReceiveSequence) Pack(receivePack *ReceivePack, timeout time.Duration) (bool, error) {
	self.packMutex.Lock()
	defer self.packMutex.Unlock()

	select {
	case <-self.ctx.Done():
		return false, errors.New("Done.")
	default:
	}

	if !self.idleCondition.UpdateOpen() {
		return false, errors.New("Done.")
	}
	defer self.idleCondition.UpdateClose()

	// Nonblocking attempt first. A ready channel is taken here whether or not
	// the caller asked to wait, so the census below only counts a wait that
	// will actually block, and the selection stays what it was.
	select {
	case <-self.ctx.Done():
		return false, errors.New("Done.")
	case self.packs <- receivePack:
		return true, nil
	default:
	}
	if timeout == 0 {
		if self.client != nil {
			self.client.recordReceivePackHandoffDrop(receivePack.MessageByteCount)
		}
		return false, nil
	}
	if self.client != nil {
		self.client.receivePackHandoffWaitCount.Add(1)
	}
	if timeout < 0 {
		select {
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		case self.packs <- receivePack:
			if self.client != nil {
				self.client.receivePackHandoffWaitSuccess.Add(1)
			}
			return true, nil
		}
	}
	select {
	case <-self.ctx.Done():
		return false, errors.New("Done.")
	case self.packs <- receivePack:
		if self.client != nil {
			self.client.receivePackHandoffWaitSuccess.Add(1)
		}
		return true, nil
	case <-time.After(timeout):
		if self.client != nil {
			self.client.recordReceivePackHandoffDrop(receivePack.MessageByteCount)
		}
		return false, nil
	}
}

// Run is the sequence's main loop, started once per ReceiveSequence by
// ReceiveBuffer.Pack and blocking until the sequence terminates. On exit the
// deferred teardown closes the exit channel last, so WaitForExit returns
// only once teardown has fully completed.
func (self *ReceiveSequence) Run() {
	defer func() {
		if r := recover(); r != nil {
			self.log.Errorf("[r]%s<-%s s(%s) abnormal exit =  %s\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, r)
			panic(r)
		}
	}()
	defer func() {
		self.cancel()

		// close previous contracts and checkpoint the current contract
		for _, receiveContract := range self.openReceiveContracts {
			if self.receiveContract != receiveContract {
				if receiveContract.unackedByteCount != 0 {
					self.log.Infof("[r]%s<-%s s(%s) close contract with unacked =  %d\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, receiveContract.unackedByteCount)
				}
				self.client.ContractManager().CloseContract(
					receiveContract.contractId,
					receiveContract.ackedByteCount,
					receiveContract.unackedByteCount,
				)
			}
		}
		if self.receiveContract != nil {
			// the sender may send again with this contract (set as head)
			// checkpoint the contract but do not close it
			if self.receiveContract.unackedByteCount != 0 {
				self.log.Infof("[r]%s<-%s s(%s) checkpoint contract with unacked =  %d\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, self.receiveContract.unackedByteCount)
			}
			self.client.ContractManager().CheckpointContract(
				self.receiveContract.contractId,
				self.receiveContract.ackedByteCount,
				self.receiveContract.unackedByteCount,
			)
		}

		// drain the buffer
		for _, item := range self.receiveQueue.Clear() {
			self.peerAudit.Update(func(a *PeerAudit) {
				a.discard(item.messageByteCount)
			})
			item.sourceMismatch.rejected()
			// MessagePoolReturn(item.transferFrameBytes)
			item.messagePoolReturn()
		}

		self.peerAudit.Complete()

		if self.session != nil {
			self.session.Release()
		}

		close(self.exit)
	}()

	self.peerAudit = NewSequencePeerAudit(
		self.client,
		self.source,
		self.receiveBufferSettings.MaxPeerAuditDuration,
	)

	// compress and send acks
	go HandleError(func() {
		defer self.cancel()

		multiRouteWriter := self.client.RouteManager().OpenMultiRouteWriter(self.source.Reverse())
		defer self.client.RouteManager().CloseMultiRouteWriter(multiRouteWriter)

		// The receive window the last acknowledgement put to a write carried,
		// which a window update below compares against.
		writtenWindowByteCount := ByteCount(0)
		writtenWindowSet := false
		var lastAck sequenceAck
		hasLastAck := false
		var lastHeadAck sequenceAck
		hasLastHeadAck := false
		writeAck := func(sendAck *sequenceAck) {
			path := self.source.Reverse().AddSource(self.client.ClientId())
			// every Ack states the receive hold capacity, starting with the
			// first: the platform's capability probe classifies a provider as
			// having resizable windows from the first Ack it sees
			receiveWindow := self.receiveWindowAdvertisement()
			// Recorded whether or not the write succeeds: a failed
			// acknowledgement is retried with the window current then,
			// and a window update is not retried in a loop.
			writtenWindowByteCount, writtenWindowSet = receiveWindow, true
			lastAck, hasLastAck = *sendAck, true
			if !sendAck.selective {
				lastHeadAck, hasLastHeadAck = *sendAck, true
			}

			var transferFrameBytes []byte
			if 2 <= self.receiveBufferSettings.ProtocolVersion {
				// hand-rolled marshal of the hot Ack TransferFrame; wire-identical
				// to the proto structs in the legacy branch (see frame_protobuf_test.go).
				saf := sendAckFrame{
					path:                   path,
					messageId:              sendAck.messageId,
					sequenceId:             self.sequenceId,
					selective:              sendAck.selective,
					tag:                    sendAck.tag,
					receiveWindowByteCount: uint64(receiveWindow),
					receiveWindowSet:       true,
				}
				transferFrameBytes = marshalSendAckTransferFrame(&saf)
			} else {
				receiveWindowByteCount := uint64(receiveWindow)
				ack := &protocol.Ack{
					MessageId:              sendAck.messageId.Bytes(),
					SequenceId:             self.sequenceId.Bytes(),
					Selective:              sendAck.selective,
					Tag:                    sendAck.tag,
					ReceiveWindowByteCount: &receiveWindowByteCount,
				}
				ackBytes, _ := ProtoMarshal(ack)
				defer MessagePoolReturn(ackBytes)
				transferFrame := &protocol.TransferFrame{
					TransferPath: path.ToProtobuf(),
					Frame: &protocol.Frame{
						MessageType:  protocol.MessageType_TransferAck,
						MessageBytes: ackBytes,
					},
				}
				transferFrameBytes, _ = ProtoMarshal(transferFrame)
			}
			defer MessagePoolReturn(transferFrameBytes)
			c := func() error {
				// outer-wrap the ack TransferFrame with the per-peer
				// session cipher when available. Mirror the wrap state
				// of the acked pack: if any pack covered by this ack
				// arrived plaintext, send the ack plaintext too — the
				// sender's cipher may not yet be established (it sent
				// plaintext because it had no cipher at send time), so
				// a wrapped ack would be unreadable on arrival.
				var cipher *sequenceCipher
				if self.session != nil && !sendAck.unwrapped {
					cipher = self.session.Cipher()
				}
				if cipher == nil {
					return writeAckMultiRoute(
						multiRouteWriter,
						self.ctx,
						MessagePoolShareReadOnly(transferFrameBytes),
						self.receiveBufferSettings.WriteTimeout,
					)
				}
				ciphertext, sealErr := cipher.Seal(transferFrameBytes)
				if sealErr != nil {
					return fmt.Errorf("ack outer wrap seal: %w", sealErr)
				}
				if self.session.role == sequenceTlsRoleClient && cipher.ShouldRekey() {
					// bound the number of messages sealed under one AEAD key
					// (see sequenceCipherMaxSeals); non-disruptive
					self.session.restartHandshake()
				}
				// Carry our receive session's role + companion as the peer's
				// decrypt hint (it routes to the complement of our role / the
				// matching companion on its side).
				wrapped, marshalErr := buildEncryptedOuterFrameBytes(path, ciphertext, self.session.role.toProtobuf(), self.session.companion)
				if marshalErr != nil {
					return fmt.Errorf("ack outer wrap marshal: %w", marshalErr)
				}
				defer MessagePoolReturn(wrapped)
				return writeAckMultiRoute(
					multiRouteWriter,
					self.ctx,
					MessagePoolShareReadOnly(wrapped),
					self.receiveBufferSettings.WriteTimeout,
				)
			}
			ackWrite := c
			c = func() error {
				err := ackWrite()
				if err == nil {
					recordTransferAckSent(len(transferFrameBytes))
				}
				return err
			}
			if self.log.V(2).Enabled() {
				TraceWithReturn(
					fmt.Sprintf(
						"[r]multi route write (ack %d) %s->%s s(%s)",
						sendAck.sequenceNumber,
						self.client.ClientTag(),
						self.source.SourceId,
						self.source.StreamId,
					),
					c,
				)
			} else {
				err := c()
				if err != nil {
					if ok, suppressed := dropErrLogThrottle.Allow(time.Now()); ok {
						if suppressed > 0 {
							self.log.Infof("[r]drop = %s (%d suppressed)", err, suppressed)
						} else {
							self.log.Infof("[r]drop = %s", err)
						}
					}
				}
			}
		}

		// reusable ack-compress timer (avoids a per-iteration time.After alloc on
		// the ack hot path). created already-fired; Reset before the blocking
		// select arms it (go1.23+ delivers no stale fire after Reset).
		ackCompressTimer := time.NewTimer(0)
		defer ackCompressTimer.Stop()

		// Selective acks leave in ascending sequence order. The sender
		// declares a hole lost once SelectiveAckGapThreshold later selective
		// acks are visible and snapshots its acks between pack writes. A
		// partial batch in map order would prove the neighbours of one real
		// hole lost and resend them needlessly. The scratch slice is owned by
		// this worker and reused across snapshots.
		var selectiveAckScratch []*sequenceAck
		writeSnapshot := func(ackSnapshot sequenceAckWindowSnapshot) bool {
			wrote := false
			if 0 < ackSnapshot.ackUpdateCount && ackSnapshot.headAck != nil {
				writeAck(ackSnapshot.headAck)
				wrote = true
			}
			if 0 < len(ackSnapshot.selectiveAcks) {
				selectiveAckScratch = selectiveAckScratch[:0]
				for messageId, ack := range ackSnapshot.selectiveAcks {
					ack.messageId = messageId
					ack.selective = true
					selectiveAckScratch = append(selectiveAckScratch, ack)
				}
				if 1 < len(selectiveAckScratch) {
					slices.SortFunc(selectiveAckScratch, func(a *sequenceAck, b *sequenceAck) int {
						return cmp.Compare(a.sequenceNumber, b.sequenceNumber)
					})
				}
				for _, ack := range selectiveAckScratch {
					writeAck(ack)
				}
				wrote = true
			}
			return wrote
		}

		lastAckWriteTime := time.Time{}
		// The gap wake's budget: each reason ends at most one compression
		// wait per AckCompressTimeout, measured from the early write it
		// caused. A wake inside that interval is declined and its acks ride
		// the timer. A sustained hole under a continuous stream costs at
		// most one extra write per interval per reason rather than one write
		// per threshold of later acks.
		ackCompressTimeout := self.receiveBufferSettings.AckCompressTimeout
		var lastGapWakeWriteTime [len(gapWakeReasons)]time.Time
		gapWakeGranted := gapWakeReason(0)
		writePending := func() {
			if writeSnapshot(self.ackWindow.Snapshot(true)) {
				lastAckWriteTime = time.Now()
				for i, reason := range gapWakeReasons {
					if gapWakeGranted&reason != 0 {
						lastGapWakeWriteTime[i] = lastAckWriteTime
					}
				}
				if self.receiveBufferSettings.afterAckWriteForTest != nil {
					self.receiveBufferSettings.afterAckWriteForTest(self.id())
				}
			}
			gapWakeGranted = 0
		}

		for {
			select {
			case <-self.ctx.Done():
				return
			default:
			}

			ackSnapshot := self.ackWindow.Snapshot(false)
			if ackSnapshot.ackUpdateCount == 0 && len(ackSnapshot.selectiveAcks) == 0 {
				// A change of the RX budget tree's totals (the root's live
				// limit, a role's leaf) moves the window this receiver
				// advertises. Subscribe, then read: a window the last
				// acknowledgement did not carry is published at once, so a
				// root that grows back reopens its peers within a write.
				var resized <-chan struct{}
				if budget := self.receiveQueue.Budget(); budget != nil && writtenWindowSet &&
					0 < self.receiveBufferSettings.AdvertisedReceiveWindowRootFloorByteCount &&
					(hasLastAck || hasLastHeadAck) {
					resized = budget.TotalNotify()
					if self.receiveWindowAdvertisement() != writtenWindowByteCount {
						update := lastAck
						if !hasLastAck {
							update = lastHeadAck
						}
						// A window update repeats the latest
						// acknowledgement with the current window, as
						// eviction feedback repeats the latest head. It drops
						// the tag, so it is no round-trip evidence.
						update.tag = nil
						writeAck(&update)
						continue
					}
				}
				// wait for one ack
				select {
				case <-self.ctx.Done():
					return
				case <-ackSnapshot.ackNotify:
				case <-resized:
					continue
				}
			}

			// Sparse turns: do not delay the first ACK of an idle burst. If we
			// have not written an ACK recently, write immediately. If we have,
			// only wait the remainder of the interval so we never send ACKs older
			// than AckCompressTimeout.
			ackCompressWait := time.Duration(0)
			if 0 < ackCompressTimeout && !lastAckWriteTime.IsZero() {
				ackCompressWait = time.Until(lastAckWriteTime.Add(ackCompressTimeout))
			}
			if 0 < ackCompressWait {
				ackCompressTimer.Reset(ackCompressWait)
				if self.receiveBufferSettings.beforeAckCompressWaitForTest != nil {
					self.receiveBufferSettings.beforeAckCompressWaitForTest(self.id())
				}
				for waiting := true; waiting; {
					select {
					case <-self.ctx.Done():
						return
					case <-ackCompressTimer.C:
						waiting = false
					case <-self.ackWindow.GapNotify():
						// A hole became provable or filled: the sender is
						// waiting on exactly these acks. Do not hold them
						// for the rest of the interval, unless this reason
						// already ended a wait within the last interval. A
						// declined reason stays pending in the window and
						// cannot signal again before the timer's write.
						now := time.Now()
						pending := self.ackWindow.GapWakeReasons()
						for i, reason := range gapWakeReasons {
							if pending&reason != 0 &&
								!now.Before(lastGapWakeWriteTime[i].Add(ackCompressTimeout)) {
								gapWakeGranted |= reason
							}
						}
						if gapWakeGranted != 0 {
							waiting = false
						}
					}
				}
			}

			writePending()
		}
	}, self.cancel)

	// reusable idle/gap timer (avoids a per-iteration time.After alloc on the
	// receive hot path). created already-fired; Reset before the blocking select
	// arms it (go1.23+ delivers no stale fire after Reset).
	idleTimer := time.NewTimer(0)
	defer idleTimer.Stop()

	for {
		receiveTime := time.Now()
		var timeout time.Duration

		if queueSize, _ := self.receiveQueue.QueueSize(); 0 == queueSize {
			timeout = self.receiveBufferSettings.IdleTimeout
		} else {
			timeout = self.receiveBufferSettings.GapTimeout
			for {
				item := self.receiveQueue.PeekFirst()
				if item == nil {
					break
				}

				itemGapTimeout := item.receiveTime.Add(self.receiveBufferSettings.GapTimeout).Sub(receiveTime)
				if itemGapTimeout < 0 {
					self.log.Errorf("[r]%s<-%s s(%s) exit gap timeout\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
					// did not receive a preceding message in time
					return
				}

				if self.nextSequenceNumber < item.sequenceNumber {
					if itemGapTimeout < timeout {
						timeout = itemGapTimeout
					}
					break
				}
				// item.sequenceNumber <= self.nextSequenceNumber

				self.receiveQueue.RemoveByMessageId(item.messageId)

				if self.nextSequenceNumber == item.sequenceNumber {
					// this item is the head of sequence
					if err := self.registerContracts(item); err != nil {
						self.logRegisterContractsError("exit", err)
						item.sourceMismatch.rejected()
						return
					}
					if self.updateContract(item) {
						self.log.V(1).Infof("[r]seq+ %d->%d (queue) %s<-%s s(%s)\n", self.nextSequenceNumber, self.nextSequenceNumber+1, self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
						self.nextSequenceNumber = self.nextSequenceNumber + 1
						self.receiveHead(item)
					} else {
						// no valid contract. it should have been attached to the head
						self.log.Errorf("[r]drop head no contract %s<-%s s(%s)\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
						item.sourceMismatch.rejected()
						return
					}
				} else {
					// this item is a resend of a previous item
					if item.ack {
						self.sendAck(item.sequenceNumber, item.messageId, false, nil, item.unwrapped)
					}
					item.sourceMismatch.rejected()
				}
			}
			// The delivery point has moved, so items that were held
			// tentatively may now be safe: fewer items can be missing below
			// them (committed-prefix hold policy, ported from upstream
			// 609cb1b6/38d637c5).
			if self.receiveBufferSettings.ReceiveHoldPolicy == ReceiveHoldCommittedPrefix {
				self.commitHeldPrefix()
			}
		}

		checkpointId := self.idleCondition.Checkpoint()
		idleTimer.Reset(timeout)
		select {
		case <-self.ctx.Done():
			return
		case receivePack, ok := <-self.packs:
			if !ok {
				return
			}

			if receivePack.Pack.Nack {
				received, err := self.receiveNack(receivePack)
				if err != nil {
					// bad message
					// close the sequence
					self.log.Infof("[r]%s<-%s s(%s) exit could not receive nack = %s\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, err)
					self.peerAudit.Update(func(a *PeerAudit) {
						a.badMessage(receivePack.MessageByteCount)
					})
					receivePack.sourceMismatch.rejected()
					MessagePoolReturn(receivePack.TransferFrameBytes)
					return
				} else if !received {
					self.log.V(1).Infof("[r]drop nack %s<-%s s(%s)\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
					// drop the message
					self.peerAudit.Update(func(a *PeerAudit) {
						a.discard(receivePack.MessageByteCount)
					})
					receivePack.sourceMismatch.rejected()
					MessagePoolReturn(receivePack.TransferFrameBytes)
				}

				// note messages of `size < MinMessageByteCount` get counted as `MinMessageByteCount` against the contract
			} else {
				received, err := self.receive(receivePack)
				if err != nil {
					// bad message
					// close the sequence
					self.log.Errorf("[r]%s<-%s s(%s) exit could not receive ack = %s\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, err)
					self.peerAudit.Update(func(a *PeerAudit) {
						a.badMessage(receivePack.MessageByteCount)
					})
					// covers the no-contract head: the pack was admitted, then
					// failed the contract check, so it was never delivered
					receivePack.sourceMismatch.rejected()
					MessagePoolReturn(receivePack.TransferFrameBytes)
					return
				} else if !received {
					self.log.V(1).Infof("[r]drop ack %s<-%s s(%s)\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
					// drop the message
					self.peerAudit.Update(func(a *PeerAudit) {
						a.discard(receivePack.MessageByteCount)
					})
					receivePack.sourceMismatch.rejected()
					MessagePoolReturn(receivePack.TransferFrameBytes)
				}
			}
		case <-idleTimer.C:
			if self.receiveQueue.IsEmpty() {
				done := false
				func() {
					self.packMutex.Lock()
					defer self.packMutex.Unlock()
					// idle timeout
					if self.idleCondition.Close(checkpointId) {
						done = true
					}
					// else there are pending updates
				}()
				if done {
					// close the sequence
					self.log.V(2).Infof("[r]%s<-%s s(%s) exit idle timeout\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
					return
				}
			}
		}
	}
}

func (self *ReceiveSequence) sendAck(sequenceNumber uint64, messageId Id, selective bool, tag *protocol.Tag, unwrapped bool) {
	ack := &sequenceAck{
		sequenceNumber: sequenceNumber,
		messageId:      messageId,
		selective:      selective,
		tag:            tag,
		unwrapped:      unwrapped,
	}
	self.ackWindow.Update(ack)
}

// receive handles an inbound ack (non-nack) pack. On a true return the frame
// bytes have been consumed: returned to the pool by receiveHead on the
// delivered path, or owned by the receive queue until the item is dequeued.
// On false or error the caller retains ownership.
func (self *ReceiveSequence) receive(receivePack *ReceivePack) (bool, error) {
	receiveTime := time.Now()

	sequenceNumber := receivePack.Pack.SequenceNumber
	// var contractId *Id
	// if self.receiveContract != nil {
	// 	contractId = &self.receiveContract.contractId
	// }
	messageId, err := IdFromBytes(receivePack.Pack.MessageId)
	if err != nil {
		return false, errors.New("Bad message_id")
	}

	// note the receive contract is the contract active when this is at the head of the queue
	item := &receiveItem{
		transferItem: transferItem{
			messageId:        messageId,
			sequenceNumber:   sequenceNumber,
			messageByteCount: receivePack.MessageByteCount,
			queueByteCount:   receivePackRetainedByteCount(receivePack),
		},

		// contractId:      contractId,
		receiveTime:        receiveTime,
		frames:             receivePack.Pack.Frames,
		contractFrame:      receivePack.Pack.ContractFrame,
		receiveCallback:    receivePack.ReceiveCallback,
		head:               receivePack.Pack.Head,
		ack:                !receivePack.Pack.Nack,
		tag:                receivePack.Pack.Tag,
		transferFrameBytes: receivePack.TransferFrameBytes,
		unwrapped:          receivePack.Unwrapped,
		sourceMismatch:     receivePack.sourceMismatch,
	}

	// this case happens when the receiver is reformed or loses state.
	// the sequence id guarantees the sender is the same for the sequence
	// past head items are retransmits. Future head items depend on previous ack,
	// which represent some state the sender has that the receiver is missing
	// advance the receiver state to the latest from the sender
	if item.head && self.nextSequenceNumber < item.sequenceNumber {
		self.log.V(2).Infof("[r]seq= %d->%d %s<-%s s(%s)\n", self.nextSequenceNumber, item.sequenceNumber, self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
		self.nextSequenceNumber = item.sequenceNumber
		// the head must have a contract frame to reset the contract
	}

	if removedItem := self.receiveQueue.RemoveBySequenceNumber(sequenceNumber); removedItem != nil {
		self.peerAudit.Update(func(a *PeerAudit) {
			a.resend(removedItem.messageByteCount)
		})
		removedItem.sourceMismatch.rejected()
		removedItem.messagePoolReturn()
	}

	// replace with the latest value (check both messageId and sequenceNumber)
	if removedItem := self.receiveQueue.RemoveByMessageId(messageId); removedItem != nil {
		self.peerAudit.Update(func(a *PeerAudit) {
			a.resend(removedItem.messageByteCount)
		})
		removedItem.sourceMismatch.rejected()
		removedItem.messagePoolReturn()
	}

	if sequenceNumber <= self.nextSequenceNumber {
		if self.nextSequenceNumber == sequenceNumber {
			// this item is the head of sequence
			self.log.V(2).Infof("[r]seq+ %d->%d %s<-%s s(%s)\n", self.nextSequenceNumber, self.nextSequenceNumber+1, self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
			self.nextSequenceNumber = self.nextSequenceNumber + 1

			if err := self.registerContracts(item); err != nil {
				self.logRegisterContractsError("ack", err)
				return false, err
			}
			if self.updateContract(item) {
				self.receiveHead(item)
				return true, nil
			} else {
				// no valid contract. it should have been attached to the head
				self.log.Errorf("[r]drop queue head no contract %s<-%s s(%s): head=%t, contract=%t, rcontract=%t\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, item.head, item.contractFrame != nil, self.receiveContract != nil)
				return false, errors.New("No contract")
			}
		} else {
			self.log.V(1).Infof("[r]drop past sequence number %d <> %d ack=%t %s<-%s s(%s)\n", sequenceNumber, self.nextSequenceNumber, item.ack, self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
			// this item is a resend of a previous item
			if item.ack {
				self.sendAck(sequenceNumber, messageId, false, nil, item.unwrapped)
			}
			return false, nil
		}
	} else {
		// store only up to a max size in the receive queue
		canQueue := func(byteCount ByteCount) bool {
			return self.receiveQueue.CanAddWithinByteCounts(
				byteCount,
				item.QueueByteCount(),
				self.receiveBufferSettings.ReceiveQueueMaxByteCount,
				receiveHoldRetainedMaxByteCount(self.receiveBufferSettings.ReceiveQueueMaxByteCount),
			)
		}

		// What a full hold does with an arrival earlier than what it holds
		// (ported from upstream 609cb1b6/38d637c5, upstream connect THROUGHPUTFIX §37.20).
		// Refuse never removes anything; evict and committed-prefix both
		// remove later held items to fit, in sequence order (newest first),
		// but committed-prefix never removes an item once it has been
		// acknowledged — that would be a withdrawal the sender is never told
		// about.
		if policy := self.receiveBufferSettings.ReceiveHoldPolicy; policy != ReceiveHoldRefuse {
			for !canQueue(receivePack.MessageByteCount) {
				lastItem := self.receiveQueue.PeekLast()
				if lastItem == nil || lastItem.sequenceNumber <= receivePack.Pack.SequenceNumber {
					break
				}
				if policy == ReceiveHoldCommittedPrefix && lastItem.committed {
					// an acknowledged item is never discarded; the commit
					// boundary is supposed to make this unreachable, and if
					// it is reached the gap estimate under-counted
					break
				}
				self.receiveQueue.RemoveByMessageId(lastItem.messageId)
				if lastItem.committed {
					self.client.receiveQueueEvictionCount.Add(1)
					self.client.receiveQueueEvictionByteCount.Add(
						uint64(max(lastItem.MessageByteCount(), 0)))
				} else {
					self.client.receiveQueueTentativeEvictionCount.Add(1)
					self.client.receiveQueueTentativeEvictionByteCount.Add(
						uint64(max(lastItem.MessageByteCount(), 0)))
				}
				lastItem.sourceMismatch.rejected()
				lastItem.messagePoolReturn()
			}
		}

		if canQueue(receivePack.MessageByteCount) {
			// the largest frame seen is the conservative gap estimate used by
			// commitHeldPrefix: over-counting commits fewer items and costs
			// churn at the boundary, under-counting commits an item that is
			// later evicted, which is the lie the policy exists to remove
			self.maxHeldByteCount = max(self.maxHeldByteCount, item.MessageByteCount())
			self.receiveQueue.Add(item)
			if self.receiveBufferSettings.ReceiveHoldPolicy == ReceiveHoldCommittedPrefix {
				self.commitHeldPrefix()
			} else {
				item.committed = true
				self.sendAck(sequenceNumber, messageId, true, item.tag, item.unwrapped)
			}
			return true, nil
		} else {
			self.log.V(1).Infof("[r]drop ack cannot queue %s<-%s s(%s)\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
			return false, nil
		}
	}
}

// commitHeldPrefix acknowledges every held item that can no longer be
// evicted, and only those (upstream connect THROUGHPUTFIX §37.20, ported from upstream
// 609cb1b6/38d637c5).
//
// An item is evicted only by an earlier arrival at a full hold, so it is safe
// once every item missing below it could arrive and it would still fit.
// Sequence numbers are dense, one per Pack, so with the delivery point D and
// the held items in ascending order the number missing below the i-th is
// (seq_i - D) - i, and the item is committed when
//
//	missing_below(i) x maxFrameBytes + sum of held sizes through i <= capacity
//
// The boundary only rises as the head drains, and an item's acknowledgement
// is sent as it crosses. One second-order cost: a tentative item gives the
// sender no proving acknowledgement, so a gap just below the boundary
// recovers on the paced resend rather than on gap recovery.
// receiveWindowAdvertisement is the out-of-order hold capacity this receiver
// advertises on its Acks (`Ack.receive_window_byte_count`): the capacity
// measured from the delivered point, not the free space. It is the message-byte
// capacity that `commitHeldPrefix` and the receive queue enforce, so a sender
// that keeps within it cannot force an eviction. Retained memory has its own
// separate higher ceiling, the larger of 16 times this value and 16 MiB. Never
// negative; zero would tell a sender the receiver can hold nothing.
func (self *ReceiveSequence) receiveWindowAdvertisement() ByteCount {
	window := self.receiveBufferSettings.ReceiveQueueMaxByteCount
	if budget := self.receiveBufferSettings.ReceiveQueueBudget; budget != nil {
		// The RX term follows the budget root's live limit, its share of the
		// root's nominal total, down to
		// AdvertisedReceiveWindowRootFloorByteCount: a root cut by the memory
		// brake or a measured reserve lowers what the peers may send, so they
		// slow down instead of having it refused. The limit is a capacity
		// too, never current free bytes.
		capacity := budget.TotalByteCount()
		if floor := self.receiveBufferSettings.AdvertisedReceiveWindowRootFloorByteCount; 0 < floor {
			// The floor bounds only how far the root takes this term down.
			// It never raises the leaf's own capacity or the other terms.
			if followed := budget.rootShareByteCount(capacity); followed < capacity {
				capacity = max(followed, min(capacity, floor))
			}
		}
		window = min(window, capacity)
	}
	return max(0, window)
}

func (self *ReceiveSequence) commitHeldPrefix() {
	// The queue owns these items; the reusable slice only borrows pointers
	// during this scan. Clearing the slots keeps delivered items and their
	// frame pointers from staying reachable through the scratch capacity.
	// This only nils the borrowed pointers and never returns a pooled buffer
	// (ported from upstream c46b46f6f).
	defer func() {
		clear(self.heldScratch)
		self.heldScratch = self.heldScratch[:0]
	}()
	capacity := self.receiveBufferSettings.ReceiveQueueMaxByteCount
	frameByteCount := max(self.maxHeldByteCount, 1)

	// The whole hold commits together whenever the newest held item would
	// survive every gap below it filling, which is the ordinary case: a
	// sender honouring the advertisement never gives the hold more than it
	// can take, and a hold well under capacity has room for its gaps
	// whatever the sender does. Deciding that needs only the newest held
	// item, the count and the byte total, all of which the queue answers
	// without a walk, and it skips the sort the general case pays on every
	// out-of-order arrival (upstream connect THROUGHPUTFIX §37.20, ported from upstream
	// 38d637c5).
	heldCount, heldTotal := self.receiveQueue.QueueSize()
	if heldCount == 0 {
		return
	}
	if newest := self.receiveQueue.PeekLast(); newest != nil {
		missing := int64(newest.sequenceNumber) -
			int64(self.nextSequenceNumber) - int64(heldCount-1)
		if missing < 0 {
			missing = 0
		}
		if ByteCount(missing)*frameByteCount+heldTotal <= capacity {
			self.heldScratch = self.receiveQueue.UnorderedItems(self.heldScratch)
			for _, held := range self.heldScratch {
				if held.committed {
					continue
				}
				self.commitHeldItem(held)
			}
			return
		}
	}

	// the general path: a hold genuinely under pressure, where the ordering
	// matters and a sort is unavoidable
	self.heldScratch = self.receiveQueue.AscendingItems(self.heldScratch)
	heldByteCount := ByteCount(0)
	for i, held := range self.heldScratch {
		heldByteCount += held.MessageByteCount()
		missing := int64(held.sequenceNumber) - int64(self.nextSequenceNumber) - int64(i)
		if missing < 0 {
			missing = 0
		}
		if capacity < ByteCount(missing)*frameByteCount+heldByteCount {
			break
		}
		if held.committed {
			continue
		}
		self.commitHeldItem(held)
	}
}

// commitHeldItem acknowledges one held item as it crosses the commit
// boundary.
func (self *ReceiveSequence) commitHeldItem(held *receiveItem) {
	held.committed = true
	self.client.receiveQueueCommitCount.Add(1)
	self.sendAck(held.sequenceNumber, held.messageId, true, held.tag, held.unwrapped)
}

func (self *ReceiveSequence) receiveNack(receivePack *ReceivePack) (bool, error) {

	receiveTime := time.Now()

	sequenceNumber := receivePack.Pack.SequenceNumber
	// var contractId *Id
	// if self.receiveContract != nil {
	// 	contractId = &self.receiveContract.contractId
	// }
	messageId, err := IdFromBytes(receivePack.Pack.MessageId)
	if err != nil {
		return false, errors.New("Bad message_id")
	}

	var contractId *Id
	if receivePack.Pack.ContractId != nil {
		contractId_, err := IdFromBytes(receivePack.Pack.ContractId)
		if err != nil {
			return false, errors.New("Bad contract_id")
		}
		contractId = &contractId_
	}

	if contractId == nil && !self.receiveBufferSettings.AllowLegacyNack {
		self.log.Infof("[r]drop nack required contract id %s<-%s s(%s)\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
		return false, nil
	}

	item := &receiveItem{
		transferItem: transferItem{
			messageId:        messageId,
			sequenceNumber:   sequenceNumber,
			messageByteCount: receivePack.MessageByteCount,
		},
		contractId:         contractId,
		receiveTime:        receiveTime,
		frames:             receivePack.Pack.Frames,
		contractFrame:      receivePack.Pack.ContractFrame,
		receiveCallback:    receivePack.ReceiveCallback,
		head:               receivePack.Pack.Head,
		ack:                !receivePack.Pack.Nack,
		tag:                receivePack.Pack.Tag,
		transferFrameBytes: receivePack.TransferFrameBytes,
		// nack items send no ack, so `unwrapped` was historically unused here;
		// the EncryptionModeRequired receive gate in `receiveHead` now reads it
		// to refuse plaintext application frames on this path too
		unwrapped:      receivePack.Unwrapped,
		sourceMismatch: receivePack.sourceMismatch,
	}

	if err := self.registerContracts(item); err != nil {
		self.logRegisterContractsError("nack", err)
		return false, err
	}

	if contractId != nil {
		if _, ok := self.openReceiveContracts[*contractId]; !ok {
			self.log.Infof("[r]drop nack contract mismatch %s<-%s s(%s)\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
			return false, nil
		}
	}

	if self.updateContract(item) {
		self.receiveHead(item)
		return true, nil
	} else {
		// no valid contract
		// drop the message. since this is a nack it will not block the sequence
		self.log.Infof("[r]drop nack no contract %s<-%s s(%s)\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
		return false, nil
	}
}

func (self *ReceiveSequence) receiveHead(item *receiveItem) {
	frameMessageTypes := []string{}
	for _, frame := range item.frames {
		frameMessageTypes = append(frameMessageTypes, fmt.Sprintf("%v", frame.MessageType))
	}
	frameMessageTypesStr := strings.Join(frameMessageTypes, ", ")
	if item.ack {
		self.log.V(1).Infof("[r]head %d (%s) %s<-%s s(%s)\n", item.sequenceNumber, frameMessageTypesStr, self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
	} else {
		self.log.V(1).Infof("[r]head nack (%s) %s<-%s s(%s)\n", frameMessageTypesStr, self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
	}
	self.peerAudit.Update(func(a *PeerAudit) {
		a.received(item.messageByteCount)
	})
	var provideMode protocol.ProvideMode

	if item.contractId != nil {
		if receiveContract, ok := self.openReceiveContracts[*item.contractId]; ok {
			receiveContract.ack(item.messageByteCount)
			self.updateContractStats(receiveContract)
			provideMode = receiveContract.provideMode
		} else {
			provideMode = protocol.ProvideMode_Network
		}
	} else {
		// no contract peers are considered in network
		provideMode = protocol.ProvideMode_Network
	}
	// EncryptedControl frames are routed into the per-peer session instead
	// of bubbling up to the receive callback. They carry the TLS handshake
	// bytes that bootstrap the per-peer cipher; the application shouldn't
	// see them.
	appFrames := item.frames
	if self.session != nil {
		appFrames = self.deliverEncryptedControlFrames(item.frames)
		if item.unwrapped && 0 < len(appFrames) && self.session.RequireEncryption() {
			// Fail-closed receive gate (EncryptionModeRequired): a plaintext
			// application frame from a peer for which a session is expected is
			// never delivered to the application — closing the downgrade where
			// a peer or on-path attacker strips the wrap and the receiver
			// accepts the plaintext. The item still advances the sequence and
			// is acked (ack-and-discard): withholding the ack would gap the
			// strictly-ordered sequence and starve handshake controls queued
			// behind the gap, wedging both sides. The handshake controls
			// themselves were already routed to the session above; the peer
			// audit records the policy violation.
			if self.log.V(1).Enabled() {
				self.log.Infof(
					"[r]%s<-%s s(%s) discarded %d plaintext application frame(s) (encryption required)\n",
					self.client.ClientTag(), self.source.SourceId, self.source.StreamId, len(appFrames),
				)
			}
			self.peerAudit.Update(func(a *PeerAudit) {
				a.badMessage(item.messageByteCount)
			})
			self.session.NotifyRequiredReceiveDiscarded(
				"plaintext application frames discarded",
			)
			appFrames = nil
			item.sourceMismatch.rejected()
		}
	}
	if self.session != nil && 0 < len(appFrames) {
		self.session.noteServed()
	}
	// The delivery point: the item passed the contract check, and its frames
	// reach the application or the session. A discarded item recorded rejected
	// above, so this records nothing for it.
	item.sourceMismatch.decoded()
	if 0 < len(appFrames) {
		item.receiveCallback(
			self.source,
			appFrames,
			Peer{
				ProvideMode: provideMode,
				TransferKey: TransferKey{
					EncryptionRole:      self.encryptionRole.toProtobuf(),
					EncryptionCompanion: self.encryptionCompanion,
				},
			},
		)
	}
	if item.ack {
		self.sendAck(item.sequenceNumber, item.messageId, false, item.tag, item.unwrapped)
	}
	item.messagePoolReturn()
}

// deliverEncryptedControlFrames splits an incoming Pack's frames: any
// `TransferEncryptedControl` frames are decoded and routed into the per-peer
// session of the complement of the sender's role (a client-role control —
// the peer's ClientHello — drives our server session, and vice versa),
// creating that session if needed. The remaining application frames are
// returned for delivery to the receive callback.
func (self *ReceiveSequence) deliverEncryptedControlFrames(frames []*protocol.Frame) []*protocol.Frame {
	var passthrough []*protocol.Frame
	for _, frame := range frames {
		if frame == nil {
			continue
		}
		if frame.MessageType != protocol.MessageType_TransferEncryptedControl {
			passthrough = append(passthrough, frame)
			continue
		}
		if self.client == nil || self.client.encryptionSessionManager == nil {
			continue
		}
		ec := &protocol.EncryptedControl{}
		if err := ProtoUnmarshal(frame.MessageBytes, ec); err != nil {
			self.log.V(1).Infof("[r]%s<-%s bad encrypted control = %s\n", self.client.ClientTag(), self.source.SourceId, err)
			continue
		}
		senderRole, ok := sequenceTlsRoleFromProtobuf(ec.SessionRole)
		if !ok {
			self.log.V(1).Infof("[r]%s<-%s encrypted control with no session role — dropped\n", self.client.ClientTag(), self.source.SourceId)
			continue
		}
		self.client.encryptionSessionManager.DeliverEncryptedControl(self.source.SourceId, senderRole.complement(), ec)
	}
	return passthrough
}

func (self *ReceiveSequence) logRegisterContractsError(contextStr string, err error) {
	if errors.Is(err, errContractExpired) {
		if ok, suppressed := contractExpiredLogThrottle.Allow(time.Now()); ok {
			if suppressed > 0 {
				self.log.Infof("[r]%s<-%s s(%s) %s could not register contracts = %s (%d suppressed)\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, contextStr, err, suppressed)
			} else {
				self.log.Infof("[r]%s<-%s s(%s) %s could not register contracts = %s\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, contextStr, err)
			}
		}
	} else {
		self.log.Errorf("[r]%s<-%s s(%s) %s could not register contracts = %s\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, contextStr, err)
	}
}

func (self *ReceiveSequence) registerContracts(item *receiveItem) error {
	if item.contractFrame == nil {
		return nil
	}

	var contract protocol.Contract
	err := ProtoUnmarshal(item.contractFrame.MessageBytes, &contract)
	if err != nil {
		// bad message
		// close sequence
		self.peerAudit.Update(func(a *PeerAudit) {
			a.badMessage(item.messageByteCount)
		})
		return err
	}

	// check the hmac with the local provider secret key
	if !self.client.ContractManager().Verify(
		contract.StoredContractHmac,
		contract.StoredContractBytes,
		contract.ProvideMode) {
		self.log.Errorf("[r]%s<-%s s(%s) exit contract verification failed (%s)\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, contract.ProvideMode)
		// bad contract
		// close sequence
		self.peerAudit.Update(func(a *PeerAudit) {
			a.badContract()
		})
		return errors.New("Contract verification failed.")
	}

	nextReceiveContract, err := newSequenceContract(
		self.log,
		"r",
		&contract,
		self.receiveBufferSettings.MinMessageByteCount,
		1.0,
	)
	if err != nil {
		// bad contract
		// close sequence
		self.peerAudit.Update(func(a *PeerAudit) {
			a.badContract()
		})
		return err
	}

	nextReceiveContract.platformClock = self.client.platformClock
	// A contract is good only between the two clients it names. A stream
	// contract names both ends too, so its stream id is not compared.
	if nextReceiveContract.path.SourceId != self.source.SourceId ||
		nextReceiveContract.path.DestinationId != self.client.ClientId() {
		self.peerAudit.Update(func(a *PeerAudit) {
			a.badContract()
		})
		return errors.New("Contract path does not match receive path.")
	}
	if nextReceiveContract.expired() {
		if nextReceiveContract.expiredClockSkewSuspect() {
			if ok, _ := contractClockSkewLogThrottle.Allow(time.Now()); ok {
				self.log.Errorf("[r]%s<-%s s(%s) contract %s arrived long past its signed deadline (%s); if this repeats check the system clock\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, nextReceiveContract.contractId, nextReceiveContract.expiredError())
			}
		}
		return nextReceiveContract.expiredError()
	}

	if err := self.setContract(nextReceiveContract); err != nil {
		if errors.Is(err, errContractExpired) {
			return err
		}
		// the next contract has already been used
		// bad contract
		// close sequence
		self.peerAudit.Update(func(a *PeerAudit) {
			a.badContract()
		})
		return err
	}

	return nil
}

func (self *ReceiveSequence) setContract(nextReceiveContract *sequenceContract) error {
	if nextReceiveContract.expired() {
		return errContractExpired
	}
	// contract already set
	if self.receiveContract != nil && self.receiveContract.contractId == nextReceiveContract.contractId {
		if self.receiveContract.expired() {
			return errContractExpired
		}
		return nil
	}

	if receiveContract, ok := self.openReceiveContracts[nextReceiveContract.contractId]; ok {
		if receiveContract.expired() {
			return errContractExpired
		}
		// switch to the current contract
		self.receiveContract = receiveContract
		return nil
	}

	self.openReceiveContracts[nextReceiveContract.contractId] = nextReceiveContract
	self.receiveContract = nextReceiveContract
	nextReceiveContract.contractStatsEntry = self.client.ContractManager().registerContractStats(
		nextReceiveContract.contractId,
		true,
		false,
		nextReceiveContract.path,
		nextReceiveContract.transferByteCount,
	)

	if d := len(self.openReceiveContracts) - self.receiveBufferSettings.MaxOpenReceiveContract; 0 < d {
		// remove the least recently added
		orderedReceiveContracts := maps.Values(self.openReceiveContracts)
		// ascending where earliest created are first
		slices.SortFunc(orderedReceiveContracts, func(a *sequenceContract, b *sequenceContract) int {
			return a.localId.Cmp(b.localId)
		})
		for _, receiveContract := range orderedReceiveContracts[:d] {
			if receiveContract != self.receiveContract {
				self.client.ContractManager().CloseContract(
					receiveContract.contractId,
					receiveContract.ackedByteCount,
					receiveContract.unackedByteCount,
				)
				delete(self.openReceiveContracts, receiveContract.contractId)
			}
		}
	}

	return nil
}

func (self *ReceiveSequence) updateContract(item *receiveItem) bool {
	// always use a contract if present
	// the sender may send contracts even if `receiveNoContract` is set locally
	if item.contractId != nil {
		if receiveContract, ok := self.openReceiveContracts[*item.contractId]; ok {
			if receiveContract.expired() {
				return false
			}
			// A named open contract is authoritative for this item. If its
			// debit fails, the no-contract rule must not accept the item:
			// the head would credit that same contract and find no debit.
			return receiveContract.update(item.messageByteCount)
		}
	} else if self.receiveContract != nil {
		if self.receiveContract.expired() {
			return false
		}
		if self.receiveContract.update(item.messageByteCount) {
			item.contractId = &self.receiveContract.contractId
			return true
		}
	}
	// `receiveNoContract` is a mutual configuration
	// both sides must configure themselves to require no contract from each other
	if self.client.ContractManager().ReceiveNoContract(self.source.SourceId) {
		return true
	}
	return false
}

// updateContractStats publishes the contract's acked byte count to its
// registered contract-manager stats entry, which the contract stats epoch
// worker consumes.
func (self *ReceiveSequence) updateContractStats(receiveContract *sequenceContract) {
	if receiveContract.contractStatsEntry != nil {
		receiveContract.contractStatsEntry.updateUsedByteCount(receiveContract.ackedByteCount)
	}
}

func (self *ReceiveSequence) Close() {
	self.cancel()

	func() {
		self.packMutex.Lock()
		defer self.packMutex.Unlock()
		close(self.packs)
	}()

	// drain the channel
	func() {
		for {
			select {
			case receivePack, ok := <-self.packs:
				if !ok {
					return
				}
				receivePack.sourceMismatch.rejected()
				MessagePoolReturn(receivePack.TransferFrameBytes)
			default:
				return
			}
		}
	}()
}

func (self *ReceiveSequence) Cancel() {
	self.cancel()
}

// WaitForExit blocks until the run loop has fully exited, that is, until
// its deferred teardown has closed the exit channel (the teardown always
// runs, so it is safe to call after Cancel).
func (self *ReceiveSequence) WaitForExit() {
	select {
	case <-self.exit:
	}
}

// exited reports whether the run loop has fully exited, without waiting.
func (self *ReceiveSequence) exited() bool {
	select {
	case <-self.exit:
		return true
	default:
		return false
	}
}

type receiveItem struct {
	transferItem

	contractId         *Id
	receiveTime        time.Time
	frames             []*protocol.Frame
	contractFrame      *protocol.Frame
	receiveCallback    ReceiveFunction
	tag                *protocol.Tag
	transferFrameBytes []byte
	// Flags are kept together at the end to avoid per-field padding
	// (ported from upstream 54c66fa70).
	head bool
	ack  bool
	// unwrapped is true when the originating TransferFrame arrived on
	// the wire as plaintext (no outer encrypted wrap). Propagated into
	// the sequenceAck so the ack format mirrors the incoming pack.
	unwrapped bool
	// committed is set once this held item has been selectively
	// acknowledged, which under the committed-prefix hold policy happens
	// only when it can no longer be evicted (upstream connect THROUGHPUTFIX §37.20). A
	// committed item is never discarded.
	committed bool
	// sourceMismatch is the pack's source mismatch record, nil for most items.
	sourceMismatch *p2pSourceMismatch
}

func (self *receiveItem) messagePoolReturn() {
	MessagePoolReturn(self.transferFrameBytes)
	// note frames and contractFrame are slices/shared bytes of the transfer frame bytes
	// we expect these both to be false
	// for _, frame := range self.frames {
	// 	r := MessagePoolReturn(frame.MessageBytes)
	// 	if r {
	// 		glog.Warningf("[ri]frame was not shared]\n")
	// 	}
	// }
	// if self.contractFrame != nil {
	// 	r := MessagePoolReturn(self.contractFrame.MessageBytes)
	// 	if r {
	// 		glog.Warningf("[ri]contract frame was not shared]\n")
	// 	}
	// }
}

// ordered by sequenceNumber
type receiveQueue = transferQueue[*receiveItem]

func newReceiveQueue(budget *TransferMemoryBudget, minByteCount ByteCount) *receiveQueue {
	q := newTransferQueue[*receiveItem](func(a *receiveItem, b *receiveItem) int {
		if a.sequenceNumber < b.sequenceNumber {
			return -1
		} else if b.sequenceNumber < a.sequenceNumber {
			return 1
		} else {
			return 0
		}
	})
	q.setBudget(budget, minByteCount)
	return q
}

type sequenceAck struct {
	sequenceNumber uint64
	messageId      Id
	selective      bool
	tag            *protocol.Tag
	// unwrapped is true when any pack covered by this ack arrived on
	// the wire as plaintext. The ack writer mirrors that state — a
	// plaintext-acked window emits a plaintext ack — so peers whose
	// ciphers haven't been established yet can read the ack. Cumulative
	// head acks or-in the bit across every absorbed lower ack.
	unwrapped bool
}

type sequenceAckWindowSnapshot struct {
	ackNotify      <-chan struct{}
	headAck        *sequenceAck
	ackUpdateCount int
	selectiveAcks  map[Id]*sequenceAck
}

// gapWakeReason names why the gap wake fired. It is a bit set so the two
// reasons coalesce in one token and are budgeted separately by the consumer.
type gapWakeReason uint8

const (
	// enough selective acks above the head are pending to prove a hole to
	// the sender (its SelectiveAckGapThreshold)
	gapWakeHoleProvable gapWakeReason = 1 << iota
	// a head ack advanced past selectively acked items: the hole they were
	// held behind filled, and the sender's flight is blocked on this ack
	gapWakeHoleFilled
)

// gapWakeReasons lists the reasons in a fixed order for per-reason bookkeeping.
var gapWakeReasons = [...]gapWakeReason{gapWakeHoleProvable, gapWakeHoleFilled}

type sequenceAckWindow struct {
	ackMonitor            *Monitor
	ackLock               sync.Mutex
	headAck               *sequenceAck
	ackUpdateCount        int
	selectiveAcks         map[Id]*sequenceAck
	gapNotify             chan struct{}
	gapWakeSelectiveCount int
	gapWakeSignaled       gapWakeReason
	gapSelectiveAboveHead int
	gapSelectiveMax       uint64
	gapSelectiveSeen      bool
}

func newSequenceAckWindow() *sequenceAckWindow {
	return newSequenceAckWindowWithGapWake(0)
}

func newSequenceAckWindowWithGapWake(gapWakeSelectiveCount int) *sequenceAckWindow {
	return &sequenceAckWindow{
		ackMonitor:            NewMonitor(),
		headAck:               nil,
		ackUpdateCount:        0,
		selectiveAcks:         map[Id]*sequenceAck{},
		gapNotify:             make(chan struct{}, 1),
		gapWakeSelectiveCount: gapWakeSelectiveCount,
	}
}

// GapNotify is the early-wake edge for the consumer's compression wait. Like
// Notify it never changes, so it is safe to fetch without a lock.
func (self *sequenceAckWindow) GapNotify() <-chan struct{} {
	return self.gapNotify
}

// signalGapWakeWithLock fires the gap wake once per reason per reset snapshot.
func (self *sequenceAckWindow) signalGapWakeWithLock(reason gapWakeReason) {
	if self.gapWakeSignaled&reason != 0 {
		return
	}
	self.gapWakeSignaled |= reason
	select {
	case self.gapNotify <- struct{}{}:
	default:
	}
}

// GapWakeReasons reports the reasons signaled since the last reset snapshot.
// The consumer reads it after taking a gap wake token. A reason it declines
// stays pending here, so it cannot signal again before the snapshot that
// writes its state.
func (self *sequenceAckWindow) GapWakeReasons() gapWakeReason {
	self.ackLock.Lock()
	defer self.ackLock.Unlock()
	return self.gapWakeSignaled
}

// Update records an ack in the window. An ack at or below the head — a late
// duplicate of an already-acked message — is folded into the head
// copy-on-write, since a concurrent Snapshot may have published the head
// pointer.
func (self *sequenceAckWindow) Update(ack *sequenceAck) {
	self.ackLock.Lock()
	defer self.ackLock.Unlock()

	if self.headAck == nil || self.headAck.sequenceNumber < ack.sequenceNumber {
		if ack.selective {
			prior, hasPrior := self.selectiveAcks[ack.messageId]
			if hasPrior && prior.unwrapped {
				// coalesced selective ack for the same message: preserve
				// any prior plaintext bit so a single late wrapped resend
				// doesn't upgrade the ack format past the sender's reach.
				ack.unwrapped = true
			}
			self.selectiveAcks[ack.messageId] = ack
			if !hasPrior {
				// inserted above the head (the enclosing condition). It is
				// evidence of a hole until a head absorbs it.
				self.gapSelectiveAboveHead += 1
			}
			if !self.gapSelectiveSeen || self.gapSelectiveMax < ack.sequenceNumber {
				self.gapSelectiveMax = ack.sequenceNumber
				self.gapSelectiveSeen = true
			}
			// enough selective acks above the head now prove a hole to the
			// sender
			if 0 < self.gapWakeSelectiveCount &&
				self.gapWakeSelectiveCount <= self.gapSelectiveAboveHead {
				self.signalGapWakeWithLock(gapWakeHoleProvable)
			}
		} else {
			// a head advancing under outstanding selective acks is a hole
			// filling. The sender's flight is head-blocked on this ack. The
			// first head of a sequence whose opening item was missing is one
			// too: the selective acks above it were written with no head at
			// all.
			if 0 < self.gapWakeSelectiveCount && self.gapSelectiveSeen &&
				(self.headAck == nil || self.headAck.sequenceNumber < self.gapSelectiveMax) {
				self.signalGapWakeWithLock(gapWakeHoleFilled)
			}
			// The head absorbs the pending selective acks at or below it.
			// They stay in the map for the snapshot filter but are no longer
			// evidence of a hole above the head. This is O(1) on the receive
			// hot path: the head ack for a delivered item carries that item's
			// message id. An item selectively acked in this snapshot is
			// found by its key, and a head at or above the highest selective
			// ack has absorbed everything. Never a scan of the map.
			if 0 < self.gapSelectiveAboveHead {
				if self.gapSelectiveMax <= ack.sequenceNumber {
					self.gapSelectiveAboveHead = 0
				} else if _, pending := self.selectiveAcks[ack.messageId]; pending {
					self.gapSelectiveAboveHead -= 1
				}
			}
			// cumulative head ack: or-in the prior head's plaintext bit
			// (and any absorbed selective acks below the new head) so a
			// single plaintext pack anywhere under the head keeps the
			// ack plaintext. Selective acks at or below the new head are
			// already dropped by the Snapshot pass.
			if self.headAck != nil && self.headAck.unwrapped {
				ack.unwrapped = true
			}
			if !ack.unwrapped {
				for _, sel := range self.selectiveAcks {
					if sel.unwrapped && sel.sequenceNumber <= ack.sequenceNumber {
						ack.unwrapped = true
						break
					}
				}
			}
			self.ackUpdateCount += 1
			self.headAck = ack
			// no need to clean up `selectiveAcks` here
			// selective acks with sequence number <= head are ignored in a final pass during update
		}
	} else {
		// past the head
		// resend the head — fold this late ack's plaintext bit into the
		// head so the resend covers it. Copy-on-write: a prior Snapshot
		// may have published the current `headAck` pointer to writeAck,
		// which reads `unwrapped` without holding ackLock, so mutating
		// the struct in place would race. Swap in a fresh copy with the
		// bit set instead.
		if ack.unwrapped && self.headAck != nil && !self.headAck.unwrapped {
			updated := *self.headAck
			updated.unwrapped = true
			self.headAck = &updated
		}
		self.ackUpdateCount += 1
	}

	self.ackMonitor.NotifyAll()
}

// Snapshot returns a point-in-time view of the window. When `reset` is true
// the update count and selective acks are cleared — the head ack is kept so
// the writer can resend it. The returned head ack pointer is shared with the
// window: the caller must treat it as read-only (Update folds in late acks
// copy-on-write).
func (self *sequenceAckWindow) Snapshot(reset bool) sequenceAckWindowSnapshot {
	self.ackLock.Lock()
	defer self.ackLock.Unlock()

	// build the selective-ack copy lazily so the common in-order case (a
	// cumulative head ack with no selective acks) allocates no map.
	var selectiveAcksAfterHead map[Id]*sequenceAck
	if 0 < self.ackUpdateCount {
		for messageId, ack := range self.selectiveAcks {
			if self.headAck.sequenceNumber < ack.sequenceNumber {
				if selectiveAcksAfterHead == nil {
					selectiveAcksAfterHead = map[Id]*sequenceAck{}
				}
				selectiveAcksAfterHead[messageId] = ack
			}
		}
	} else if 0 < len(self.selectiveAcks) {
		selectiveAcksAfterHead = maps.Clone(self.selectiveAcks)
	}

	snapshot := sequenceAckWindowSnapshot{
		ackNotify:      self.ackMonitor.NotifyChannel(),
		headAck:        self.headAck,
		ackUpdateCount: self.ackUpdateCount,
		selectiveAcks:  selectiveAcksAfterHead,
	}

	if reset {
		// keep the head ack in place. clear() reuses the live map's storage
		// instead of allocating a fresh map; the caller holds only a copy.
		self.ackUpdateCount = 0
		clear(self.selectiveAcks)
		self.gapSelectiveAboveHead = 0
		// The signals correspond to state included in this snapshot. Drain
		// them while ackLock excludes Update so the next empty snapshot cannot
		// wake on a stale token, and re-arm the once-per-snapshot gap wake.
		self.gapWakeSignaled = 0
		select {
		case <-self.gapNotify:
		default:
		}
	}

	return snapshot
}

type sequenceContract struct {
	platformClock              *PlatformClock
	log                        Logger
	localId                    Id
	tag                        string
	contract                   *protocol.Contract
	contractId                 Id
	transferByteCount          ByteCount
	effectiveTransferByteCount ByteCount
	provideMode                protocol.ProvideMode
	expirationTimeUnixMilli    *int64

	minUpdateByteCount ByteCount

	path TransferPath

	// per-contract stats entry. Stored here (not on the owning sequence)
	// because a sequence can have multiple open contracts in flight during
	// contract rollover; keeping the entry on the sequence would misattribute
	// acks/updates for a non-current contract to whichever contract is
	// currently active.
	contractStatsEntry *contractStatsEntry

	ackedByteCount   ByteCount
	unackedByteCount ByteCount

	// provideTlsCertificate is the PEM-encoded X.509 chain (leaf first)
	// that the destination committed to as its server TLS identity for
	// this contract. Empty when the destination did not publish a
	// certificate via `ContractManager.SetProvideTlsCertificate`. The
	// SendSequence uses this to verify the peer presented during the
	// per-peer TLS handshake against the platform-signed contract.
	provideTlsCertificate [][]byte
	// destinationClientPublicKey is the peer's 32-byte Ed25519
	// long-lived public identity key, as committed by the platform in
	// `Contract.destination_client_public_key`. The sender uses it to
	// (a) verify `destinationClientKeySignedTlsCertificate` against
	// `provideTlsCertificate` — only then is the cert chain admitted
	// to the per-peer session's trusted set — and (b) verify the
	// peer's post-handshake identity proof exchanged inside the per-
	// peer TLS session. Empty when the contract carries no key.
	destinationClientPublicKey []byte
	// destinationClientKeySignedTlsCertificate is the peer's Ed25519
	// signature over the canonical concatenation of every PEM block
	// in `provideTlsCertificate`. The signing key is the peer's
	// long-lived client identity key (private half held only by the
	// peer); the verifier is `destinationClientPublicKey`. Empty when
	// the contract carries no signature.
	destinationClientKeySignedTlsCertificate []byte
}

func newSequenceContract(log Logger, tag string, contract *protocol.Contract, minUpdateByteCount ByteCount, contractFillFraction float32) (*sequenceContract, error) {
	storedContract := &protocol.StoredContract{}
	err := ProtoUnmarshal(contract.StoredContractBytes, storedContract)
	if err != nil {
		return nil, err
	}

	contractId, err := IdFromBytes(storedContract.ContractId)
	if err != nil {
		return nil, err
	}

	path, err := TransferPathFromBytes(
		storedContract.SourceId,
		storedContract.DestinationId,
		storedContract.StreamId,
	)
	if err != nil {
		return nil, err
	}

	// The platform-signed `StoredContract.ProvideTlsCertificate` is the
	// authoritative cert commitment (signed under `storedContractHmac`); the
	// outer `Contract.ProvideTlsCertificate` is a convenience copy for
	// clients that don't unmarshal the stored bytes. Prefer the stored value;
	// fall back to the outer value only when the inner is missing.
	provideTlsCertificate := storedContract.ProvideTlsCertificate
	if len(provideTlsCertificate) == 0 && contract != nil {
		provideTlsCertificate = contract.ProvideTlsCertificate
	}

	// Same prefer-stored-fallback-to-outer convention for the destination's
	// client-identity public key and the destination's signature over the
	// cert chain (Option 1 of the long-lived-identity verification design).
	destinationClientPublicKey := storedContract.DestinationClientPublicKey
	if len(destinationClientPublicKey) == 0 && contract != nil {
		destinationClientPublicKey = contract.DestinationClientPublicKey
	}
	destinationClientKeySignedTlsCertificate := storedContract.DestinationClientKeySignedTlsCertificate
	if len(destinationClientKeySignedTlsCertificate) == 0 && contract != nil {
		destinationClientKeySignedTlsCertificate = contract.DestinationClientKeySignedTlsCertificate
	}

	c := &sequenceContract{
		log:                                      log,
		localId:                                  NewId(),
		tag:                                      tag,
		contract:                                 contract,
		contractId:                               contractId,
		transferByteCount:                        ByteCount(storedContract.TransferByteCount),
		effectiveTransferByteCount:               ByteCount(float32(storedContract.TransferByteCount) * contractFillFraction),
		provideMode:                              contract.ProvideMode,
		minUpdateByteCount:                       minUpdateByteCount,
		path:                                     path,
		ackedByteCount:                           ByteCount(0),
		unackedByteCount:                         ByteCount(0),
		provideTlsCertificate:                    provideTlsCertificate,
		destinationClientPublicKey:               destinationClientPublicKey,
		destinationClientKeySignedTlsCertificate: destinationClientKeySignedTlsCertificate,
	}
	if v := storedContract.ExpirationTimeUnixMilli; v != nil {
		d := *v
		c.expirationTimeUnixMilli = &d
	}
	return c, nil
}

// MessagePoolRootByteCount returns the pooled allocation size class backing
// message, or the slice capacity for a buffer that did not come from the pool.
func MessagePoolRootByteCount(message []byte) ByteCount {
	c := cap(message)
	switch c - MessagePoolMetaByteCount {
	case 2048, 4096, 16384, 32768, 65536:
		return ByteCount(c - MessagePoolMetaByteCount)
	default:
		return ByteCount(c)
	}
}

// receiveHoldItemOverheadByteCount is the fixed per-item cost a receive hold
// retains: the receiveItem, decoded Pack and Frame records, and the queue's
// maps and heap entries.
const receiveHoldItemOverheadByteCount = ByteCount(512)

// receiveHoldFrameRecordByteCount is the retained size of each decoded
// protocol.Frame record, including an empty frame.
const receiveHoldFrameRecordByteCount = ByteCount(96)

// receiveHoldRetainedByteCountMultiplier gives retained memory its own ceiling
// above the advertised message-byte window, with a 16 MiB minimum so a small
// hold can still carry small packs under loss and reordering.
const receiveHoldRetainedByteCountMultiplier = ByteCount(16)
const receiveHoldRetainedMinByteCount = ByteCount(16 * 1024 * 1024)

func receiveHoldRetainedMaxByteCount(maxByteCount ByteCount) ByteCount {
	if maxByteCount <= 0 {
		return maxByteCount
	}
	if math.MaxInt64/receiveHoldRetainedByteCountMultiplier < maxByteCount {
		return math.MaxInt64
	}
	return max(
		receiveHoldRetainedByteCountMultiplier*maxByteCount,
		receiveHoldRetainedMinByteCount,
	)
}

// receivePackRetainedByteCount is the retained allocation charge for a pack
// held out of order. The wire buffer's pool root, each decoded frame record and
// frame copy, the contract frame record and copy, and the fixed per-item
// overhead are charged; MessageByteCount only counts payload frame bytes and
// misses empty frames, frame records and contract frames.
func receivePackRetainedByteCount(receivePack *ReceivePack) ByteCount {
	if receivePack == nil {
		return 0
	}
	byteCount := MessagePoolRootByteCount(receivePack.TransferFrameBytes)
	if receivePack.Pack != nil {
		byteCount += ByteCount(len(receivePack.Pack.Frames)) * receiveHoldFrameRecordByteCount
		for _, frame := range receivePack.Pack.Frames {
			if frame != nil {
				byteCount += MessagePoolRootByteCount(frame.MessageBytes)
			}
		}
		if frame := receivePack.Pack.ContractFrame; frame != nil {
			byteCount += receiveHoldFrameRecordByteCount
			byteCount += MessagePoolRootByteCount(frame.MessageBytes)
		}
	}
	return byteCount + receiveHoldItemOverheadByteCount
}

func (self *sequenceContract) update(byteCount ByteCount) bool {
	if self.expired() {
		return false
	}
	effectiveByteCount := max(self.minUpdateByteCount, byteCount)

	if self.effectiveTransferByteCount < self.ackedByteCount+self.unackedByteCount+effectiveByteCount {
		// doesn't fit in contract
		// if self.log.V(1).Enabled() {
		self.log.Infof(
			"[%s]debit contract %s failed +%d->%d (%d/%d total %.1f%% full)\n",
			self.tag,
			self.contractId,
			effectiveByteCount,
			self.ackedByteCount+self.unackedByteCount+effectiveByteCount,
			self.ackedByteCount+self.unackedByteCount,
			self.effectiveTransferByteCount,
			100.0*float32(self.ackedByteCount+self.unackedByteCount)/float32(self.effectiveTransferByteCount),
		)
		// }
		return false
	}
	self.unackedByteCount += effectiveByteCount
	if self.log.V(1).Enabled() {
		self.log.Infof(
			"[%s]debit contract %s passed +%d->%d (%d/%d total %.1f%% full)\n",
			self.tag,
			self.contractId,
			effectiveByteCount,
			self.ackedByteCount+self.unackedByteCount,
			self.ackedByteCount+self.unackedByteCount,
			self.effectiveTransferByteCount,
			100.0*float32(self.ackedByteCount+self.unackedByteCount)/float32(self.effectiveTransferByteCount),
		)
	}
	return true
}

// ack credits `byteCount` against the contract, moving it from the unacked
// to the acked count. It panics when the unacked count does not cover the
// credit — an accounting violation that must never occur.
func (self *sequenceContract) ack(byteCount ByteCount) {
	effectiveByteCount := max(self.minUpdateByteCount, byteCount)

	if self.unackedByteCount < effectiveByteCount {
		// debug.PrintStack()
		panic(fmt.Errorf("Bad accounting %d <> %d", self.unackedByteCount, byteCount))
	}

	self.unackedByteCount -= effectiveByteCount
	self.ackedByteCount += effectiveByteCount
}

// unack releases `byteCount` from the contract's unacked count WITHOUT
// crediting ackedByteCount. It mirrors the effective-byte-count computation
// in update()/ack() so the released amount matches what was originally
// debited. Used when bytes are known to be undelivered (backstop drop of a
// retained item): the debit must be released so the contract can close, but
// the bytes must not be laundered into acked (billing) success.
func (self *sequenceContract) unack(byteCount ByteCount) {
	effectiveByteCount := max(self.minUpdateByteCount, byteCount)

	if self.unackedByteCount < effectiveByteCount {
		// Cumulative acks on the shared contract may already have covered
		// part of this debit; release only what remains instead of panicking.
		effectiveByteCount = self.unackedByteCount
	}

	self.unackedByteCount -= effectiveByteCount
}

type ForwardBufferSettings struct {
	IdleTimeout time.Duration

	SequenceBufferSize int

	WriteTimeout time.Duration

	// The most live forward sequences one client keeps. Each is a goroutine
	// and a SequenceBufferSize-slot channel, made in full, kept for IdleTimeout
	// after its last frame and charged to no budget, so without a cap a client
	// that forwards to many destinations keeps one of each per destination.
	// When a frame for a new destination finds the client at the cap, its
	// forwarder is held within its timeout, its Pack's context and the
	// buffer's, while the least recently active idle forward sequence is asked
	// to retire; past the timeout, or at a zero timeout, the frame is refused
	// like a full channel: false and a nil error, the frame still the caller's.
	// A sequence with a frame queued, being written or being handed over is
	// never retired, and frames for a destination that has a sequence never
	// wait here. Non-positive is unbounded.
	MaxSequenceCount int
}

type ForwardBuffer struct {
	ctx    context.Context
	client *Client

	forwardBufferSettings *ForwardBufferSettings

	mutex  sync.Mutex
	closed bool
	// destination -> forward sequence
	forwardSequences map[TransferPath]*ForwardSequence
	// activeForwardSequences retains workers after lookup removal until their
	// final queued ForwardPack drain has completed. Its size is what
	// MaxSequenceCount bounds.
	activeForwardSequences map[*ForwardSequence]bool
	// Closed and cleared under mutex when a forward sequence finishes, a
	// reclaim is declined or the buffer closes; forwarders waiting for a
	// sequence slot subscribe in the same locked scope as their check. Nil
	// with no waiter.
	sequenceAdmissionNotify chan struct{}
}

func NewForwardBuffer(ctx context.Context,
	client *Client,
	forwardBufferSettings *ForwardBufferSettings) *ForwardBuffer {
	return &ForwardBuffer{
		ctx:                    ctx,
		client:                 client,
		forwardBufferSettings:  forwardBufferSettings,
		forwardSequences:       map[TransferPath]*ForwardSequence{},
		activeForwardSequences: map[*ForwardSequence]bool{},
	}
}

// Pack enqueues `forwardPack` for delivery on the forward sequence keyed by
// its destination. On success the sequence takes ownership of the pack's
// frame bytes (returned to the message pool once the pack is forwarded or
// the sequence shuts down); on failure the caller retains ownership.
func (self *ForwardBuffer) Pack(forwardPack *ForwardPack, timeout time.Duration) (bool, error) {
	var forwardSequence *ForwardSequence
	var success bool
	var err error
	for i := 0; i < 2; i += 1 {
		select {
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		default:
		}
		var refused bool
		// the wait for a sequence slot is part of this frame's timeout
		forwardSequence, timeout, refused = self.openForwardSequence(forwardPack, forwardSequence, timeout)
		if refused {
			// like a full channel: the caller still owns the frame
			return false, nil
		}
		if forwardSequence == nil {
			return false, errors.New("Done.")
		}
		if success, err = forwardSequence.Pack(forwardPack, timeout); err == nil {
			return success, nil
		}
		// sequence closed
	}
	return success, err
}

// openForwardSequence finds or creates the forward sequence for the pack's
// destination. skip is a sequence the caller found closed: it is canceled and
// replaced.
//
// A new sequence takes one of the client's MaxSequenceCount slots, from its
// creation until runForwardSequence's cleanup has finished. A destination that
// has a sequence never waits here. When every slot is taken, the forwarder is
// held, as at a full channel: within its timeout, its Pack's context and the
// buffer's, holding no lock. While it waits it asks the client's least recently
// active idle forward sequence to retire now (ForwardSequence.Run's idle
// reclaim, the idle timeout's own close), whose exit admits it; a sequence
// with a frame queued, being written or being handed over is never retired.
// Past the timeout, or at a zero timeout, the frame is refused.
//
// Returns the sequence and what is left of timeout; or nil and true when it
// was refused; or nil and false when the buffer or the Pack is done.
func (self *ForwardBuffer) openForwardSequence(
	forwardPack *ForwardPack,
	skip *ForwardSequence,
	timeout time.Duration,
) (*ForwardSequence, time.Duration, bool) {
	wait := timeout != 0
	// armed at the first wait; nil, never firing, for a negative timeout
	var deadline <-chan time.Time
	var waitStart time.Time
	remainingTimeout := func() time.Duration {
		if waitStart.IsZero() {
			return timeout
		}
		return max(0, timeout-time.Since(waitStart))
	}
	for {
		var forwardSequence *ForwardSequence
		var notify <-chan struct{}
		done := false
		func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()
			if self.closed || forwardPack.Ctx.Err() != nil || self.ctx.Err() != nil {
				done = true
				return
			}
			if existing, ok := self.forwardSequences[forwardPack.Destination]; ok {
				if skip == nil || skip != existing {
					forwardSequence = existing
					return
				}
				existing.Cancel()
			}
			if maxCount := self.forwardBufferSettings.MaxSequenceCount; 0 < maxCount &&
				maxCount <= len(self.activeForwardSequences) {
				// subscribed in the same locked scope as the check
				if self.sequenceAdmissionNotify == nil {
					self.sequenceAdmissionNotify = make(chan struct{})
				}
				notify = self.sequenceAdmissionNotify
				return
			}
			forwardSequence = self.createForwardSequenceWithLock(forwardPack.Destination)
		}()
		if done {
			return nil, remainingTimeout(), false
		}
		if forwardSequence != nil {
			return forwardSequence, remainingTimeout(), false
		}
		if !wait {
			return nil, 0, true
		}
		if deadline == nil && 0 < timeout {
			waitStart = time.Now()
			deadline = time.After(timeout)
		}
		self.reclaimIdleForwardSequence()
		select {
		case <-notify:
		case <-deadline:
			wait = false
		case <-forwardPack.Ctx.Done():
		case <-self.ctx.Done():
		}
	}
}

// Creates the forward sequence for destination and starts its worker. The
// caller holds mutex and has found no sequence for destination and a free
// slot.
func (self *ForwardBuffer) createForwardSequenceWithLock(destination TransferPath) *ForwardSequence {
	forwardSequence := NewForwardSequence(
		self.ctx,
		self.client,
		destination,
		self.forwardBufferSettings,
	)
	if 0 < self.forwardBufferSettings.MaxSequenceCount {
		// a capped client's sequences answer a waiting forwarder's reclaim
		forwardSequence.forwardBuffer = self
		forwardSequence.idleReclaim = make(chan int64, 1)
	}
	self.forwardSequences[destination] = forwardSequence
	self.activeForwardSequences[forwardSequence] = true
	go self.runForwardSequence(destination, forwardSequence)
	return forwardSequence
}

// Asks this client's least recently active idle forward sequence, if any, to
// retire now. The sequence decides on its own loop: it retires only if it has
// been idle since it was chosen, as at its idle timeout, and otherwise
// declines, which notifies waiting forwarders so they can ask the next one. A
// sequence that declined with no activity since its pass is not asked again
// until a Pack opens on it (its idle condition's modification id moves) or it
// takes a frame. While a sequence is already retiring (canceled, closed idle
// or reclaimed, and not yet finished) none is asked: its exit frees a slot and
// notifies the waiters. A sequence already asked keeps the request and is the
// one chosen again until it retires or declines.
func (self *ForwardBuffer) reclaimIdleForwardSequence() {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	var candidate *ForwardSequence
	candidateIdleSince := int64(0)
	for forwardSequence := range self.activeForwardSequences {
		if forwardSequence.ctx.Err() != nil {
			return
		}
		if forwardSequence.idleReclaim == nil {
			continue
		}
		idleSince := forwardSequence.reclaimIdleSince.Load()
		if idleSince == 0 || (candidate != nil && candidateIdleSince <= idleSince) {
			continue
		}
		if declined := forwardSequence.reclaimDeclinedModId.Load(); declined != 0 &&
			declined == forwardSequence.idleCondition.Checkpoint()+1 {
			continue
		}
		candidate = forwardSequence
		candidateIdleSince = idleSince
	}
	if candidate != nil {
		select {
		case candidate.idleReclaim <- candidateIdleSince:
		default:
		}
	}
}

func (self *ForwardBuffer) notifySequenceAdmissionWithLock() {
	if self.sequenceAdmissionNotify != nil {
		close(self.sequenceAdmissionNotify)
		self.sequenceAdmissionNotify = nil
	}
}

// runForwardSequence owns one admitted worker through lookup removal and its
// final ForwardPack drain.
func (self *ForwardBuffer) runForwardSequence(
	destination TransferPath,
	forwardSequence *ForwardSequence,
) {
	defer func() {
		self.mutex.Lock()
		delete(self.activeForwardSequences, forwardSequence)
		// on every exit path, after cleanup and before done: the slot is free
		// for a forwarder waiting on MaxSequenceCount
		self.notifySequenceAdmissionWithLock()
		close(forwardSequence.done)
		self.mutex.Unlock()
	}()
	HandleError(func() {
		defer forwardSequence.Close()
		defer func() {
			self.mutex.Lock()
			if forwardSequence == self.forwardSequences[destination] {
				delete(self.forwardSequences, destination)
			}
			self.mutex.Unlock()
		}()
		forwardSequence.Run()
	})
}

func (self *ForwardBuffer) Close() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.closed = true
	// forwarders waiting for a sequence slot see the close
	self.notifySequenceAdmissionWithLock()
	// cancel all open sequences
	// the control of the sequence will close it
	for _, forwardSequence := range self.forwardSequences {
		forwardSequence.Cancel()
	}
}

func (self *ForwardBuffer) Cancel() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.closed = true
	self.notifySequenceAdmissionWithLock()
	// cancel all open sequences
	for _, forwardSequence := range self.forwardSequences {
		forwardSequence.Cancel()
	}
}

func (self *ForwardBuffer) Flush() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	// cancel all open sequences
	for _, forwardSequence := range self.forwardSequences {
		// if !destination.IsControlDestination() {
		forwardSequence.Cancel()
		// }
	}
}

type ForwardSequence struct {
	ctx    context.Context
	cancel context.CancelFunc
	// done closes after the owning ForwardBuffer removes the worker, closes its
	// route writer, and returns all queued message-pool ownership.
	done chan struct{}

	client    *Client
	clientId  Id
	clientTag string
	log       Logger

	destination TransferPath

	forwardBufferSettings *ForwardBufferSettings

	packMutex sync.Mutex
	packs     chan *ForwardPack

	idleCondition *IdleCondition
	// The owning buffer, set with idleReclaim when MaxSequenceCount bounds
	// it: a declined reclaim notifies its waiting forwarders. Nil otherwise.
	forwardBuffer *ForwardBuffer
	// The loop publishes, as it parks with no frame queued or being written,
	// the unix nanoseconds of its last frame, and zero while it has work; the
	// idle reclaim of ForwardBuffer.openForwardSequence reads it to choose the
	// least recently active idle sequence.
	reclaimIdleSince atomic.Int64
	// A request to retire now if still idle since the value it carries, from
	// a forwarder waiting for a sequence slot. Buffered one; a full channel
	// already holds a request. Nil for an uncapped buffer's sequence.
	idleReclaim chan int64
	// One more than the idle condition's modification id at which this
	// sequence last declined a reclaim with no activity since its pass; zero
	// when it has not, or has taken a frame since.
	reclaimDeclinedModId atomic.Uint64

	multiRouteWriter MultiRouteWriter
}

func NewForwardSequence(
	ctx context.Context,
	client *Client,
	destination TransferPath,
	forwardBufferSettings *ForwardBufferSettings) *ForwardSequence {
	cancelCtx, cancel := context.WithCancel(ctx)
	return &ForwardSequence{
		ctx:                   cancelCtx,
		cancel:                cancel,
		done:                  make(chan struct{}),
		client:                client,
		log:                   client.log,
		destination:           destination,
		forwardBufferSettings: forwardBufferSettings,
		packs:                 make(chan *ForwardPack, forwardBufferSettings.SequenceBufferSize),
		idleCondition:         NewIdleCondition(),
	}
}

// success, error
func (self *ForwardSequence) Pack(forwardPack *ForwardPack, timeout time.Duration) (bool, error) {
	self.packMutex.Lock()
	defer self.packMutex.Unlock()

	select {
	case <-forwardPack.Ctx.Done():
		return false, errors.New("Done.")
	case <-self.ctx.Done():
		return false, errors.New("Done.")
	default:
	}

	if !self.idleCondition.UpdateOpen() {
		return false, errors.New("Done.")
	}
	defer self.idleCondition.UpdateClose()

	if timeout < 0 {
		select {
		case <-forwardPack.Ctx.Done():
			return false, errors.New("Done.")
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		case self.packs <- forwardPack:
			return true, nil
		}
	} else if timeout == 0 {
		select {
		case <-forwardPack.Ctx.Done():
			return false, errors.New("Done.")
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		case self.packs <- forwardPack:
			return true, nil
		default:
			return false, nil
		}
	} else {
		select {
		case <-forwardPack.Ctx.Done():
			return false, errors.New("Done.")
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		case self.packs <- forwardPack:
			return true, nil
		case <-time.After(timeout):
			return false, nil
		}
	}
}

func (self *ForwardSequence) writeForwardPack(forwardPack *ForwardPack) {
	c := func() error {
		transferFrameBytes := forwardPack.TransferFrameBytes
		if DebugTransferCopyOnWrite {
			transferFrameBytes = MessagePoolCopy(transferFrameBytes)
		}
		defer MessagePoolReturn(transferFrameBytes)
		return self.multiRouteWriter.Write(
			self.ctx,
			MessagePoolShareReadOnly(transferFrameBytes),
			self.forwardBufferSettings.WriteTimeout,
		)
	}
	if self.log.V(2).Enabled() {
		TraceWithReturn(
			fmt.Sprintf("[f]multi route write %s->%s s(%s)", self.clientTag, self.destination.DestinationId, self.destination.StreamId),
			c,
		)
	} else {
		err := c()
		if err != nil {
			self.log.V(2).Infof("[f]drop = %s", err)
		}
	}
}

func (self *ForwardSequence) Run() {
	defer self.cancel()

	self.multiRouteWriter = self.client.RouteManager().OpenMultiRouteWriter(self.destination)
	defer self.client.RouteManager().CloseMultiRouteWriter(self.multiRouteWriter)

	// reusable idle timer (avoids a per-iteration time.After alloc on the
	// forward hot path). created already-fired; Reset before the blocking select
	// arms it (go1.23+ delivers no stale fire after Reset).
	idleTimer := time.NewTimer(0)
	defer idleTimer.Stop()

	lastPackTime := time.Now()
	// Idle life runs from the last frame taken, not from reclaim requests or
	// declined passes; Close failing on a pending Pack re-arms the next check.
	idleDeadline := lastPackTime.Add(self.forwardBufferSettings.IdleTimeout)
	// A capped buffer's idle reclaim (ForwardBuffer.openForwardSequence) and
	// the idle start this loop last published for it.
	idleReclaim := self.idleReclaim
	publishedIdleSince := int64(0)
	// A frame taken: not a reclaim candidate until the loop parks again.
	// Stored only on the change, never without a capped buffer.
	markBusy := func() {
		if publishedIdleSince != 0 {
			self.reclaimIdleSince.Store(0)
			publishedIdleSince = 0
		}
	}

	for {
		checkpointId := self.idleCondition.Checkpoint()
		if idleReclaim != nil {
			// What a forwarder waiting for a sequence slot reads to choose the
			// least recently active idle sequence; stored only when it changes,
			// which is a frame taken since the last park, so an earlier
			// decline no longer holds.
			if idleSince := lastPackTime.UnixNano(); idleSince != publishedIdleSince {
				self.reclaimIdleSince.Store(idleSince)
				self.reclaimDeclinedModId.Store(0)
				publishedIdleSince = idleSince
				if len(self.packs) == 0 && self.forwardBuffer != nil {
					self.forwardBuffer.mutex.Lock()
					self.forwardBuffer.notifySequenceAdmissionWithLock()
					self.forwardBuffer.mutex.Unlock()
				}
			}
		}
		if remaining := time.Until(idleDeadline); 0 < remaining {
			idleTimer.Reset(remaining)
		} else {
			idleTimer.Reset(0)
		}
		select {
		case <-self.ctx.Done():
			return
		case forwardPack, ok := <-self.packs:
			markBusy()
			if !ok {
				return
			}
			self.writeForwardPack(forwardPack)
			lastPackTime = time.Now()
			idleDeadline = lastPackTime.Add(self.forwardBufferSettings.IdleTimeout)
		case requestedIdleSince := <-idleReclaim:
			// A forwarder waiting for a sequence slot (MaxSequenceCount) asked
			// the least recently active idle sequence to retire now. It closes
			// as its idle timeout would, on the same conditions, and only if it
			// has taken no frame since it was chosen; the request is not
			// traffic and does not renew idle life. A frame already handed over
			// and not yet taken holds it too: a close now would drop it.
			idle := requestedIdleSince == publishedIdleSince && len(self.packs) == 0
			if idle && self.idleCondition.Close(checkpointId) {
				// A Pack that opened before the checkpoint may have queued its frame
				// between the emptiness check and Close. Close succeeds only after
				// every open Pack update has ended and refuses later ones, so any
				// frame already accepted is in the channel here and must be written
				// before the sequence exits.
				for {
					select {
					case forwardPack, ok := <-self.packs:
						if !ok {
							return
						}
						self.writeForwardPack(forwardPack)
					default:
						if self.log.V(1).Enabled() {
							self.log.Infof("[f]exit idle reclaim %s->%s s(%s)", self.clientTag, self.destination.DestinationId, self.destination.StreamId)
						}
						return
					}
				}
			}
			if idle && self.idleCondition.Checkpoint() == checkpointId {
				// Declined with no activity since this pass: only a Pack open
				// from before it holds the sequence. Not offered again until a
				// Pack opens on it or it takes a frame.
				self.reclaimDeclinedModId.Store(checkpointId + 1)
			}
			// the waiter asks the next one
			func() {
				self.forwardBuffer.mutex.Lock()
				defer self.forwardBuffer.mutex.Unlock()
				self.forwardBuffer.notifySequenceAdmissionWithLock()
			}()
		case <-idleTimer.C:
			done := false
			func() {
				self.packMutex.Lock()
				defer self.packMutex.Unlock()
				// idle timeout
				if self.idleCondition.Close(checkpointId) {
					done = true
				}
				// else there are pending updates
			}()
			if done {
				// close the sequence
				self.log.V(2).Infof("[f]exit idle timeout %s->%s s(%s)", self.clientTag, self.destination.DestinationId, self.destination.StreamId)
				return
			}
			// a pending Pack update held the sequence open; check again after
			// another idle period, not on every loop turn
			idleDeadline = time.Now().Add(self.forwardBufferSettings.IdleTimeout)
		}
	}
}

func (self *ForwardSequence) Close() {
	self.cancel()

	func() {
		self.packMutex.Lock()
		defer self.packMutex.Unlock()
		close(self.packs)
	}()

	// drain the channel: queued packs are owned by the sequence and must be
	// returned to the message pool
	func() {
		for {
			select {
			case forwardPack, ok := <-self.packs:
				if !ok {
					return
				}
				MessagePoolReturn(forwardPack.TransferFrameBytes)
			default:
				return
			}
		}
	}()
}

func (self *ForwardSequence) Cancel() {
	self.cancel()
}

type PeerAudit struct {
	startTime           time.Time
	lastModifiedTime    time.Time
	Abuse               bool
	BadContractCount    int
	DiscardedByteCount  ByteCount
	DiscardedCount      int
	BadMessageByteCount ByteCount
	BadMessageCount     int
	SendByteCount       ByteCount
	SendCount           int
	ResendByteCount     ByteCount
	ResendCount         int
}

func NewPeerAudit(startTime time.Time) *PeerAudit {
	return &PeerAudit{
		startTime:           startTime,
		lastModifiedTime:    startTime,
		BadContractCount:    0,
		DiscardedByteCount:  ByteCount(0),
		DiscardedCount:      0,
		BadMessageByteCount: ByteCount(0),
		BadMessageCount:     0,
		SendByteCount:       ByteCount(0),
		SendCount:           0,
		ResendByteCount:     ByteCount(0),
		ResendCount:         0,
	}
}

func (self *PeerAudit) badMessage(byteCount ByteCount) {
	self.BadMessageCount += 1
	self.BadMessageByteCount += byteCount
}

func (self *PeerAudit) discard(byteCount ByteCount) {
	self.DiscardedCount += 1
	self.DiscardedByteCount += byteCount
}

func (self *PeerAudit) badContract() {
	self.BadContractCount += 1
}

func (self *PeerAudit) received(byteCount ByteCount) {
	self.SendCount += 1
	self.SendByteCount += byteCount
}

func (self *PeerAudit) resend(byteCount ByteCount) {
	self.ResendCount += 1
	self.ResendByteCount += byteCount
}

type SequencePeerAudit struct {
	client           *Client
	log              Logger
	source           TransferPath
	maxAuditDuration time.Duration

	peerAudit *PeerAudit
}

func NewSequencePeerAudit(client *Client, source TransferPath, maxAuditDuration time.Duration) *SequencePeerAudit {
	return &SequencePeerAudit{
		client:           client,
		log:              client.log,
		source:           source,
		maxAuditDuration: maxAuditDuration,
		peerAudit:        nil,
	}
}

func (self *SequencePeerAudit) Update(callback func(*PeerAudit)) {
	auditTime := time.Now()

	if self.peerAudit != nil && self.maxAuditDuration <= auditTime.Sub(self.peerAudit.startTime) {
		self.Complete()
	}
	if self.peerAudit == nil {
		self.peerAudit = NewPeerAudit(auditTime)
	}

	callback(self.peerAudit)
	self.peerAudit.lastModifiedTime = auditTime
	// TODO auto complete the peer audit after timeout
}

func (self *SequencePeerAudit) Complete() {
	if self.peerAudit == nil {
		return
	}

	peerAudit := &protocol.PeerAudit{
		PeerId:              self.source.SourceId.Bytes(),
		StreamId:            self.source.StreamId.Bytes(),
		Duration:            uint64(math.Ceil((self.peerAudit.lastModifiedTime.Sub(self.peerAudit.startTime)).Seconds())),
		Abuse:               self.peerAudit.Abuse,
		BadContractCount:    uint64(self.peerAudit.BadContractCount),
		DiscardedByteCount:  uint64(self.peerAudit.DiscardedByteCount),
		DiscardedCount:      uint64(self.peerAudit.DiscardedCount),
		BadMessageByteCount: uint64(self.peerAudit.BadMessageByteCount),
		BadMessageCount:     uint64(self.peerAudit.BadMessageCount),
		SendByteCount:       uint64(self.peerAudit.SendByteCount),
		SendCount:           uint64(self.peerAudit.SendCount),
		ResendByteCount:     uint64(self.peerAudit.ResendByteCount),
		ResendCount:         uint64(self.peerAudit.ResendCount),
	}
	frame, err := ToFrame(peerAudit, DefaultProtocolVersion)
	if err != nil {
		self.log.Errorf("[c]could not create audit frame = %s", err)
		return
	}
	self.client.ClientOob().SendControl(
		[]*protocol.Frame{frame},
		func(resultFrames []*protocol.Frame, err error) {
			if err != nil {
				if ok, suppressed := auditSendErrThrottle.Allow(time.Now()); ok {
					if suppressed > 0 {
						self.log.Errorf("[c]audit send error = %s (%d suppressed)", err, suppressed)
					} else {
						self.log.Errorf("[c]audit send error = %s", err)
					}
				}
			}
		},
	)
	self.peerAudit = nil
}

// MessageByteCount returns the total byte count across all frames,
// including contract frames.
func MessageByteCount(frames []*protocol.Frame) ByteCount {
	// messageByteCount := ByteCount(0)
	// for _, frame := range frames {
	// 	if frame.MessageType != protocol.MessageType_TransferContract {
	// 		messageByteCount += ByteCount(len(frame.MessageBytes))
	// 	}
	// }
	// return messageByteCount
	messageByteCount := ByteCount(0)
	for _, frame := range frames {
		messageByteCount += ByteCount(len(frame.MessageBytes))
	}
	return messageByteCount
}

// func MessageFrames(frames []*protocol.Frame) []*protocol.Frame {
// 	messages := []*protocol.Frame{}
// 	for _, frame := range frames {
// 		if frame.MessageType != protocol.MessageType_TransferContract {
// 			messages = append(messages, frame)
// 		}
// 	}
// 	return messages
// }

// recordDestinationWrite counts a frame written to this sequence's destination
// and tracks silence for ACK traffic.
func (self *SendSequence) recordDestinationWrite(byteCount int, expectsAck bool) {
	control := self.destination.IsControlDestination()
	recordTransferDestinationSend(control, byteCount)
	if !expectsAck || self.sendBuffer == nil || control {
		return
	}
	now := time.Now()
	for !self.sendBuffer.yieldFor(self.destination.DestinationId).noteSend(byteCount, now.UnixNano()) {
		// pruning retired the record between lookup and update
	}
	self.sendBuffer.pruneDestinationYields(now)
}

// noteYieldAckedBytes counts a settled frame once, including after a selective ACK.
func (self *SendSequence) noteYieldAckedBytes(byteCount int) {
	if self.sendBuffer == nil || self.destination.IsControlDestination() {
		return
	}
	if existing, ok := self.sendBuffer.yields.Load(self.destination.DestinationId); ok {
		existing.(*destinationYield).noteAckedBytes(byteCount)
	}
}

// noteYieldLive records proof the destination is receiving without counting bytes.
func (self *SendSequence) noteYieldLive() {
	if self.sendBuffer == nil || self.destination.IsControlDestination() {
		return
	}
	for !self.sendBuffer.yieldFor(self.destination.DestinationId).noteLive(time.Now().UnixNano()) {
		// pruning retired the record between lookup and update
	}
}

// releaseRetained gives back exactly what admission charged for this item, once.
// An item that was never charged through admission (built directly) releases its
// current queue size, the historical behaviour.
func (self *SendSequence) releaseRetained(item *sendItem) {
	if item.retainedReleased {
		return
	}
	item.retainedReleased = true
	charge := item.retainedCharge
	if charge == 0 {
		charge = item.MessageByteCount()
	}
	item.retainedCharge = 0
	self.retainedByteCount -= charge
	transferMoreCounters.retainedBytes.Add(-int64(charge))
}
