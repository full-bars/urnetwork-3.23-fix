package connect

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	// "errors"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"fmt"

	// "slices"
	// "runtime/debug"
	mathrand "math/rand"

	"golang.org/x/exp/maps"

	// "google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

// oobErrThrottle rate-limits `[contract]oob err`. During a control-API outage
// every sequence's CreateContract round-trip fails, so on a provider carrying
// many sequences this is one of the highest-volume lines in the log — and the
// one most likely to push out the lines needed to diagnose the outage. It is
// package-level, not per-ContractManager, because the flood is across every
// manager at once; a per-instance limiter would still emit once per proxy per
// interval, which at fleet scale is not a limit at all.
var oobErrThrottle = newLogThrottle(time.Minute)

// shouldLogOobErr reports whether a `[contract]oob err` line may be emitted
// now. The second return is the number of lines suppressed since the previous
// allowed one, for the "(N suppressed)" tail; see shouldLogAuthErr in
// transport.go for the full contract on that value.
func shouldLogOobErr() (bool, int64) { return oobErrThrottle.Allow(time.Now()) }

// Contract counters for aggregate metrics in heartbeat
var contractsAcquired uint64
var contractsDenied uint64
var contractUtilSum uint64

func ContractMetricsSnapshot() (acquired, denied, utilSum uint64) {
	acquired = atomic.SwapUint64(&contractsAcquired, 0)
	denied = atomic.SwapUint64(&contractsDenied, 0)
	utilSum = atomic.SwapUint64(&contractUtilSum, 0)
	return acquired, denied, utilSum
}

// Per-destination denial backoff state.
type denialState struct {
	count      int
	lastDenial time.Time
}

// manage contracts which are embedded into each transfer sequence

type ContractKey struct {
	Destination       TransferPath
	IntermediaryIds   MultiHopId
	CompanionContract bool
	ForceStream       bool
	// EncryptionRole separates the contract queues of the two per-peer
	// encryption send sequences to the same destination: the client-role
	// sequence (normal application data) and the server-role sequence
	// (EncryptedControl carrier + server replies). Without this, both would
	// share one queue, and one sequence's exit-flush (`FlushContractQueue`
	// on idle) would discard the other's pending contracts — starving the
	// handshake carrier. Zero value is client, so non-encrypted traffic and
	// legacy/pushed contracts key the same as before.
	EncryptionRole sequenceTlsRole
	// EncryptionCompanion separates the contract queues of two same-role send
	// sequences differing only by session identity companion — the two
	// server-role reply carriers that echo a companion vs non-companion
	// initiator both ride the same EncryptionControlUseCompanion contract, so
	// `CompanionContract` alone doesn't separate them. Without this they share a
	// queue and starve each other on exit-flush, as `EncryptionRole` guards for
	// the client/server split. Zero value false, so non-encrypted and
	// legacy/pushed contracts key as before.
	EncryptionCompanion bool
}

func (self ContractKey) Legacy() ContractKey {
	return ContractKey{
		Destination: self.Destination,
	}
}

type ContractStatus struct {
	Key     ContractKey
	Error   *protocol.ContractError
	Premium bool
}

type ContractStatusFunction = func(ContractStatus *ContractStatus)

type contractStatusCallbackWorker struct {
	ctx                     context.Context
	cancel                  context.CancelFunc
	callback                ContractStatusFunction
	receiveContractStatuses chan *ContractStatus
}

func newContractStatusCallbackWorker(ctx context.Context, callback ContractStatusFunction, bufferSize int) *contractStatusCallbackWorker {
	callbackCtx, cancel := context.WithCancel(ctx)
	worker := &contractStatusCallbackWorker{
		ctx:                     callbackCtx,
		cancel:                  cancel,
		callback:                callback,
		receiveContractStatuses: make(chan *ContractStatus, bufferSize),
	}
	go HandleError(worker.run, cancel)
	return worker
}

func (self *contractStatusCallbackWorker) run() {
	for {
		select {
		case <-self.ctx.Done():
			return
		case contractStatus := <-self.receiveContractStatuses:
			if self.ctx.Err() != nil {
				return
			}
			HandleError(func() {
				self.callback(contractStatus)
			})
		}
	}
}

// Dispatch queues a contract status for the worker goroutine. Once the
// worker's context is canceled, statuses still queued are never delivered:
// an in-flight send may still enqueue one, but the worker's post-receive
// guard drops it. A status dequeued before cancellation is still delivered —
// cancellation can land between the guard and the callback.
func (self *contractStatusCallbackWorker) Dispatch(contractStatus *ContractStatus) {
	select {
	case <-self.ctx.Done():
	case self.receiveContractStatuses <- contractStatus:
	}
}

func (self *contractStatusCallbackWorker) Close() {
	self.cancel()
}

type ContractManagerStats struct {
	ContractOpenCount  int64
	ContractCloseCount int64
	// Close reports admitted past CloseReportQueueByteCount, and bytes
	// currently held past the share.
	CloseReportOverShareCount     int64
	CloseReportOverShareByteCount ByteCount
	// Contract requests not sent because unretired close reports held
	// ContractManagerSettings.CloseReportHoldByteCount or more.
	CloseReportHoldDropCount int64
	// Holds started by a rate-limited contract request, and requests a hold
	// did not send.
	CreateContractRateLimitHoldCount int64
	CreateContractRateLimitDropCount int64
	// contract id -> byte count
	ContractOpenByteCounts map[Id]ByteCount
	// contract id -> contract key
	ContractOpenKeys              map[Id]ContractKey
	ContractCloseByteCount        ByteCount
	ReceiveContractCloseByteCount ByteCount
}

func NewContractManagerStats() *ContractManagerStats {
	return &ContractManagerStats{
		ContractOpenCount:             0,
		ContractCloseCount:            0,
		ContractOpenByteCounts:        map[Id]ByteCount{},
		ContractOpenKeys:              map[Id]ContractKey{},
		ContractCloseByteCount:        0,
		ReceiveContractCloseByteCount: 0,
	}
}

// ContractOpenByteCount performs no synchronization of its own; call it on a
// snapshot taken from LocalStats rather than on a live manager's stats.
func (self *ContractManagerStats) ContractOpenByteCount() ByteCount {
	netContractOpenByteCount := ByteCount(0)
	for _, contractOpenByteCount := range self.ContractOpenByteCounts {
		netContractOpenByteCount += contractOpenByteCount
	}
	return netContractOpenByteCount
}

// Returns the HMAC tag for a stored contract in the format for the current
// time relative to settings.NetworkEventTimeChangeHmac. Before that time the
// tag is the legacy form, `mac.Sum(storedContractBytes)`: the contract bytes
// followed by HMAC(key, ""), a value of the key alone. At or after it the tag
// is the standard HMAC(key, storedContractBytes).
//
// Both connect and server/connect must use this helper so the cutover is
// consistent across client and server. The legacy tag is built in a new
// array, never in spare capacity behind the caller's bytes.
func SignStoredContract(settings *ContractManagerSettings, provideSecretKey []byte, storedContractBytes []byte) []byte {
	return signStoredContractAt(settings, provideSecretKey, storedContractBytes, time.Now())
}

// Choose the wire format using the signer's explicit policy time.
func signStoredContractAt(settings *ContractManagerSettings, provideSecretKey, storedContractBytes []byte, now time.Time) []byte {
	mac := hmac.New(sha256.New, provideSecretKey)
	if settings != nil && now.Before(settings.NetworkEventTimeChangeHmac) {
		// legacy, preserved for peers that predate the cutover. the full
		// slice expression makes Sum append into a new array.
		return mac.Sum(storedContractBytes[:len(storedContractBytes):len(storedContractBytes)])
	}
	mac.Write(storedContractBytes)
	return mac.Sum(nil)
}

// Validates a stored-contract HMAC tag against the provide secret key. The
// standard form always verifies. The legacy form verifies only before
// settings.NetworkEventTimeChangeHmac, while honest signers still emit it: its
// only key-dependent part is HMAC(key, ""), which does not depend on the
// contract, so one legacy tag lets its holder tag any bytes under that key.
// Nil settings name no cutover, so the legacy form never verifies. Empty
// contract bytes never verify, because their standard tag is that same
// key-only value.
func VerifyStoredContract(settings *ContractManagerSettings, provideSecretKey []byte, storedContractBytes []byte, storedContractHmac []byte) bool {
	return verifyStoredContractAt(settings, provideSecretKey, storedContractBytes, storedContractHmac, time.Now())
}

// Verify the negotiated representation at a specific policy time.
func verifyStoredContractAt(settings *ContractManagerSettings, provideSecretKey, storedContractBytes, storedContractHmac []byte, now time.Time) bool {
	if len(storedContractBytes) == 0 {
		return false
	}
	standardMac := hmac.New(sha256.New, provideSecretKey)
	standardMac.Write(storedContractBytes)
	if hmac.Equal(storedContractHmac, standardMac.Sum(nil)) {
		return true
	}
	if settings == nil || !now.Before(settings.NetworkEventTimeChangeHmac) {
		return false
	}
	legacyMac := hmac.New(sha256.New, provideSecretKey)
	// the full slice expression keeps Sum out of the caller's spare capacity
	return hmac.Equal(
		storedContractHmac,
		legacyMac.Sum(storedContractBytes[:len(storedContractBytes):len(storedContractBytes)]),
	)
}

func DefaultContractManagerSettings() *ContractManagerSettings {
	return DefaultContractManagerSettingsWithBufferSize(defaultTransferBufferSize)
}

func DefaultContractManagerSettingsWithBufferSize(bufferSize int) *ContractManagerSettings {
	// NETWORK EVENT: at the enable contracts date, all clients will require contracts
	// up to that time, contracts are optional for the sender and match for the receiver
	networkEventTimeEnableContracts, err := time.Parse(time.RFC3339, "2024-05-01T00:00:00Z")
	if err != nil {
		panic(err)
	}
	networkEventTimeChangeHmac, err := time.Parse(time.RFC3339, "2026-09-01T00:00:00Z")
	if err != nil {
		panic(err)
	}
	closeReportQueueByteCount := MemoryScaledByteCount(2*1024*1024, 512*1024)
	maxConcurrentCloseReportSyncs := 0
	if isLowMemoryBudget() {
		maxConcurrentCloseReportSyncs = 8
	}
	return &ContractManagerSettings{
		SequenceBufferSize:                bufferSize,
		InitialContractTransferByteCount:  mib(2),
		StandardContractTransferByteCount: mib(128),
		ContractTransferByteSeqScale:      3,

		NetworkEventTimeEnableContracts: networkEventTimeEnableContracts,
		NetworkEventTimeChangeHmac:      networkEventTimeChangeHmac,

		ProvidePingTimeout: 0,

		OriginContractLinger: 300 * time.Second,

		ContractStatsEpoch: 60 * time.Second,

		ContractQueueExpireTimeout: 120 * time.Second,

		MaxConcurrentCloseReportSyncs: maxConcurrentCloseReportSyncs,
		CloseReportQueueByteCount:     closeReportQueueByteCount,
		CloseReportHoldByteCount:      2 * closeReportQueueByteCount,

		CreateContractRateLimitBackoffMin: 5 * time.Second,
		CreateContractRateLimitBackoffMax: 10 * time.Second,
		CreateContractRateLimitJitter:     0.5,

		ProtocolVersion: DefaultProtocolVersion,
	}
}

func DefaultContractManagerSettingsNoNetworkEvents() *ContractManagerSettings {
	settings := DefaultContractManagerSettings()
	settings.NetworkEventTimeEnableContracts = time.Time{}
	settings.NetworkEventTimeChangeHmac = time.Time{}
	return settings
}

type ContractManagerSettings struct {
	SequenceBufferSize int

	// this should be enough to do a single ping
	InitialContractTransferByteCount  ByteCount
	StandardContractTransferByteCount ByteCount
	// scale up the contract size over this many contracts
	ContractTransferByteSeqScale uint64

	// enable contracts on the network
	// this can be removed after wide adoption
	NetworkEventTimeEnableContracts time.Time

	NetworkEventTimeChangeHmac time.Time

	// an active ping to the control fast-tracks any timeouts
	ProvidePingTimeout time.Duration

	// server-side companion policy: allow a return (companion) contract to be
	// created for up to this long after the origin contract in the opposite
	// direction was closed, so reply traffic can resume after the request side
	// goes idle. Reserved for future server-side enforcement.
	OriginContractLinger time.Duration

	// expire queued contracts that no sequence has taken within this window.
	// Bounds destinationContracts growth from orphans. <= 0 disables enqueue-age
	// expiry; signed absolute deadlines always apply.
	ContractQueueExpireTimeout time.Duration

	// MaxConcurrentCloseReportSyncs bounds simultaneous in-flight ControlSync
	// deliveries for close reports. <= 0 delivers every report immediately.
	// Low-memory targets default to 8 so queued reports stay as lightweight
	// count/identity records until an earlier delivery finishes.
	MaxConcurrentCloseReportSyncs int
	// CloseReportQueueByteCount is the byte share for unretired close reports
	// before admissions are counted over-share. Non-positive defaults to 2 MiB.
	CloseReportQueueByteCount ByteCount
	// CloseReportHoldByteCount is the byte ceiling on unretired close reports
	// (in share and past it) at which CreateContract stops issuing new
	// contract requests until reports retire below it. Non-positive defaults
	// to twice CloseReportQueueByteCount.
	CloseReportHoldByteCount ByteCount

	ProtocolVersion int

	// After a contract request is refused as a rate limit (a 429), this client
	// sends no contract request for a hold that starts at Min and doubles per
	// consecutive rate limit up to Max, spread by Jitter around that value.
	// Sequences keep waiting meanwhile. A nonpositive Min disables the hold.
	CreateContractRateLimitBackoffMin time.Duration
	CreateContractRateLimitBackoffMax time.Duration
	CreateContractRateLimitJitter     float64

	ContractStatsEpoch time.Duration

	// ProxyDescription is a human-readable identifier for the proxy this
	// manager's client runs behind (e.g. "proxy[15304] (203.0.113.21:1081)"
	// or "proxy[0] (direct)"). When set, contract lifecycle logs include it.
	ProxyDescription string
}

// ContractsEnabled is false before the enablement event time, while contracts
// are optional: senders may send without one and receivers accept traffic
// without one (see SendNoContract and ReceiveNoContract). A zero event time
// counts as enabled.
func (self *ContractManagerSettings) ContractsEnabled() bool {
	return self.NetworkEventTimeEnableContracts.Before(time.Now())
}

type ContractManager struct {
	ctx    context.Context
	client *Client

	settings *ContractManagerSettings

	mutex sync.Mutex

	// `provideSecretKeys` retains all keys until app restart (typically system restart)
	// this makes it faster for clients to reconnect with existing contracts
	// otherwise the client will have to time out the send sequence and flush its pending contracts
	provideSecretKeys map[protocol.ProvideMode][]byte
	provideModes      map[protocol.ProvideMode]bool
	// provide paused overrides the set provide modes
	providePaused  bool
	provideMonitor *Monitor

	destinationContracts map[ContractKey]*contractQueue

	receiveNoContractClientIds map[Id]bool
	sendNoContractClientIds    map[Id]bool

	contractStatusCallbacks *CallbackList[*contractStatusCallbackWorker]

	localStats *ContractManagerStats

	contractStatsLock      sync.Mutex
	contractStatsEntries   map[contractStatsKey]*contractStatsEntry
	contractStatsCallbacks *CallbackList[ContractStatsFunction]
	contractStatsStarted   bool

	controlSyncProvide    *ControlSync
	controlSyncProvideOob *ControlSyncOob

	// Close-report queue and hold state, protected by mutex.
	closeReportSyncMaxCount       int
	closeReportQueueByteCount     ByteCount
	closeReportHoldByteCount      ByteCount
	closeReportByteCount          ByteCount
	closeReportsByteCount         ByteCount
	closeReportOverShareByteCount ByteCount
	closeReportHeld               bool
	activeCloseReportSyncCount    int
	queuedCloseReports            []*closeReportDelivery

	// Rate-limit hold state, protected by mutex (transfer_contract_retry.go).
	createContractRateLimitStreak    int
	createContractRateLimitHolds     uint64
	createContractRateLimitHoldUntil time.Time

	// Per-destination denial backoff: destination ID -> denial state.
	denialCooldowns map[Id]denialState
}

const defaultCloseReportByteCount ByteCount = 256

// closeReportDelivery holds only counts and identity while waiting for a
// ControlSync slot; the protobuf frame is built only when delivery starts.
type closeReportDelivery struct {
	contractId       Id
	reportId         Id
	ackedByteCount   ByteCount
	unackedByteCount ByteCount
	checkpoint       bool
	opened           bool
	contractKey      ContractKey
	byteCount        ByteCount
	overShare        bool
}

func NewContractManagerWithDefaults(ctx context.Context, client *Client) *ContractManager {
	return NewContractManager(ctx, client, DefaultContractManagerSettings())
}

func NewContractManager(
	ctx context.Context,
	client *Client,
	settings *ContractManagerSettings,
) *ContractManager {
	if settings.ContractStatsEpoch <= 0 {
		settings.ContractStatsEpoch = 10 * time.Second
	}
	// at a minimum
	// - messages to/from the platform (ControlId) do not need a contract
	//   this is because the platform is needed to create contracts
	// - messages to self do not need a contract
	receiveNoContractClientIds := map[Id]bool{
		ControlId:         true,
		client.ClientId(): true,
	}
	sendNoContractClientIds := map[Id]bool{
		ControlId:         true,
		client.ClientId(): true,
	}

	closeReportQueueByteCount := settings.CloseReportQueueByteCount
	if closeReportQueueByteCount <= 0 {
		closeReportQueueByteCount = 2 * 1024 * 1024
	}
	closeReportHoldByteCount := settings.CloseReportHoldByteCount
	if closeReportHoldByteCount <= 0 {
		closeReportHoldByteCount = 2 * closeReportQueueByteCount
	}

	contractManager := &ContractManager{
		ctx:                        ctx,
		client:                     client,
		settings:                   settings,
		provideSecretKeys:          map[protocol.ProvideMode][]byte{},
		provideModes:               map[protocol.ProvideMode]bool{},
		providePaused:              false,
		provideMonitor:             NewMonitor(),
		destinationContracts:       map[ContractKey]*contractQueue{},
		receiveNoContractClientIds: receiveNoContractClientIds,
		sendNoContractClientIds:    sendNoContractClientIds,
		contractStatusCallbacks:    NewCallbackList[*contractStatusCallbackWorker](),
		localStats:                 NewContractManagerStats(),
		contractStatsEntries:       map[contractStatsKey]*contractStatsEntry{},
		contractStatsCallbacks:     NewCallbackList[ContractStatsFunction](),
		controlSyncProvide:         NewControlSync(ctx, client, "provide"),
		controlSyncProvideOob:      NewControlSyncOob(ctx, client, "provide-oob"),
		closeReportSyncMaxCount:    settings.MaxConcurrentCloseReportSyncs,
		closeReportQueueByteCount:  closeReportQueueByteCount,
		closeReportHoldByteCount:   closeReportHoldByteCount,
		closeReportByteCount:       defaultCloseReportByteCount,
		denialCooldowns:            map[Id]denialState{},
	}

	if client.ClientId() != ControlId {
		go HandleError(contractManager.providePing, client.Cancel)
	}

	go HandleError(contractManager.expireQueuedContracts, client.Cancel)

	return contractManager
}

// denialBackoffForCount returns the exponential backoff duration for the
// given denial count. The schedule is: 1st denial → 0 (no backoff),
// 2nd → 15 s, 3rd → 30 s, 4th → 60 s, 5th+ → 60s * 2^(count-4),
// capped at 5 minutes.
func denialBackoffForCount(count int) time.Duration {
	if count <= 1 {
		return 0
	}
	var d time.Duration
	switch {
	case count == 2:
		d = 15 * time.Second
	case count == 3:
		d = 30 * time.Second
	case count >= 7:
		// 60s * 2^3 already passes the cap. Returning before the shift
		// keeps a large count from overflowing to zero or a negative value.
		return 5 * time.Minute
	default:
		// Exponential growth from 60s base: 60s, 120s, 240s.
		d = 60 * time.Second * time.Duration(1<<(count-4))
	}
	if d > 5*time.Minute {
		d = 5 * time.Minute
	}
	return d
}

// DenialCooldownExpiry is how long a destination's denial state survives
// past its current backoff with no new denial. Exported so tests can
// reference it without duplicating the constant.
const DenialCooldownExpiry = 2 * time.Minute

// denialCooldownFor is how long denial state at count survives, measured
// from the last denial. It has to outlast the backoff itself: a flat
// DenialCooldownExpiry is shorter than the 120s and longer tiers, so the
// state expired before the retry that backoff was spacing out, the next
// denial reset the count, and the schedule cycled back to zero instead of
// climbing to its cap.
func denialCooldownFor(count int) time.Duration {
	return denialBackoffForCount(count) + DenialCooldownExpiry
}

// getDenialBackoff returns the exponential backoff duration for a
// destination that has been denying contracts. Returns 0 if no cooldown
// is active. Cooldown expires after DenialCooldownExpiry of inactivity.
func (self *ContractManager) getDenialBackoff(destId Id) time.Duration {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	ds, ok := self.denialCooldowns[destId]
	if !ok || ds.count == 0 {
		return 0
	}
	if time.Since(ds.lastDenial) > denialCooldownFor(ds.count) {
		delete(self.denialCooldowns, destId)
		return 0
	}
	return denialBackoffForCount(ds.count)
}

// noteDenial increments the denial count for a destination and records
// the current time. If the previous denial has expired, the count is
// reset before incrementing. Expired entries are also purged.
func (self *ContractManager) noteDenial(destId Id) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	// Purge expired entries to prevent unbounded memory growth.
	now := time.Now()
	for id, ds := range self.denialCooldowns {
		if now.Sub(ds.lastDenial) > denialCooldownFor(ds.count) {
			delete(self.denialCooldowns, id)
		}
	}

	ds := self.denialCooldowns[destId]
	// Reset count if the previous denial has expired.
	if ds.count > 0 && now.Sub(ds.lastDenial) > denialCooldownFor(ds.count) {
		ds.count = 0
	}
	ds.count++
	ds.lastDenial = now
	self.denialCooldowns[destId] = ds
}

// clearDenial resets the denial count for a destination (e.g. on
// successful contract acquisition).
func (self *ContractManager) clearDenial(destId Id) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	delete(self.denialCooldowns, destId)
}

func (self *ContractManager) providePing() {
	if self.settings.ProvidePingTimeout == 0 {
		return
	}

	// Wait for the client to finish wiring before our first send. This
	// goroutine is started from `NewContractManager`, which runs inside
	// `NewClientWithTag` before `initBuffers` constructs `sendBuffer`.
	// Without this gate the ping path can race the buffer wiring.
	select {
	case <-self.client.ReadyNotify():
	case <-self.ctx.Done():
		return
	}

	// used for logging states only
	logWait := false

	waitForProvide := func() bool {
		for {
			notify := self.provideMonitor.NotifyChannel()
			var provide bool
			func() {
				self.mutex.Lock()
				defer self.mutex.Unlock()

				if self.providePaused {
					provide = false
				} else {
					provide = self.provideModes[protocol.ProvideMode_Public] || self.provideModes[protocol.ProvideMode_PublicStream]
				}
			}()
			if provide {
				if logWait {
					logWait = false
					self.client.log.Infof("▶️ [contract] provide ping continue\n")
				}
				return true
			}
			if !logWait {
				logWait = true
				self.client.log.Infof("⏳ [contract] provide ping wait\n")
			}
			select {
			case <-self.ctx.Done():
				return false
			case <-notify:
			}
		}
	}

	lastPingTime := time.Time{}
	for {
		if !waitForProvide() {
			return
		}

		// uniform timeout with mean `ProvidePingTimeout`
		timeout := time.Duration(mathrand.Int63n(int64(2*self.settings.ProvidePingTimeout))) - time.Now().Sub(lastPingTime)
		if 0 < timeout {
			select {
			case <-self.ctx.Done():
				return
			case <-WakeupAfter(timeout, self.settings.ProvidePingTimeout):
			}
		} else {
			select {
			case <-self.ctx.Done():
				return
			default:
			}
		}

		ack := make(chan error)
		providePing := &protocol.ProvidePing{}
		frame, err := ToFrame(providePing, self.settings.ProtocolVersion)
		if err != nil {
			self.client.log.Infof("[contract]could not create provide ping frame = %s", err)
			return
		}
		self.client.SendControl(frame, func(err error) {
			select {
			case ack <- err:
			case <-self.ctx.Done():
			}
		})
		// wait for the ack before sending another ping
		select {
		case err := <-ack:
			if err != nil {
				self.client.log.Infof("[contract]provide ping err = %s\n", err)
			}
		case <-self.ctx.Done():
			return
		}
		lastPingTime = time.Now()
	}
}

// expireQueuedContracts periodically closes queued contracts that no sequence
// took within ContractQueueExpireTimeout and removes the emptied queues.
// On shutdown it immediately closes all still-pending contracts so their
// escrow is released rather than timing out server-side.
func (self *ContractManager) expireQueuedContracts() {
	timeout := self.settings.ContractQueueExpireTimeout
	// Absolute deadlines still retire idle reservations when enqueue-age
	// expiry is disabled. Poll independently enforces the exact deadline.
	interval := time.Minute
	if 0 < timeout {
		interval = max(time.Nanosecond, min(interval, timeout/2))
	}

	finalFlush := func() {
		pending := []*protocol.Contract{}
		func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()

			for contractKey, contractQueue := range self.destinationContracts {
				pending = append(pending, contractQueue.Flush(false)...)
				if contractQueue.IsDone() {
					delete(self.destinationContracts, contractKey)
				}
			}
		}()
		if 0 < len(pending) {
			self.client.log.V(1).Infof("[contract]closing %d pending contracts on close\n", len(pending))
			self.closeContracts(pending)
		}
	}

	for {
		select {
		case <-self.ctx.Done():
			finalFlush()
			return
		case <-self.client.Done():
			finalFlush()
			return
		case <-time.After(interval):
		}

		var minEnqueueTime time.Time
		if 0 < timeout {
			minEnqueueTime = time.Now().Add(-timeout)
		}
		expired := []*protocol.Contract{}
		func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()

			for contractKey, contractQueue := range self.destinationContracts {
				expired = append(expired, contractQueue.Expire(minEnqueueTime)...)
				if contractQueue.IsDone() {
					delete(self.destinationContracts, contractKey)
				}
			}
		}()
		if 0 < len(expired) {
			self.client.log.V(1).Infof("⌛ [contract] expired %d queued contracts\n", len(expired))
			self.closeContracts(expired)
		}
	}
}

func (self *ContractManager) StandardContractTransferByteCount() ByteCount {
	return self.settings.StandardContractTransferByteCount
}

// AddContractStatusCallback registers a callback for contract status events
// and returns the unsubscribe function. The caller must retain the returned
// function and invoke it on teardown — discarding it leaks the registration:
// the callback keeps receiving events, and its worker goroutine keeps
// running, until the manager's context is canceled (bounded by the manager's
// lifetime, not a process-lifetime leak). The callback runs on its own
// goroutine, never on the caller's.
func (self *ContractManager) AddContractStatusCallback(contractStatusCallback ContractStatusFunction) func() {
	worker := newContractStatusCallbackWorker(self.ctx, contractStatusCallback, self.settings.SequenceBufferSize)
	callbackId := self.contractStatusCallbacks.Add(worker)
	return func() {
		self.contractStatusCallbacks.Remove(callbackId)
		worker.Close()
	}
}

// ContractStatusFunction
func (self *ContractManager) contractStatus(contractStatus *ContractStatus) {
	for _, contractStatusCallback := range self.contractStatusCallbacks.Get() {
		contractStatusCallback.Dispatch(contractStatus)
	}
}

/*
// ReceiveFunction
func (self *ContractManager) Receive(source TransferPath, frames []*protocol.Frame, provideMode protocol.ProvideMode) {
	if source.IsControlSource() {
		for _, frame := range frames {
			self.handleControlFrame(nil, frame)
		}
	}
}
*/

func (self *ContractManager) HandleControlFrame(contractKey ContractKey, frame *protocol.Frame) error {
	switch frame.MessageType {
	case protocol.MessageType_TransferCreateContractResult:
		contracts, contractErrors := self.parseControlFrame(frame)
		for _, contract := range contracts {
			c := func() error {
				err := self.addContract(contractKey, contract)
				var contractStatus *ContractStatus
				if err != nil {
					// contract rejected
					contractError := protocol.ContractError_Trust
					contractStatus = &ContractStatus{
						Key:   contractKey,
						Error: &contractError,
					}
					self.contractStatus(contractStatus)
					return err
				} else {
					storedContract := &protocol.StoredContract{}
					err = ProtoUnmarshal(contract.StoredContractBytes, storedContract)
					if err != nil {
						contractError := protocol.ContractError_Invalid
						contractStatus = &ContractStatus{
							Key:   contractKey,
							Error: &contractError,
						}
						self.contractStatus(contractStatus)
						return err
					} else {
						premium := false
						if storedContract.Priority != nil {
							premium = 0 < *storedContract.Priority
						}
						contractStatus = &ContractStatus{
							Key:     contractKey,
							Premium: premium,
						}

						self.contractStatus(contractStatus)
						proxyTag := ""
						if self.settings != nil && self.settings.ProxyDescription != "" {
							proxyTag = " | " + self.settings.ProxyDescription
						}
						if QuietLog() {
							noteQuietContractEvent(time.Now(), fmt.Sprintf("[contract] acquired%s size=%s destination=%s",
								proxyTag,
								ByteCountHumanReadable(ByteCount(storedContract.GetTransferByteCount())),
								contractKey.Destination.DestinationId))
						} else {
							self.client.log.Infof("💚 [contract] acquired%s size=%s destination=%s\n",
								proxyTag,
								ByteCountHumanReadable(ByteCount(storedContract.GetTransferByteCount())),
								contractKey.Destination.DestinationId)
						}
						contractsOpenedTotal.Add(1)
						contractsOpenedByteTotal.Add(uint64(storedContract.GetTransferByteCount()))
						atomic.AddUint64(&contractsAcquired, 1)
						self.clearDenial(contractKey.Destination.DestinationId)
						return nil
					}
				}
			}
			if self.client.log.V(2).Enabled() {
				TraceWithReturn(
					"[contract]add",
					c,
				)
			} else {
				c()
			}
		}
		if 0 < len(contractErrors) {
			// One refusal per frame. Counting each error in a multi-error
			// frame skipped backoff tiers.
			self.noteDenial(contractKey.Destination.DestinationId)
		}
		proxyTag := ""
		if self.settings != nil && self.settings.ProxyDescription != "" {
			proxyTag = " | " + self.settings.ProxyDescription
		}
		for _, contractError := range contractErrors {
			self.client.log.Infof("⛔ [contract] denied%s = %s destination=%s\n", proxyTag, contractError, contractKey.Destination.DestinationId)
			atomic.AddUint64(&contractsDenied, 1)
			contractsDeniedTotal.Add(1)
			c := func() {
				contractStatus := &ContractStatus{
					Key:   contractKey,
					Error: &contractError,
				}

				self.contractStatus(contractStatus)
			}
			if self.client.log.V(2).Enabled() {
				Trace(
					fmt.Sprintf("[contract]error = %s", contractError),
					c,
				)
			} else {
				c()
			}
		}
	}
	return nil
}

// frames are verified before calling to be from source ControlId
func (self *ContractManager) parseControlFrame(frame *protocol.Frame) (
	contracts []*protocol.Contract,
	contractErrors []protocol.ContractError,
) {
	addResult := func(v *protocol.CreateContractResult) {
		if contractError := v.Error; contractError != nil {
			contractErrors = append(contractErrors, *contractError)
		} else if contract := v.Contract; contract != nil {
			storedContract := &protocol.StoredContract{}
			err := ProtoUnmarshal(contract.StoredContractBytes, storedContract)
			if err != nil {
				return
			}

			contracts = append(contracts, contract)
		}
	}

	switch frame.MessageType {
	case protocol.MessageType_TransferCreateContractResult:
		b := make([]byte, len(frame.MessageBytes))
		copy(b, frame.MessageBytes)
		r := &protocol.CreateContractResult{}
		err := ProtoUnmarshal(b, r)
		if err == nil {
			addResult(r)
		}
	}
	return
}

// GetProvideSecretKeys returns a copy of the map; the key byte slices are
// shared with the manager, so they must not be mutated.
func (self *ContractManager) GetProvideSecretKeys() map[protocol.ProvideMode][]byte {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	return maps.Clone(self.provideSecretKeys)
}

// LoadProvideSecretKeys adds persisted keys to the retained set. Keys are
// retained until process restart so reconnecting clients can reuse their
// contracts without timing out their send sequence.
func (self *ContractManager) LoadProvideSecretKeys(provideSecretKeys map[protocol.ProvideMode][]byte) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	for provideMode, provideSecretKey := range provideSecretKeys {
		self.provideSecretKeys[provideMode] = provideSecretKey
	}
}

func (self *ContractManager) InitProvideSecretKeys() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	for i, _ := range protocol.ProvideMode_name {
		provideMode := protocol.ProvideMode(i)
		provideSecretKey, ok := self.provideSecretKeys[provideMode]
		if !ok {
			// generate a new key
			provideSecretKey = make([]byte, 32)
			_, err := rand.Read(provideSecretKey)
			if err != nil {
				panic(err)
			}
			self.provideSecretKeys[provideMode] = provideSecretKey
		}
	}
}

// SetProvidePaused pauses or resumes providing. The manager mutex makes the
// change visible to concurrent readers such as providePing and Verify.
func (self *ContractManager) SetProvidePaused(providePaused bool) bool {
	changed := false
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		if self.providePaused != providePaused {
			self.providePaused = providePaused
			self.provideMonitor.NotifyAll()
			changed = true
		}
	}()
	if changed {
		if provideFrame, err := self.provideFrame(); err == nil && provideFrame != nil {
			self.controlSyncProvide.Send(
				provideFrame,
				nil,
				nil,
			)
		}
		return true
	}
	return false
}

// IsProvidePaused may be called concurrently with SetProvidePaused.
func (self *ContractManager) IsProvidePaused() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	return self.providePaused
}

// provideFrame builds the provide that registers the current provide keys, and
// advertises whether this client serves post-quantum encryption sessions
// (`EncryptionSessionManager.ServesPostQuantumEncryption`), which the platform
// records with the provide.
func (self *ContractManager) provideFrame() (*protocol.Frame, error) {
	// read before taking the manager lock: the session manager has its own
	postQuantumEncryption := false
	if encryptionSessionManager := self.client.EncryptionSessionManager(); encryptionSessionManager != nil {
		postQuantumEncryption = encryptionSessionManager.ServesPostQuantumEncryption()
	}

	self.mutex.Lock()
	defer self.mutex.Unlock()

	var provide *protocol.Provide
	if self.providePaused {
		// pause stops providing to public/ff only.
		// keep ProvideMode_Stream to allow return traffic and
		// ProvideMode_Network so network peers never fall back to stream, if set
		provideKeys := []*protocol.ProvideKey{}
		for provideMode, allow := range self.provideModes {
			if allow && (provideMode == protocol.ProvideMode_Stream || provideMode == protocol.ProvideMode_Network) {
				provideSecretKey, ok := self.provideSecretKeys[provideMode]
				if ok {
					provideKeys = append(provideKeys, &protocol.ProvideKey{
						Mode:             provideMode,
						ProvideSecretKey: provideSecretKey,
					})
				} else {
					self.client.log.Infof("[contract]missing provide key for %d. Will omit.\n", provideMode)
				}
			}
		}

		provide = &protocol.Provide{
			Keys:                  provideKeys,
			PostQuantumEncryption: postQuantumEncryption,
		}
	} else {
		provideKeys := []*protocol.ProvideKey{}
		for provideMode, allow := range self.provideModes {
			if allow {
				provideSecretKey, ok := self.provideSecretKeys[provideMode]
				if ok {
					provideKeys = append(provideKeys, &protocol.ProvideKey{
						Mode:             provideMode,
						ProvideSecretKey: provideSecretKey,
					})
				} else {
					self.client.log.Infof("[contract]missing provide key for %d. Will omit.\n", provideMode)
				}
			}
		}

		provide = &protocol.Provide{
			Keys:                  provideKeys,
			PostQuantumEncryption: postQuantumEncryption,
		}
	}
	provideFrame, err := ToFrame(provide, self.settings.ProtocolVersion)
	if err != nil {
		self.client.log.Infof("[contract]could not create provide frame = %s", err)
		return nil, err
	}
	return provideFrame, nil
}

func (self *ContractManager) SetProvideModesWithReturnTraffic(provideModes map[protocol.ProvideMode]bool) {
	self.SetProvideModesWithReturnTrafficWithAckCallback(provideModes, func(err error) {})
}

// clients must enable `ProvideMode_Stream` to allow return traffic
func (self *ContractManager) SetProvideModesWithReturnTrafficWithAckCallback(provideModes map[protocol.ProvideMode]bool, ackCallback func(err error)) {
	updatedProvideModes := map[protocol.ProvideMode]bool{}
	maps.Copy(updatedProvideModes, provideModes)
	updatedProvideModes[protocol.ProvideMode_Stream] = true
	self.SetProvideModesWithAckCallback(updatedProvideModes, ackCallback)
}

func (self *ContractManager) SetProvideModes(provideModes map[protocol.ProvideMode]bool) {
	self.SetProvideModesWithAckCallback(provideModes, func(err error) {})
}

// applyProvideModes generates any missing provide secret keys and updates the
// active provide modes. The provide frame must be (re)sent afterward to register
// the change with the platform.
func (self *ContractManager) applyProvideModes(provideModes map[protocol.ProvideMode]bool) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	// keep all keys (see note on `provideSecretKeys`)
	for provideMode, allow := range provideModes {
		if allow {
			provideSecretKey, ok := self.provideSecretKeys[provideMode]
			if !ok {
				// generate a new key
				provideSecretKey = make([]byte, 32)
				_, err := rand.Read(provideSecretKey)
				if err != nil {
					panic(err)
				}
				self.provideSecretKeys[provideMode] = provideSecretKey
			}
		}
	}

	self.provideModes = maps.Clone(provideModes)
	self.provideMonitor.NotifyAll()
}

// SetProvideModesWithAckCallback registers the change over the in-band control
// sync. The ack callback fires once per call — synchronously with the error
// when the provide frame cannot be built, otherwise asynchronously when the
// control send completes — and an in-band ack means the frame was delivered,
// not that the platform has committed the secret; use the out-of-band variant
// when registration must be confirmed.
func (self *ContractManager) SetProvideModesWithAckCallback(provideModes map[protocol.ProvideMode]bool, ackCallback func(err error)) {
	self.applyProvideModes(provideModes)
	if provideFrame, err := self.provideFrame(); err != nil {
		ackCallback(err)
	} else if provideFrame != nil {
		self.controlSyncProvide.Send(
			provideFrame,
			nil,
			ackCallback,
		)
	} else {
		ackCallback(nil)
	}
}

// SetProvideModesWithReturnTrafficWithOobAckCallback is like
// SetProvideModesWithReturnTrafficWithAckCallback, but registers the provide via
// the out-of-band control, so the ack means the platform has committed the
// provide secret (the in-band control ack only means the message was delivered).
// Use this when a caller must wait for the secret to be registered before using
// the client — e.g. the return path of a multi-client client, whose companion
// (Stream) contracts are verified against this secret.
func (self *ContractManager) SetProvideModesWithReturnTrafficWithOobAckCallback(provideModes map[protocol.ProvideMode]bool, ackCallback func(err error)) {
	updatedProvideModes := map[protocol.ProvideMode]bool{}
	maps.Copy(updatedProvideModes, provideModes)
	updatedProvideModes[protocol.ProvideMode_Stream] = true
	self.SetProvideModesWithOobAckCallback(updatedProvideModes, ackCallback)
}

// SetProvideModesWithOobAckCallback registers the change over the out-of-band
// control sync, where the ack means the platform has committed the provide
// secret rather than merely delivered the message.
func (self *ContractManager) SetProvideModesWithOobAckCallback(provideModes map[protocol.ProvideMode]bool, ackCallback func(err error)) {
	self.applyProvideModes(provideModes)
	if provideFrame, err := self.provideFrame(); err != nil {
		ackCallback(err)
	} else if provideFrame != nil {
		self.controlSyncProvideOob.Send(
			provideFrame,
			ackCallback,
		)
	} else {
		ackCallback(nil)
	}
}

func (self *ContractManager) GetProvideModes() map[protocol.ProvideMode]bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	return maps.Clone(self.provideModes)
}

// Verify is the provider-side check applied before accepting a contract
// presented by a remote client.
func (self *ContractManager) Verify(storedContractHmac []byte, storedContractBytes []byte, provideMode protocol.ProvideMode) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	// when paused, only allow ProvideMode_Stream for return traffic and
	// ProvideMode_Network for network peers (pause stops public/ff only)
	if self.providePaused && provideMode != protocol.ProvideMode_Stream && provideMode != protocol.ProvideMode_Network {
		return false
	}

	if !self.provideModes[provideMode] {
		return false
	}

	provideSecretKey, ok := self.provideSecretKeys[provideMode]
	if !ok {
		// provide mode is not enabled
		return false
	}

	// The standard form always verifies. The legacy form verifies only before
	// settings.NetworkEventTimeChangeHmac, because one legacy tag lets its holder
	// tag any bytes under this key.
	return VerifyStoredContract(self.settings, provideSecretKey, storedContractBytes, storedContractHmac)
}

// GetProvideSecretKey returns the secret key for a provide mode; the second
// result is false when the mode is not enabled or no key has been generated
// for it.
func (self *ContractManager) GetProvideSecretKey(provideMode protocol.ProvideMode) ([]byte, bool) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	if !self.provideModes[provideMode] {
		return nil, false
	}

	provideSecretKey, ok := self.provideSecretKeys[provideMode]
	return provideSecretKey, ok
}

func (self *ContractManager) RequireProvideSecretKey(provideMode protocol.ProvideMode) []byte {
	secretKey, ok := self.GetProvideSecretKey(provideMode)
	if !ok {
		panic(fmt.Errorf("Missing provide secret for %s", provideMode))
	}
	return secretKey
}

// AddNoContractPeer registers a peer client id as a no-contract peer.
// No-contract is mutual — both sides must register each other.
func (self *ContractManager) AddNoContractPeer(clientId Id) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.sendNoContractClientIds[clientId] = true
	self.receiveNoContractClientIds[clientId] = true
}

func (self *ContractManager) SendNoContract(destinationId Id) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	if allow, ok := self.sendNoContractClientIds[destinationId]; ok {
		return allow
	}

	if !self.settings.ContractsEnabled() {
		return true
	}

	return false
}

func (self *ContractManager) ReceiveNoContract(sourceId Id) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	if allow, ok := self.receiveNoContractClientIds[sourceId]; ok {
		return allow
	}

	if !self.settings.ContractsEnabled() {
		return true
	}

	return false
}

func (self *ContractManager) TakeContract(
	ctx context.Context,
	contractKey ContractKey,
	timeout time.Duration,
) *protocol.Contract {
	contractQueue := self.openContractQueue(contractKey)
	defer self.closeContractQueue(contractKey)

	enterTime := time.Now()
	for {
		notify := contractQueue.updateMonitor.NotifyChannel()
		var minEnqueueTime time.Time
		if 0 < self.settings.ContractQueueExpireTimeout {
			minEnqueueTime = time.Now().Add(-self.settings.ContractQueueExpireTimeout)
		}
		contract, expired := contractQueue.Poll(minEnqueueTime)
		if 0 < len(expired) {
			self.closeContracts(expired)
		}

		if contract != nil {
			storedContract := &protocol.StoredContract{}
			if err := ProtoUnmarshal(contract.StoredContractBytes, storedContract); err == nil {
				if contractId, err := IdFromBytes(storedContract.ContractId); err == nil {
					func() {
						self.mutex.Lock()
						defer self.mutex.Unlock()

						self.localStats.ContractOpenCount += 1
						self.localStats.ContractOpenByteCounts[contractId] = ByteCount(storedContract.TransferByteCount)
						self.localStats.ContractOpenKeys[contractId] = contractKey
					}()
				}
			}

			return contract
		}

		if timeout < 0 {
			select {
			case <-self.ctx.Done():
				return nil
			case <-ctx.Done():
				return nil
			case <-notify:
			}
		} else if timeout == 0 {
			return nil
		} else {
			remainingTimeout := enterTime.Add(timeout).Sub(time.Now())
			if remainingTimeout <= 0 {
				return nil
			}
			select {
			case <-self.ctx.Done():
				return nil
			case <-ctx.Done():
				return nil
			case <-notify:
			case <-time.After(remainingTimeout):
				return nil
			}
		}
	}
}

func (self *ContractManager) addContract(contractKey ContractKey, contract *protocol.Contract) error {
	storedContract := &protocol.StoredContract{}
	err := ProtoUnmarshal(contract.StoredContractBytes, storedContract)
	if err != nil {
		return err
	}

	if Id(storedContract.SourceId) != self.client.ClientId() {
		return fmt.Errorf("Contract source must be this client: %s<>%s", Id(storedContract.SourceId), self.client.ClientId())
	}

	self.client.log.V(1).Infof("[contract]add %s %s\n", self.client.ClientId(), contractKey.Destination)

	func() {
		contractQueue := self.openContractQueue(contractKey)
		defer self.closeContractQueue(contractKey)
		contractQueue.Add(contract, storedContract)
	}()

	return nil
}

// CreateContract requests a new contract over the out-of-band control. Each
// round-trip feeds the backend degradation state so the send sequence skips
// issuing new requests while the backend is degraded (see isBackendDegraded).
func (self *ContractManager) CreateContract(contractKey ContractKey, contractSeqIndex uint64, minByteCount ByteCount) {
	sentHoldCount, ok := self.admitCreateContract(time.Now())
	if !ok {
		return
	}

	// look at destinationContracts and last contract to get previous contract id
	self.openContractQueue(contractKey)
	defer self.closeContractQueue(contractKey)

	streamVersion := uint32(DefaultStreamVersion)

	createContract := &protocol.CreateContract{
		DestinationId:     contractKey.Destination.DestinationId.Bytes(),
		IntermediaryIds:   contractKey.IntermediaryIds.Bytes(),
		TransferByteCount: uint64(self.contractByteCount(contractSeqIndex, minByteCount)),
		Companion:         contractKey.CompanionContract,
		ForceStream:       &contractKey.ForceStream,
		StreamVersion:     &streamVersion,
	}
	frame, err := ToFrame(createContract, self.settings.ProtocolVersion)
	if err != nil {
		self.client.log.Infof("[contract]could not create contract frame = %s", err)
		return
	}

	self.client.log.V(1).Infof("[contract]create %s %s\n", self.client.ClientId(), contractKey.Destination)

	sent := time.Now()
	self.client.ClientOob().SendControl(
		[]*protocol.Frame{frame},
		func(resultFrames []*protocol.Frame, err error) {
			if err == nil {
				noteBackendSuccess()
				self.noteCreateContractCompleted()
				// Only a direct platform reply can supply a clock sample. A peer can replay a contract.
				self.client.platformClock.observeContractIds(createContractResultContractIds(resultFrames), sent, time.Now())
				// [contract] acquired is logged in HandleControlFrame on the
				// actual contract-success branch, not here: err==nil only means
				// the control request round-tripped; the result may still carry a
				// ContractError (denial). Logging here would double-log denials.
				for _, resultFrame := range resultFrames {
					self.HandleControlFrame(contractKey, resultFrame)
				}
			} else {
				select {
				case <-self.client.Done():
					// no need to log warnings when the client closes
				default:
					if controlRateLimited(err) {
						// the platform answered, so this says nothing about
						// the backend: hold only this client
						hold := self.noteCreateContractRateLimited(sentHoldCount, time.Now())
						if ok, suppressed := oobRateLimitThrottle.Allow(time.Now()); ok {
							self.client.log.Infof("⚠️ [contract]oob rate limited, hold %s = %s (%d suppressed)\n", hold, err, suppressed)
						}
						return
					}
					noteBackendFailure()
					// an exhausted request's own message names no cause: the
					// line names the causes its attempts retained
					// (httpRequestErrorWithCauses)
					if ok, suppressed := shouldLogOobErr(); ok {
						if suppressed > 0 {
							self.client.log.Infof("⚠️ [contract]oob err = %s (%d suppressed)\n", httpRequestErrorWithCauses(err), suppressed)
						} else {
							self.client.log.Infof("⚠️ [contract]oob err = %s\n", httpRequestErrorWithCauses(err))
						}
					}
				}
			}
		},
	)
}

func (self *ContractManager) contractByteCount(contractSeqIndex uint64, minByteCount ByteCount) ByteCount {
	scale := self.settings.ContractTransferByteSeqScale
	if scale == 0 {
		return max(self.settings.StandardContractTransferByteCount, minByteCount)
	}
	targetByteCount := func() ByteCount {
		if scale <= contractSeqIndex {
			return self.settings.StandardContractTransferByteCount
		} else {
			// lerp between initial and standard
			return self.settings.InitialContractTransferByteCount + ByteCount(
				(contractSeqIndex*uint64(self.settings.StandardContractTransferByteCount-self.settings.InitialContractTransferByteCount))/scale,
			)
		}
	}()
	return max(targetByteCount, minByteCount)
}

func (self *ContractManager) CheckpointContract(
	contractId Id,
	ackedByteCount ByteCount,
	unackedByteCount ByteCount,
) {
	self.CloseContractWithCheckpoint(contractId, ackedByteCount, unackedByteCount, true)
}

// newCloseContract builds the message one close report sends, with a fresh
// ReportId. It is a pure function of its inputs so the identity is testable
// without a transport, and so no caller can accidentally omit it.
func newCloseContract(
	contractId Id,
	ackedByteCount ByteCount,
	unackedByteCount ByteCount,
	checkpoint bool,
) *protocol.CloseContract {
	return &protocol.CloseContract{
		ContractId:       contractId.Bytes(),
		AckedByteCount:   uint64(ackedByteCount),
		UnackedByteCount: uint64(unackedByteCount),
		Checkpoint:       checkpoint,
		ReportId:         NewId().Bytes(),
	}
}

// closeContractLine renders the close report line. The marker leads the line so
// `[contract] closed` and `[contract] checkpointed` stay contiguous tokens: both
// are quoted in LOG_REFERENCE.md and the release notes, and a parser matching
// them must keep working.
func closeContractLine(
	checkpoint bool,
	ackedByteCount ByteCount,
	allottedByteCount ByteCount,
	util float64,
	destination Id,
) string {
	return closeContractLineWithProxy(checkpoint, ackedByteCount, allottedByteCount, util, destination, "")
}

func closeContractLineWithProxy(
	checkpoint bool,
	ackedByteCount ByteCount,
	allottedByteCount ByteCount,
	util float64,
	destination Id,
	proxyDescription string,
) string {
	emoji, action := "🚪", "closed"
	if checkpoint {
		emoji, action = "📍", "checkpointed"
	}
	proxyTag := ""
	if proxyDescription != "" {
		proxyTag = " | " + proxyDescription
	}
	return fmt.Sprintf("%s [contract] %s%s acked=%s allotted=%s util=%.0f%% destination=%s",
		emoji,
		action,
		proxyTag,
		ByteCountHumanReadable(ackedByteCount),
		ByteCountHumanReadable(allottedByteCount),
		util,
		destination)
}

func (self *ContractManager) CloseContract(
	contractId Id,
	ackedByteCount ByteCount,
	unackedByteCount ByteCount,
) {
	self.CloseContractWithCheckpoint(contractId, ackedByteCount, unackedByteCount, false)
}

func (self *ContractManager) CloseContractWithCheckpoint(
	contractId Id,
	ackedByteCount ByteCount,
	unackedByteCount ByteCount,
	checkpoint bool,
) {
	opened := false
	var contractKey ContractKey
	var allottedByteCount ByteCount

	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		if allotted, ok := self.localStats.ContractOpenByteCounts[contractId]; ok {
			// opened via the contract manager
			opened = true
			allottedByteCount = allotted
			contractKey = self.localStats.ContractOpenKeys[contractId]
			if !checkpoint {
				self.localStats.ContractCloseCount += 1
				delete(self.localStats.ContractOpenByteCounts, contractId)
				delete(self.localStats.ContractOpenKeys, contractId)
				self.localStats.ContractCloseByteCount += ackedByteCount
			}
		} else {
			self.localStats.ReceiveContractCloseByteCount += ackedByteCount
		}
	}()

	if opened {
		util := 0.0
		if allottedByteCount > 0 {
			util = float64(ackedByteCount) / float64(allottedByteCount) * 100
		}
		// The marker leads the line so the `[contract] closed` token stays
		// contiguous: LOG_REFERENCE.md and the release notes both quote it, and
		// anything matching it must keep working.
		proxyDesc := ""
		if self.settings != nil {
			proxyDesc = self.settings.ProxyDescription
		}
		if !QuietLog() {
			self.client.log.Infof("%s\n",
				closeContractLineWithProxy(checkpoint, ackedByteCount, allottedByteCount, util, contractKey.Destination.DestinationId, proxyDesc))
		}
		if !checkpoint {
			contractsClosedTotal.Add(1)
			contractsAckedByteTotal.Add(uint64(ackedByteCount))
			atomic.AddUint64(&contractUtilSum, uint64(util))
		}
	}

	// Unlike the localStats.ContractOpenByteCounts/ContractOpenKeys bookkeeping
	// above (which legitimately stays untouched on checkpoint — the wire-level
	// contract may still be reused by a new sequence), the per-contract stats
	// entry's lifecycle is tied to this sequence's Run() ending, not to the
	// wire contract's lifecycle. It must always be released here, checkpoint
	// or not, or it leaks for every contract whose sequence ends via
	// checkpoint instead of a hard close — which per ReceiveSequence.Run's
	// defer is the common case, not the exception.
	self.closeContractStats(contractId)

	// Reliable delivery via a per-contract `ControlSync`. Close reports never
	// wait on the caller: when unretired reports exceed CloseReportQueueByteCount
	// they are counted over-share, and at CloseReportHoldByteCount (twice share)
	// CreateContract pauses new requests until reports retire. Queued reports
	// hold only counts and identity; the frame is built when a ControlSync slot
	// admits them.
	reportId := NewId()
	// The report id is the client's only record of the identity it reported; a
	// dedup or escrow mismatch cannot be triaged from the client side without it.
	self.client.log.V(2).Infof("[contract] close %s report_id=%s checkpoint=%v\n", contractId, reportId, checkpoint)
	delivery := &closeReportDelivery{
		contractId:       contractId,
		reportId:         reportId,
		ackedByteCount:   ackedByteCount,
		unackedByteCount: unackedByteCount,
		checkpoint:       checkpoint,
		opened:           opened,
		contractKey:      contractKey,
		byteCount:        self.closeReportByteCount,
	}
	if delivery.byteCount <= 0 {
		delivery.byteCount = defaultCloseReportByteCount
	}

	admitNow := false
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		if self.closeReportsByteCount+delivery.byteCount > self.closeReportQueueByteCount {
			delivery.overShare = true
			self.localStats.CloseReportOverShareCount += 1
			self.closeReportOverShareByteCount += delivery.byteCount
		}
		self.closeReportsByteCount += delivery.byteCount
		self.updateCloseReportHoldWithLock()

		if self.closeReportSyncMaxCount <= 0 || self.activeCloseReportSyncCount < self.closeReportSyncMaxCount {
			self.activeCloseReportSyncCount += 1
			admitNow = true
		} else {
			self.queuedCloseReports = append(self.queuedCloseReports, delivery)
		}
	}()

	if admitNow {
		self.startCloseReportDelivery(delivery)
	}
}

func (self *ContractManager) closeReportRequestHeld() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if !self.closeReportHeld {
		return false
	}
	self.localStats.CloseReportHoldDropCount += 1
	return true
}

func (self *ContractManager) updateCloseReportHoldWithLock() {
	held := self.closeReportHoldByteCount <= self.closeReportsByteCount
	if held == self.closeReportHeld {
		return
	}
	self.closeReportHeld = held
	if held {
		self.client.log.Errorf("[contract]close reports the platform has not acknowledged hold %d bytes, at least %d: no new contract requests until they retire\n", self.closeReportsByteCount, self.closeReportHoldByteCount)
	} else {
		self.client.log.Infof("[contract]close reports hold %d bytes, under %d: contract requests resume\n", self.closeReportsByteCount, self.closeReportHoldByteCount)
	}
}

func (self *ContractManager) buildCloseReportFrame(delivery *closeReportDelivery) (*protocol.Frame, error) {
	closeContract := &protocol.CloseContract{
		ContractId:       delivery.contractId.Bytes(),
		AckedByteCount:   uint64(delivery.ackedByteCount),
		UnackedByteCount: uint64(delivery.unackedByteCount),
		Checkpoint:       delivery.checkpoint,
		ReportId:         delivery.reportId.Bytes(),
	}
	return ToFrame(closeContract, self.settings.ProtocolVersion)
}

func (self *ContractManager) startCloseReportDelivery(delivery *closeReportDelivery) {
	frame, err := self.buildCloseReportFrame(delivery)
	if err != nil {
		self.client.log.Infof("[contract]could not create close contract frame = %s\n", err)
		self.finishCloseReportDelivery(delivery)
		return
	}
	closeControlSync := NewControlSync(self.ctx, self.client, fmt.Sprintf("close-contract-%s", delivery.contractId))
	closeControlSync.Send(frame, nil, func(sendErr error) {
		defer closeControlSync.Close()
		if sendErr == nil && delivery.opened {
			contractQueue := self.openContractQueue(delivery.contractKey)
			contractQueue.RemoveUsedContract(delivery.contractId)
			self.closeContractQueue(delivery.contractKey)
		}
		self.finishCloseReportDelivery(delivery)
	})
}

func (self *ContractManager) finishCloseReportDelivery(delivery *closeReportDelivery) {
	var next *closeReportDelivery
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		self.activeCloseReportSyncCount -= 1
		self.closeReportsByteCount -= delivery.byteCount
		if delivery.overShare {
			self.closeReportOverShareByteCount -= delivery.byteCount
		}
		self.updateCloseReportHoldWithLock()

		if self.ctx.Err() != nil {
			// Context closed: release any remaining queued reports cleanly.
			for _, q := range self.queuedCloseReports {
				self.closeReportsByteCount -= q.byteCount
				if q.overShare {
					self.closeReportOverShareByteCount -= q.byteCount
				}
			}
			self.queuedCloseReports = nil
			self.updateCloseReportHoldWithLock()
			return
		}

		if len(self.queuedCloseReports) > 0 &&
			(self.closeReportSyncMaxCount <= 0 || self.activeCloseReportSyncCount < self.closeReportSyncMaxCount) {
			next = self.queuedCloseReports[0]
			self.queuedCloseReports[0] = nil
			self.queuedCloseReports = self.queuedCloseReports[1:]
			if len(self.queuedCloseReports) == 0 {
				self.queuedCloseReports = nil
			}
			self.activeCloseReportSyncCount += 1
		}
	}()

	if next != nil {
		self.startCloseReportDelivery(next)
	}
}

// LocalStats returns a snapshot of the manager's accumulated contract stats
// with the maps copied, safe to read while contract activity continues.
func (self *ContractManager) LocalStats() *ContractManagerStats {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	return &ContractManagerStats{
		ContractOpenCount:             self.localStats.ContractOpenCount,
		ContractCloseCount:            self.localStats.ContractCloseCount,
		CloseReportOverShareCount:     self.localStats.CloseReportOverShareCount,
		CloseReportOverShareByteCount: self.closeReportOverShareByteCount,
		CloseReportHoldDropCount:      self.localStats.CloseReportHoldDropCount,

		CreateContractRateLimitHoldCount: self.localStats.CreateContractRateLimitHoldCount,
		CreateContractRateLimitDropCount: self.localStats.CreateContractRateLimitDropCount,

		ContractOpenByteCounts: maps.Clone(self.localStats.ContractOpenByteCounts),
		ContractOpenKeys:       maps.Clone(self.localStats.ContractOpenKeys),
		// ContractOpenDestinationIds: maps.Clone(self.localStats.ContractOpenDestinationIds),
		ContractCloseByteCount:        self.localStats.ContractCloseByteCount,
		ReceiveContractCloseByteCount: self.localStats.ReceiveContractCloseByteCount,
	}
}

// ResetLocalStats is safe to call concurrently with contract activity.
func (self *ContractManager) ResetLocalStats() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.localStats = NewContractManagerStats()
}

// Flush is the manager-level teardown used on client shutdown.
func (self *ContractManager) Flush(resetUsedContractIds bool) []Id {
	// close queued contracts
	contracts := func() []*protocol.Contract {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		self.client.log.V(1).Infof("[contract]flush %s %v\n", self.client.ClientId(), maps.Keys(self.destinationContracts))

		contracts := []*protocol.Contract{}
		for contractKey, contractQueue := range self.destinationContracts {
			for _, contract := range contractQueue.Flush(resetUsedContractIds) {
				contracts = append(contracts, contract)
			}
			if contractQueue.IsDone() {
				delete(self.destinationContracts, contractKey)
			}
		}
		return contracts
	}()

	return self.closeContracts(contracts)
}

// FlushContractQueue is the per-sequence exit-flush: it releases the escrow
// of contracts a closing sequence never took.
func (self *ContractManager) FlushContractQueue(contractKey ContractKey, resetUsedContractIds bool) []Id {
	contractQueue := self.openContractQueue(contractKey)
	defer self.closeContractQueueWithForceRemove(contractKey, true)

	contracts := contractQueue.Flush(resetUsedContractIds)

	return self.closeContracts(contracts)
}

func (self *ContractManager) closeContracts(contracts []*protocol.Contract) []Id {
	contractIds := []Id{}
	for _, contract := range contracts {
		storedContract := &protocol.StoredContract{}
		if err := ProtoUnmarshal(contract.StoredContractBytes, storedContract); err == nil {
			if contractId, err := IdFromBytes(storedContract.ContractId); err == nil {
				contractIds = append(contractIds, contractId)
				self.CloseContract(contractId, ByteCount(0), ByteCount(0))
			}
		}
	}
	return contractIds
}

// openContractQueue returns the queue for the key, opening a reference on it;
// each call must be paired with closeContractQueue (or the force-remove
// variant).
func (self *ContractManager) openContractQueue(contractKey ContractKey) *contractQueue {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	contractQueue, ok := self.destinationContracts[contractKey]
	if !ok {
		contractQueue = newContractQueue(self.client.log, false)
		contractQueue.platformClock = self.client.platformClock
		self.destinationContracts[contractKey] = contractQueue
	}
	contractQueue.Open()

	return contractQueue
}

// closeContractQueue pairs with openContractQueue.
func (self *ContractManager) closeContractQueue(contractKey ContractKey) {
	self.closeContractQueueWithForceRemove(contractKey, false)
}

func (self *ContractManager) closeContractQueueWithForceRemove(contractKey ContractKey, forceRemove bool) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	contractQueue, ok := self.destinationContracts[contractKey]
	if ok {
		contractQueue.Close()
		if contractQueue.IsDone() || forceRemove {
			delete(self.destinationContracts, contractKey)
		}
	}
	// else the contract was already force removed
}

// queuedContract wraps a contract with its arrival time so stale entries
// can be expired (see ContractQueueExpireTimeout).
type queuedContract struct {
	contract                *protocol.Contract
	enqueueTime             time.Time
	expirationTimeUnixMilli *int64
}

type contractQueue struct {
	platformClock *PlatformClock
	updateMonitor *Monitor
	log           Logger

	mutex     sync.Mutex
	openCount int
	contracts map[Id]*queuedContract

	// remember all added contract ids
	trackUsedContracts bool
	usedContractIds    map[Id]bool
}

func newContractQueue(log Logger, trackUsedContracts bool) *contractQueue {
	return &contractQueue{
		updateMonitor:      NewMonitor(),
		log:                loggerOrDefault(log),
		openCount:          0,
		contracts:          map[Id]*queuedContract{},
		trackUsedContracts: trackUsedContracts,
		usedContractIds:    map[Id]bool{},
	}
}

func (self *contractQueue) Open() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.openCount += 1
}

func (self *contractQueue) Close() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.openCount -= 1
}

// Poll returns one queued contract, never one enqueued before
// minEnqueueTime or past its signed deadline - stale entries are removed and
// returned as expired for the caller to close. A zero minEnqueueTime disables
// enqueue-age expiry; signed absolute deadlines always apply.
func (self *contractQueue) Poll(minEnqueueTime time.Time) (*protocol.Contract, []*protocol.Contract) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	expired := self.expireWithLockAt(minEnqueueTime, self.platformClock.Now().UnixMilli())

	// choose arbitrarily
	for contractId, qc := range self.contracts {
		delete(self.contracts, contractId)
		return qc.contract, expired
	}
	return nil, expired
}

// expireWithLockAt removes and returns all contracts enqueued before minEnqueueTime
// or past their signed deadline.
// Must be called with self.mutex held.
func (self *contractQueue) expireWithLockAt(minEnqueueTime time.Time, nowMilli int64) []*protocol.Contract {
	var expired []*protocol.Contract
	for contractId, qc := range self.contracts {
		if (!minEnqueueTime.IsZero() && qc.enqueueTime.Before(minEnqueueTime)) || contractExpiredAt(qc.expirationTimeUnixMilli, nowMilli) {
			expired = append(expired, qc.contract)
			delete(self.contracts, contractId)
		}
	}
	return expired
}

// Expire removes and returns all contracts enqueued before minEnqueueTime
// or past their signed deadline. Signed absolute deadlines always apply.
func (self *contractQueue) Expire(minEnqueueTime time.Time) []*protocol.Contract {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.expireWithLockAt(minEnqueueTime, self.platformClock.Now().UnixMilli())
}

func (self *contractQueue) Add(contract *protocol.Contract, storedContract *protocol.StoredContract) error {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	contractId, err := IdFromBytes(storedContract.ContractId)
	if err != nil {
		return err
	}

	var expirationTimeUnixMilli *int64
	if v := storedContract.ExpirationTimeUnixMilli; v != nil {
		d := *v
		expirationTimeUnixMilli = &d
	}

	// update contract if present
	if _, ok := self.contracts[contractId]; ok {
		self.log.V(2).Infof("[contract]add update existing %s\n", contractId)
		self.contracts[contractId] = &queuedContract{
			contract:                contract,
			enqueueTime:             time.Now(),
			expirationTimeUnixMilli: expirationTimeUnixMilli,
		}
		self.updateMonitor.NotifyAll()
	} else if !self.trackUsedContracts || !self.usedContractIds[contractId] {
		self.log.V(2).Infof("[contract]add %s\n", contractId)
		if self.trackUsedContracts {
			self.usedContractIds[contractId] = true
		}
		self.contracts[contractId] = &queuedContract{
			contract:                contract,
			enqueueTime:             time.Now(),
			expirationTimeUnixMilli: expirationTimeUnixMilli,
		}
		self.updateMonitor.NotifyAll()
	} else {
		self.log.V(2).Infof("[contract]add already used %s\n", contractId)
		// drop this contract. it has already been used locally
	}
	return nil
}

// RemoveUsedContract is called from the close path once a contract's close is
// acknowledged, so a later contract with the same id is accepted again.
func (self *contractQueue) RemoveUsedContract(contractId Id) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	delete(self.usedContractIds, contractId)
}

func (self *contractQueue) Flush(removeUsedContractIds bool) []*protocol.Contract {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	contracts := make([]*protocol.Contract, 0, len(self.contracts))
	for _, qc := range self.contracts {
		contracts = append(contracts, qc.contract)
	}
	self.contracts = map[Id]*queuedContract{}
	if removeUsedContractIds {
		self.usedContractIds = map[Id]bool{}
	}

	return contracts
}

func (self *contractQueue) IsDone() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	if 0 < self.openCount {
		return false
	}

	return 0 == len(self.contracts) && 0 == len(self.usedContractIds)
}

// UsedContractIdBytes returns the ids recorded as used. Only populated when
// the queue tracks used ids; the manager's queues are created without
// tracking, so for them this is always empty.
func (self *contractQueue) UsedContractIdBytes() [][]byte {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	usedContractIdBytes := [][]byte{}
	for contractId, _ := range self.usedContractIds {
		usedContractIdBytes = append(usedContractIdBytes, contractId.Bytes())
	}
	return usedContractIdBytes
}

func createContractResultContractIds(resultFrames []*protocol.Frame) []Id {
	var contractIds []Id
	for _, frame := range resultFrames {
		if frame.GetMessageType() != protocol.MessageType_TransferCreateContractResult {
			continue
		}
		result := &protocol.CreateContractResult{}
		if ProtoUnmarshal(frame.MessageBytes, result) != nil || result.Contract == nil {
			continue
		}
		storedContract := &protocol.StoredContract{}
		if ProtoUnmarshal(result.Contract.StoredContractBytes, storedContract) != nil {
			continue
		}
		if contractId, err := IdFromBytes(storedContract.ContractId); err == nil {
			contractIds = append(contractIds, contractId)
		}
	}
	return contractIds
}
