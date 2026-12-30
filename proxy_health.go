package connect

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"net"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// proxyBandwidthSnapshot returns a detached copy of bw that carries the same
// latency, byte, and client counters, plus enough internal timing state for
// MaxAge() to return the correct value. It avoids the fake-AddSession pattern
// that silently zeroed LatencyNs/SocksLatencyNs on every copy.
func proxyBandwidthSnapshot(bw *ProxyBandwidth) *ProxyBandwidth {
	out := &ProxyBandwidth{snapshotSource: bw}
	bw.trafficMu.Lock()
	out.TotalRx.Store(bw.TotalRx.Load())
	out.TotalTx.Store(bw.TotalTx.Load())
	out.BillableRx.Store(bw.BillableRx.Load())
	out.BillableTx.Store(bw.BillableTx.Load())
	out.BillableRxPackets.Store(bw.BillableRxPackets.Load())
	out.BillableTxPackets.Store(bw.BillableTxPackets.Load())
	out.inheritedMovedRx = bw.inheritedMovedRx
	out.inheritedMovedTx = bw.inheritedMovedTx
	out.inheritedBillableRx = bw.inheritedBillableRx
	out.inheritedBillableTx = bw.inheritedBillableTx
	out.inheritedV6 = bw.inheritedV6
	out.TotalRxV6.Store(bw.TotalRxV6.Load())
	out.TotalTxV6.Store(bw.TotalTxV6.Load())
	out.BillableRxV6.Store(bw.BillableRxV6.Load())
	out.BillableTxV6.Store(bw.BillableTxV6.Load())
	bw.trafficMu.Unlock()
	out.Clients.Store(bw.Clients.Load())
	out.LatencyNs.Store(bw.LatencyNs.Load())
	out.SocksLatencyNs.Store(bw.SocksLatencyNs.Load())

	bw.mu.Lock()
	out.presenceSince = bw.presenceSince
	out.lastActivity = bw.lastActivity
	if bw.sessions != nil && len(bw.sessions) > 0 {
		out.sessions = make(map[any]time.Time, 1)
		out.sessions["snapshot"] = time.Now()
	}
	bw.mu.Unlock()

	return out
}

// ProxyUsageCounters is one proxy identity's process-local or saved byte
// totals as usage history counts them.
type ProxyUsageCounters struct {
	TotalRx    uint64
	TotalTx    uint64
	BillableRx uint64
	BillableTx uint64
}

// ProxyBandwidth tracks the data usage and session timing of a proxy.
type ProxyBandwidth struct {
	// snapshotSource identifies the live record behind a detached snapshot.
	snapshotSource                           *ProxyBandwidth
	TotalRx, TotalTx, BillableRx, BillableTx atomic.Uint64
	BillableRxPackets, BillableTxPackets     atomic.Uint64
	// The IPv6 counters are written only for IPv6 traffic. The IPv4 figure is
	// the matching base counter minus the IPv6 one, so the IPv4 path takes no
	// extra atomic add and a reader clamps the difference at zero.
	TotalRxV6, TotalTxV6       atomic.Uint64
	BillableRxV6, BillableTxV6 atomic.Uint64
	Clients                    atomic.Int64
	LatencyNs                  atomic.Int64
	SocksLatencyNs             atomic.Int64

	// seeded marks a record that has already been given the totals persisted
	// for its identity (metrics_persist.go). Guarded by proxyHealthMu, not by
	// mu: it is only read and written while the registry lock is held.
	seeded bool

	// Persisted credit follows this record across identity changes.
	// Guarded by metricsPersistMu.
	persisted         map[string]proxyCounterCredit
	persistedBaseline metricsProxyCounters

	// usageBase is the record's process-local bytes when its current identity
	// took the slot, so a rekey does not credit the previous identity's bytes
	// to the new one. Guarded by proxyHealthMu.
	usageBase ProxyUsageCounters

	// inherited* counters are bytes added from persisted history rather than
	// moved by this process. Keep directions separate so summing Rx and Tx
	// cannot wrap before the inherited amount is subtracted.
	inheritedBillableRx uint64
	inheritedBillableTx uint64
	// inheritedV6 is the part of the IPv6 counters restored from the store.
	// The process-wide IPv6 series leave it out, as they did before the
	// per-proxy IPv6 totals were saved.
	inheritedV6      ProxyBandwidthFamily
	inheritedMovedRx uint64
	inheritedMovedTx uint64
	// takenBillable and takenMoved track the process-local bytes already
	// consumed by TakeProxyBandwidthDeltas. All are guarded by proxyHealthMu.
	takenBillable uint64
	takenMoved    uint64

	trafficMu sync.Mutex

	// retiredV6 is the largest IPv6 total already folded into the aggregate
	// retired counter for this record. Guarded by proxyHealthMu with seeded.
	retiredV6 ProxyBandwidthFamily

	mu            sync.Mutex
	sessions      map[any]time.Time
	presenceSince time.Time // when clients first arrived in the current continuous window
	lastActivity  time.Time // when the last session was added or removed
}

// WithTrafficUpdate groups related traffic counter changes into one update.
// The callback must not invoke a proxy snapshot or another traffic update.
func (self *ProxyBandwidth) WithTrafficUpdate(update func()) {
	self.trafficMu.Lock()
	defer self.trafficMu.Unlock()
	update()
}

// addTraffic credits count to the base counter and, for IPv6 traffic, to the
// matching IPv6 counter. Only the IPv6 pair takes trafficMu: an IPv4 credit is
// a single atomic add, so a snapshot sees it either whole or not at all, and
// the IPv4 path stays free of the lock.
func (self *ProxyBandwidth) addTraffic(base, v6 *atomic.Uint64, count uint64, isV6 bool) {
	self.creditVitals(base, count)
	if !isV6 {
		base.Add(count)
		return
	}
	self.WithTrafficUpdate(func() {
		base.Add(count)
		v6.Add(count)
	})
}

// clientPresenceGrace is how long after all sessions close before resetting
// the presenceSince clock. Prevents age from resetting to 0s on every short
// flow when a client makes many rapid requests (e.g. browser tabs).
const clientPresenceGrace = 10 * time.Second

type natClientObserverShard struct {
	mu sync.RWMutex
	_  [40]byte
}

var (
	natClientObserver      atomic.Pointer[func(Id, time.Time)]
	natClientObserverSetMu sync.Mutex
	natClientObserverLocks [64]natClientObserverShard
)

// SetNATClientObserver sets the observer for NAT source session activity.
// The callback runs synchronously on the packet path, so it must be fast and
// must not re-enter the NAT buffer or call SetNATClientObserver. Passing nil
// stops future observations and waits for any callbacks already in flight to
// finish before returning.
func SetNATClientObserver(fn func(Id, time.Time)) {
	natClientObserverSetMu.Lock()
	defer natClientObserverSetMu.Unlock()
	if fn == nil {
		natClientObserver.Store(nil)
		for i := range natClientObserverLocks {
			natClientObserverLocks[i].mu.Lock()
			natClientObserverLocks[i].mu.Unlock()
		}
		return
	}
	natClientObserver.Store(&fn)
}

func observeNATClient(id Id, at time.Time) {
	if natClientObserver.Load() == nil {
		return
	}
	shard := &natClientObserverLocks[id[0]&63]
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	if fn := natClientObserver.Load(); fn != nil {
		(*fn)(id, at)
	}
}

func (self *ProxyBandwidth) AddSession(key any, start time.Time) {
	self.mu.Lock()
	if self.sessions == nil {
		self.sessions = make(map[any]time.Time)
	}
	if len(self.sessions) == 0 {
		gap := time.Since(self.lastActivity)
		if self.presenceSince.IsZero() || gap >= clientPresenceGrace {
			self.presenceSince = start
		}
	}
	self.sessions[key] = start
	self.lastActivity = time.Now()
	self.mu.Unlock()
	if path, ok := key.(TransferPath); ok {
		observeNATClient(path.SourceId, start)
	}
}

func (self *ProxyBandwidth) RemoveSession(key any) {
	self.mu.Lock()
	defer self.mu.Unlock()
	if self.sessions != nil {
		delete(self.sessions, key)
		if len(self.sessions) == 0 {
			self.lastActivity = time.Now()
		}
	}
}

func (self *ProxyBandwidth) MaxAge() time.Duration {
	self.mu.Lock()
	defer self.mu.Unlock()
	return self.ageLocked()
}

// ageLocked returns the continuous-presence age WITHOUT mutating state. Caller
// holds self.mu. Previously MaxAge() cleared presenceSince as a side effect,
// which meant a read from the heartbeat/snapshot path silently expired the live
// window — making age depend on read cadence. presenceSince is now reset only by
// AddSession when a new presence window begins (gap >= clientPresenceGrace), so
// this reader is safe to call from snapshots.
func (self *ProxyBandwidth) ageLocked() time.Duration {
	if self.presenceSince.IsZero() {
		return 0
	}
	if len(self.sessions) == 0 && time.Since(self.lastActivity) >= clientPresenceGrace {
		return 0
	}
	return time.Since(self.presenceSince)
}

// ProxyFailureCounters tracks per-proxy failure counts by category, so
// operators can distinguish recurring auth errors from transient timeouts.
type ProxyFailureCounters struct {
	AuthFailures    atomic.Int64
	TimeoutFailures atomic.Int64
	TransportDrops  atomic.Int64
	// Rejections counts transport auth failures where the platform explicitly
	// refused the identity (HTTP 401/403) while the backend was healthy. It is
	// the only evidence that justifies treating a reused identity as revoked.
	Rejections atomic.Int64
}

// proxyHealth tracks one proxy's platform-transport liveness for the
// [health][proxies] report. See docs/design/dead-proxy-health-report.md.
type proxyHealth struct {
	clientLimit     *ClientLimitBackoff
	address         string // dial target, for operator-facing display only
	key             string // identity: address, or address+user for a shared-gateway proxy — see ProxySettings.Key()
	cellRevision    uint64 // changes whenever this slot changes identity
	currentlyUp     bool
	everUp          bool
	connecting      bool      // registered and still trying to establish first WebSocket
	parked          bool      // waiting its turn under the reconnect attempt budget: not broken
	connectingSince time.Time // when connecting was last set true (bounds stale connecting)
	downSince       time.Time // when currentlyUp last went false (for recovery latency)
	lastSeenUp      bool      // currentlyUp as of the previous heartbeat (baseline)
	deadLogged      bool      // a confirmed-dead event has been emitted for this proxy
	heldDrop        bool      // the last drop was a platform client limit hold
	loginFailing    bool      // the latest login or connect attempt failed, and none has worked since
	recovered       bool      // a recovery happened since the previous heartbeat
	bw              *ProxyBandwidth
	failures        ProxyFailureCounters
	lastError       string
	lastErrorAt     time.Time // when lastError was recorded (so a stale error reads as such)
}

// connectingStaleAfter bounds the connecting state. connecting is cleared only
// by markProxyUp/markProxyDown, neither of which fires on a failed dial, so a
// proxy that respawns and can never reconnect would otherwise read "connecting"
// forever. After this duration the state falls back to a degraded tier (computed
// from the stale downSince), making a hung respawn distinguishable from a fresh
// one and actionable during an outage.
//
// The 65-minute value matches the provider's deadConfirmDelay
// (provider/main.go), but the two are independent timers with different origins
// and scopes: deadConfirmDelay runs from provider start (uptime >= 65m) and
// gates only the NewlyDead log row; connectingStaleAfter runs from each
// RegisterProxy call and gates state classification. A never-connected proxy
// reads as "dead" 65m after its own registration and its NewlyDead row appears
// only once both conditions hold, so the ~1h staging window promised in
// docs/Proxy-Management.md is preserved without the two clocks being
// synchronized. If one constant changes, the other must too.
const connectingStaleAfter = 65 * time.Minute

// connectingActive reports whether the proxy is still in a fresh connecting
// window (true) or its connecting state has gone stale (false). A stale
// connecting proxy is treated as degraded rather than "connecting".
func (h *proxyHealth) connectingActive(now time.Time) bool {
	// a proxy waiting its turn under the reconnect attempt budget is neither
	// degraded nor dead, whatever its history: reading it as connecting keeps the
	// reaper, the dead-proxy cleanup and the URL-cache eviction away from it
	if h.parked {
		return true
	}
	if !h.connecting {
		return false
	}
	if h.connectingSince.IsZero() {
		// never stamped (pre-bound state or RegisterProxyBandwidth init): treat
		// as active so the bound doesn't retroactively break existing behavior
		return true
	}
	return now.Sub(h.connectingSince) < connectingStaleAfter
}

// ProxyEvent identifies a proxy in a transition list. After is set for
// recovered events (time the proxy was down before coming back).
type ProxyEvent struct {
	Index   int
	Address string
	After   time.Duration
}

// HeldProxy identifies a platform-held proxy and its retry time.
type HeldProxy struct {
	Entry string
	Until time.Time
}

// ProxyHealthReport is the full per-heartbeat result.
type ProxyHealthReport struct {
	Held     []HeldProxy
	Up       int
	Dead     []string // formatted "proxy[idx] (addr)", index-sorted, complete (uncapped)
	Degraded []string
	// Connecting and Parked are neither up nor down. Connecting is still in its
	// first connect window, Parked waits its turn to reconnect.
	Connecting []string
	Parked     []string

	Recovered     []ProxyEvent // down->up since last heartbeat
	NewlyDegraded []ProxyEvent // up->down since last heartbeat
	NewlyDead     []ProxyEvent // never-up proxies newly confirmed dead (logged once)

	LifetimeRecovered int
	LifetimeLost      int

	Bandwidth map[string]*ProxyBandwidth
	// BandwidthIdentities maps each Bandwidth display key ("proxy[N] (addr)")
	// to the proxy identity key (ProxySettings.Key()) its persisted counter
	// total is stored under.
	BandwidthIdentities map[string]string
	// LoginFailing is the part of Connecting whose latest attempt failed.
	LoginFailing []string
	// DirectUp says that the direct connection is counted in Up.
	DirectUp bool
}

var (
	proxyHealthMu      sync.Mutex
	proxyHealthByIndex = map[int]*proxyHealth{}
	// key -> health, kept in sync with proxyHealthByIndex so ProxyBandwidthByKey
	// is O(1). It is polled every 5s per draining proxy during hot-reload; a linear
	// scan there was O(proxies) under the global lock for every poll. Keyed by
	// identity (see ProxySettings.Key()), not bare address: two proxies sharing
	// one gateway address (different accounts, e.g. Decodo) are different
	// identities and must not shadow each other here.
	proxyHealthByKey = map[string]*proxyHealth{}

	// IPv6 bytes already retired from records that have left the pool. Only the
	// metrics series uses this aggregate; the chart keeps reading live totals.
	proxyRetiredV6 ProxyBandwidthFamily

	// Pending deltas and retained records from unregistered proxies, guarded by
	// proxyHealthMu. Both unregister paths use the same retirement boundary.
	proxyRetiredBillable  uint64
	proxyRetiredMoved     uint64
	proxyRetiredBandwidth []retiredProxyBandwidth
	// proxyUsageRetiredByKey holds the process-local usage bytes of identities
	// whose records have left the registry this run. Live records add their
	// current contribution on top, so a returning identity keeps one running
	// total for usage history. Guarded by proxyHealthMu.
	proxyUsageRetiredByKey = map[string]ProxyUsageCounters{}

	proxyBaselineSet bool
)

// retiredProxyIdleTakes allows roughly ten minutes for late writes at the
// collector's usual 10-second cadence, while eventually releasing idle records.
// Traffic arriving after eviction cannot be counted without a worker join.
const retiredProxyIdleTakes = 60

type retiredProxyBandwidth struct {
	bw        *ProxyBandwidth
	idleTakes int
}

// RegisterProxy records that index dials address under identity key (see
// ProxySettings.Key() — for now every caller passes address itself as key;
// this is a pure interface widening, no behavior change until callers start
// passing a real distinguishing key for shared-gateway proxies).
func RegisterProxy(index int, address, key string) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	h, ok := proxyHealthByIndex[index]
	if ok {
		proxyVitalsTransition(h, nil)
	}
	if !ok {
		h = &proxyHealth{}
		proxyHealthByIndex[index] = h
	}
	if h.key != key {
		h.cellRevision++
		backendHealth.Forget(index)
	}
	if h.key != "" && h.key != key {
		h.clientLimit = nil
		delete(proxyHealthByKey, h.key)
		// A slot that changed identity keeps its counters, so hand the
		// identity that left its share and start the new identity's delta
		// baseline at the counters already on the slot. Without this the
		// old identity's bytes would be counted again under the new key.
		rekeyProxyBandwidthLocked(h.key, key, h.bw)
		// the new identity was never up, so it cannot drop or recover
		h.everUp, h.heldDrop, h.recovered = false, false, false
		h.downSince = time.Time{}
	}
	h.address = safeProxyDisplayAddress(address)
	h.key = key
	h.connecting = true
	h.connectingSince = time.Now()
	h.loginFailing = false
	proxyHealthByKey[key] = h
	proxyVitalsTransition(nil, h)
	// A re-registration keeps whatever bandwidth record the slot already has,
	// including a seeded one: the identity that just changed is a rotation in
	// the same slot, and its byte counters belong to the slot.
	seedProxyBandwidthLocked(key, h.bw)
}

// SetProxyClientLimitBackoff links the live identity hold to its health record.
func SetProxyClientLimitBackoff(index int, key string, backoff *ClientLimitBackoff) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	if h := proxyHealthByIndex[index]; h != nil && h.key == key {
		h.clientLimit = backoff
	}
}

func (h *proxyHealth) clientLimitUntil(now time.Time) time.Time {
	if h.clientLimit != nil {
		status := h.clientLimit.Status()
		if status.Exceeded && status.RetryTime.After(now) {
			return status.RetryTime
		}
	}
	return time.Time{}
}

// RegisterProxyBandwidth securely retrieves or initializes the proxyBandwidth.
func RegisterProxyBandwidth(index int) *ProxyBandwidth {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	h, ok := proxyHealthByIndex[index]
	if !ok {
		// Initialize it if it doesn't exist
		h = &proxyHealth{address: "", connecting: true}
		proxyHealthByIndex[index] = h
		proxyVitalsTransition(nil, h)
	}
	if h.bw == nil {
		h.bw = &ProxyBandwidth{}
	}
	seedProxyBandwidthLocked(h.key, h.bw)
	return h.bw
}

// RegisteredProxyBandwidth returns the bandwidth of a proxy that is currently
// registered, or nil. Unlike RegisterProxyBandwidth it NEVER creates a registry
// entry: it is for callers that merely observe or account against a proxy
// (logging, the dial path). A draining proxy's late log line or dial used to
// recreate an address-less entry after UnregisterProxy that nothing would ever
// remove, inflating ProxyHealthCount and everything derived from it.
func RegisteredProxyBandwidth(index int) *ProxyBandwidth {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	h, ok := proxyHealthByIndex[index]
	if !ok {
		return nil
	}
	if h.bw == nil {
		h.bw = &ProxyBandwidth{}
	}
	seedProxyBandwidthLocked(h.key, h.bw)
	return h.bw
}

// savedUnreached is display-only. Track identities instead of subtracting two
// counts: a new proxy reaching the platform says nothing about a saved one.
// Protected by proxyHealthMu, never used to select or grade a proxy.
var savedUnreached map[string]struct{}

// SetSavedProxyUp records the configured identities marked up at startup.
// Called before the first launch.
func SetSavedProxyUp(keys []string) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	savedUnreached = make(map[string]struct{}, len(keys))
	for _, key := range keys {
		if key != "" && key != "direct" {
			savedUnreached[key] = struct{}{}
		}
	}
}

// RetainSavedProxyUp drops the identities that are no longer configured, so a
// removed proxy is not reported as waiting for its first connection.
func RetainSavedProxyUp(configured func(key string) bool) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	for key := range savedUnreached {
		if !configured(key) {
			delete(savedUnreached, key)
		}
	}
}

// SavedProxyUnreached counts the startup cohort still awaiting a first connection.
func SavedProxyUnreached() int {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	return len(savedUnreached)
}

// proxyConnectEvents and proxyDisconnectEvents count every proxy connection and
// disconnection since process start, without the direct slot. Display only: the
// heartbeat transitions start at the first heartbeat and see one state per tick,
// so they miss the startup connections and a drop that recovers inside a tick.
// Protected by proxyHealthMu.
var proxyConnectEvents, proxyDisconnectEvents int

// proxyRecoverEvents and proxyLossEvents feed the "recovered" and "lost"
// totals. A first connection is not a recovery, and a client limit hold is
// neither a loss nor, when it lifts, a recovery. Protected by proxyHealthMu.
var proxyRecoverEvents, proxyLossEvents int

// ProxyRecoveryEvents returns how often a proxy came back after it was lost, and
// how often one was lost, since process start. The direct slot is not counted.
func ProxyRecoveryEvents() (recovered, lost int) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	return proxyRecoverEvents, proxyLossEvents
}

// ProxyConnectionEvents returns the proxy connections and disconnections since
// process start.
func ProxyConnectionEvents() (connections, disconnections int) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	return proxyConnectEvents, proxyDisconnectEvents
}

// markProxyUp records that the proxy's platform transport is live.
func markProxyUp(index int) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	if h, ok := proxyHealthByIndex[index]; ok {
		proxyVitalsTransition(h, nil)
		defer proxyVitalsTransition(nil, h)
		delete(savedUnreached, h.key)
		if !h.currentlyUp && h.key != "direct" {
			proxyConnectEvents++
			if !h.downSince.IsZero() && !h.heldDrop {
				proxyRecoverEvents++
				h.recovered = true
			}
		}
		h.heldDrop = false
		h.currentlyUp = true
		h.loginFailing = false
		h.everUp = true
		h.connecting = false
		h.connectingSince = time.Time{}
	}
}

// ProxyKeyByIndex returns the identity key (ProxySettings.Key()) registered for
// a registry index, or "" when the index is unknown. For consumers that only
// hold the "proxy[N] (addr)" display string and need the proxy.state key.
func ProxyKeyByIndex(index int) string {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	if h, ok := proxyHealthByIndex[index]; ok {
		return h.key
	}
	return ""
}

// ProxyBandwidthByKey returns the ProxyBandwidth for a given identity key, or nil.
func ProxyBandwidthByKey(key string) *ProxyBandwidth {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	if h, ok := proxyHealthByKey[key]; ok {
		return h.bw
	}
	return nil
}

// markProxyParked records that the proxy is waiting its turn under the reconnect
// attempt budget (parked) or has been released from it. Unknown indices are
// ignored.
func markProxyParked(index int, parked bool) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	if h, ok := proxyHealthByIndex[index]; ok {
		proxyVitalsTransition(h, nil)
		defer proxyVitalsTransition(nil, h)
		h.parked = parked
	}
}

// markProxyDown records that the proxy's platform transport went down, stamping
// downSince when it was previously up (for recovery-latency reporting).
func markProxyDown(index int) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	if h, ok := proxyHealthByIndex[index]; ok {
		proxyVitalsTransition(h, nil)
		defer proxyVitalsTransition(nil, h)
		if h.currentlyUp {
			if h.key != "direct" {
				proxyDisconnectEvents++
				// the hold is noted before the transport it closed goes down
				if h.clientLimitUntil(time.Now()).IsZero() {
					proxyLossEvents++
				} else {
					h.heldDrop = true
				}
			}
			h.downSince = time.Now()
		}
		h.currentlyUp = false
		h.connecting = false
		h.connectingSince = time.Time{}
	}
}

// isTimeoutError returns true if err indicates a timeout — either a
// context deadline or an underlying net.Error with Timeout()==true.
// Avoids fragile substring-matching on error strings.
func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// proxyHealthErrorSummary keeps arbitrary error text out of health reports.
func proxyHealthErrorSummary(err error) string {
	if err == nil {
		return ""
	}
	if isTimeoutError(err) {
		return "timeout"
	}
	return "connection error"
}

// RecordProxyAuthFailure increments the auth-failure counter for a proxy.
func RecordProxyAuthFailure(index int, err error) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	if h, ok := proxyHealthByIndex[index]; ok {
		errStr := proxyHealthErrorSummary(err)
		if err != nil {
			rejected := explicitRejection(err)
			// A refusal that arrives while the backend is failing is not trusted:
			// an overloaded gateway or a half-broken auth path can say no to a
			// perfectly good token. Only a refusal from a healthy backend counts
			// toward treating the identity as revoked.
			if rejected && !backendDegradedNow() {
				h.failures.Rejections.Add(1)
				proxyVitalsErrors[2].Add(1)
			}
			if isTimeoutError(err) && !rejected {
				h.failures.TimeoutFailures.Add(1)
				proxyVitalsErrors[1].Add(1)
			} else {
				h.failures.AuthFailures.Add(1)
				proxyVitalsErrors[0].Add(1)
			}
		}
		h.lastError = errStr
		h.lastErrorAt = time.Now()
		h.loginFailing = err != nil && !h.currentlyUp
	}
}

// NoteProxyLogin records the outcome of one login attempt, for display only. It
// moves no failure counter, so nothing that evicts or retries a proxy changes.
// A proxy stays in the connecting set while it retries; ProxyLoginFailing says
// which of those last failed.
func NoteProxyLogin(index int, err error) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	h, ok := proxyHealthByIndex[index]
	if !ok {
		return
	}
	h.loginFailing = err != nil && !h.currentlyUp
	if err != nil {
		h.lastError = proxyHealthErrorSummary(err)
		h.lastErrorAt = time.Now()
	}
}

// ProxyLoginFailing returns the entries of the connecting proxies whose latest
// attempt failed. Proxies waiting under the reconnect budget are not in it.
func ProxyLoginFailing() []string {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	now := time.Now()
	var entries []string
	for _, idx := range sortedIndicesLocked() {
		h := proxyHealthByIndex[idx]
		if h.loginFailing && !h.parked && !h.currentlyUp && h.clientLimitUntil(now).IsZero() && h.connectingActive(now) {
			entries = append(entries, formatProxyEntry(idx, h.address))
		}
	}
	return entries
}

// RecordProxyCredentialRefusal counts one definitive refusal of the proxy's
// credential by the platform (revoked, expired, rejected). It feeds the
// rejection count that the revoked-identity safety net reads, which a refusal
// no longer reaches through RecordProxyAuthFailure. A refusal while the
// backend is degraded is not trusted, as there.
func RecordProxyCredentialRefusal(index int) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	if h, ok := proxyHealthByIndex[index]; ok && !backendDegradedNow() {
		h.failures.Rejections.Add(1)
		proxyVitalsErrors[2].Add(1)
		h.lastError = "credential refused by the platform"
		h.lastErrorAt = time.Now()
	}
}

// RecordProxyTransportDrop increments the transport-drop counter for a proxy.
func RecordProxyTransportDrop(index int, err error) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	if h, ok := proxyHealthByIndex[index]; ok {
		h.failures.TransportDrops.Add(1)
		proxyVitalsErrors[3].Add(1)
		if err != nil {
			h.lastError = proxyHealthErrorSummary(err)
			h.lastErrorAt = time.Now()
		}
	}
}

// ProxyAuthFailureCount returns the cumulative transport auth-failure count
// for a proxy index, or 0 if the proxy isn't registered.
func ProxyAuthFailureCount(index int) int64 {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	if h, ok := proxyHealthByIndex[index]; ok {
		return h.failures.AuthFailures.Load()
	}
	return 0
}

// ProxyAuthRejectionCount returns how many times the platform explicitly refused
// this proxy's identity while the backend was healthy. Timeouts, overload and
// refusals during an outage do not count.
func ProxyAuthRejectionCount(index int) int64 {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	if h, ok := proxyHealthByIndex[index]; ok {
		return h.failures.Rejections.Load()
	}
	return 0
}

// ProxyEverUp reports whether the proxy's transport has come up at least
// once since it was registered.
func ProxyEverUp(index int) bool {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	if h, ok := proxyHealthByIndex[index]; ok {
		return h.everUp
	}
	return false
}

// UnregisterProxy removes a proxy from the health registry after its goroutine
// has fully drained. Must be called after the goroutine exits, not at cancel time.
func UnregisterProxy(id int) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	if h, ok := proxyHealthByIndex[id]; ok && h.key != "" {
		// only drop the key entry if it still points at this proxy
		if proxyHealthByKey[h.key] == h {
			delete(proxyHealthByKey, h.key)
		}
	}
	if h, ok := proxyHealthByIndex[id]; ok {
		proxyVitalsTransition(h, nil)
		// Persist the final byte totals before the record goes away, so bytes
		// moved since the last flush are not lost with it.
		retireProxyUsageLocked(h.key, h.bw)
		foldProxyBandwidthLocked(h.key, h.bw)
		b, m := takeProxyBandwidthDeltaLocked(h.bw)
		proxyRetiredBillable += b
		proxyRetiredMoved += m
		if h.bw != nil {
			proxyRetiredBandwidth = append(proxyRetiredBandwidth, retiredProxyBandwidth{bw: h.bw})
		}
		retiredTraffic.addRecord(h.bw)
		retireProxyV6Locked(h.bw)
	}
	delete(proxyHealthByIndex, id)
	backendHealth.Forget(id)
}

// ProxyBackendStates lists every registered slot with what its transport says,
// for the backend health summary. Unlike the health snapshot it changes no
// baseline, so it can be called at any rate.
func ProxyBackendStates() []BackendProxyState {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	now := time.Now()
	states := make([]BackendProxyState, 0, len(proxyHealthByIndex))
	for _, idx := range sortedIndicesLocked() {
		h := proxyHealthByIndex[idx]
		states = append(states, BackendProxyState{
			Index:    idx,
			Address:  h.address,
			Up:       h.currentlyUp,
			Starting: !h.currentlyUp && h.connectingActive(now),
			Held:     !h.clientLimitUntil(now).IsZero(),
		})
	}
	return states
}

// ProxyHealthCount returns the number of registered proxies (0 = non-proxy mode).
func ProxyHealthCount() int {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	return len(proxyHealthByIndex)
}

// ProxyHostAllowed reports whether host can be shown as a proxy host. A host
// name or an IPv4 address uses letters, digits and . - _ only. A host with a
// colon must be an IPv6 literal without a zone (a zone is free text), so text
// like canary-user:canary-pass between brackets is refused.
func ProxyHostAllowed(host string) bool {
	if host == "" {
		return false
	}
	if !strings.Contains(host, ":") {
		for _, c := range host {
			if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '.' || c == '-' || c == '_') {
				return false
			}
		}
		return true
	}
	return net.ParseIP(host) != nil
}

// ProxyPortAllowed reports whether port is a decimal port in 1-65535.
func ProxyPortAllowed(port string) bool {
	if port == "" || len(port) > 5 {
		return false
	}
	n := 0
	for _, c := range port {
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int(c-'0')
	}
	return n >= 1 && n <= 65535
}

// SafeProxyDisplayAddress is safeProxyDisplayAddress for other packages.
func SafeProxyDisplayAddress(address string) string { return safeProxyDisplayAddress(address) }

// safeProxyDisplayAddress accepts only a bare host and numeric port.
// Malformed proxy input may contain userinfo or query secrets.
func safeProxyDisplayAddress(address string) string {
	if address == "" || address == "direct" {
		return address
	}
	if strings.Contains(address, "://") {
		u, err := url.Parse(address)
		if err != nil {
			return "<unparsable proxy address>"
		}
		address = u.Host
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil || !ProxyHostAllowed(host) || !ProxyPortAllowed(port) {
		return "<unparsable proxy address>"
	}
	return address
}

func formatProxyEntry(index int, address string) string {
	return fmt.Sprintf("proxy[%d] (%s)", index, safeProxyDisplayAddress(address))
}

func formatProxyErrorEntry(index int, address string, failures *ProxyFailureCounters, lastError string, lastErrorAt time.Time) string {
	base := formatProxyEntry(index, address)
	var parts []string
	if auth := failures.AuthFailures.Load(); auth > 0 {
		parts = append(parts, fmt.Sprintf("auth:%d", auth))
	}
	if timeout := failures.TimeoutFailures.Load(); timeout > 0 {
		parts = append(parts, fmt.Sprintf("timeout:%d", timeout))
	}
	if drops := failures.TransportDrops.Load(); drops > 0 {
		parts = append(parts, fmt.Sprintf("drops:%d", drops))
	}
	if lastError != "" {
		if !lastErrorAt.IsZero() {
			parts = append(parts, fmt.Sprintf("last_err:%q (%s ago)", lastError, time.Since(lastErrorAt).Round(time.Second)))
		} else {
			parts = append(parts, fmt.Sprintf("last_err:%q", lastError))
		}
	}
	if len(parts) > 0 {
		return fmt.Sprintf("%s [%s]", base, strings.Join(parts, ", "))
	}
	return base
}

// sortedIndicesLocked returns registry indices in ascending order. Caller holds the lock.
func sortedIndicesLocked() []int {
	indices := make([]int, 0, len(proxyHealthByIndex))
	for idx := range proxyHealthByIndex {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	return indices
}

// ProxyHealthSnapshot returns the current state without advancing the transition
// baseline, so it is safe to call from the pulse-fire marker. Lists are complete
// (no display cap) and index-sorted.
func ProxyHealthSnapshot() (up int, dead []string, degraded []string, bandwidth map[string]*ProxyBandwidth, connecting []string) {
	return ProxyHealthSnapshotExcluding(nil)
}

// ProxyHealthSnapshotExcluding omits explicitly held identities from health counts.
// Their bandwidth remains available while existing sessions drain.
func ProxyHealthSnapshotExcluding(held map[string]bool) (up int, dead []string, degraded []string, bandwidth map[string]*ProxyBandwidth, connecting []string) {
	up, dead, degraded, bandwidth, connecting, _, _ = ProxyHealthSnapshotWithIdentities(held)
	return
}

// ProxyHealthSnapshotWithIdentities captures online identity keys alongside the
// same health counts. Online means up or degraded, excluding held identities and
// the direct connection. The bool reports whether any proxied identity exists.
func ProxyHealthSnapshotWithIdentities(held map[string]bool) (up int, dead []string, degraded []string, bandwidth map[string]*ProxyBandwidth, connecting []string, online []string, proxied bool) {
	up, dead, degraded, bandwidth, connecting, online, proxied, _ = ProxyHealthSnapshotWithPlatformHolds(held)
	return
}

// ProxyPoolSnapshot is one consistent reading of the registry. The direct slot
// is in the lists like any other entry.
type ProxyPoolSnapshot struct {
	Up           int
	Dead         []string
	Degraded     []string
	Connecting   []string
	Bandwidth    map[string]*ProxyBandwidth
	Online       []string
	Proxied      bool
	PlatformHeld []HeldProxy
	// Waiting and LoginFailing are parts of Connecting. Waiting waits its turn
	// under the reconnect budget, LoginFailing failed its latest attempt.
	Waiting      []string
	LoginFailing []string
}

// ProxyHealthSnapshotWithPlatformHolds captures hold counts with the health snapshot.
func ProxyHealthSnapshotWithPlatformHolds(held map[string]bool) (up int, dead []string, degraded []string, bandwidth map[string]*ProxyBandwidth, connecting []string, online []string, proxied bool, platformHeld []HeldProxy) {
	s := ProxyPoolSnapshotExcluding(held)
	return s.Up, s.Dead, s.Degraded, s.Bandwidth, s.Connecting, s.Online, s.Proxied, s.PlatformHeld
}

// ProxyPoolSnapshotExcluding reads the pool under one lock, leaving explicitly
// held identities out of the health counts.
func ProxyPoolSnapshotExcluding(held map[string]bool) (s ProxyPoolSnapshot) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	now := time.Now()
	s.Bandwidth = make(map[string]*ProxyBandwidth)
	for _, idx := range sortedIndicesLocked() {
		h := proxyHealthByIndex[idx]
		isProxy := h.key != "" && h.key != "direct"
		s.Proxied = s.Proxied || isProxy
		until := h.clientLimitUntil(now)
		if held[h.key] || !until.IsZero() {
			if !held[h.key] && !until.IsZero() {
				s.PlatformHeld = append(s.PlatformHeld, HeldProxy{Entry: formatProxyEntry(idx, h.address), Until: until})
			}
			if h.bw != nil {
				s.Bandwidth[formatProxyEntry(idx, h.address)] = proxyBandwidthSnapshot(h.bw)
			}
			continue
		}
		switch {
		case h.currentlyUp:
			s.Up++
			if isProxy {
				s.Online = append(s.Online, h.key)
			}
		case h.connectingActive(now):
			// a re-registered instance reuses the struct and inherits its
			// predecessor's everUp/downSince, so a fresh `connecting` must win
			// over `everUp` or a respawning proxy reads as degraded (or dead,
			// when the inherited downSince is older than 7d) mid-respawn.
			entry := formatProxyEntry(idx, h.address)
			s.Connecting = append(s.Connecting, entry)
			if h.parked {
				s.Waiting = append(s.Waiting, entry)
			} else if h.loginFailing {
				s.LoginFailing = append(s.LoginFailing, entry)
			}
		case h.everUp:
			if !h.downSince.IsZero() && time.Since(h.downSince) >= 7*24*time.Hour {
				s.Dead = append(s.Dead, formatProxyEntry(idx, h.address))
			} else {
				s.Degraded = append(s.Degraded, formatProxyEntry(idx, h.address))
				if isProxy {
					s.Online = append(s.Online, h.key)
				}
			}
		default:
			s.Dead = append(s.Dead, formatProxyEntry(idx, h.address))
		}

		if h.bw != nil {
			pb := proxyBandwidthSnapshot(h.bw)
			s.Bandwidth[formatProxyEntry(idx, h.address)] = pb
		}
	}
	return s
}

func takeProxyBandwidthDeltaLocked(bw *ProxyBandwidth) (billable, moved uint64) {
	if bw == nil {
		return 0, 0
	}
	localBillableRx := subtractInherited(bw.BillableRx.Load(), bw.inheritedBillableRx)
	localBillableTx := subtractInherited(bw.BillableTx.Load(), bw.inheritedBillableTx)
	localBillable := saturatingAddUint64(localBillableRx, localBillableTx)
	if localBillable > bw.takenBillable {
		billable = localBillable - bw.takenBillable
		bw.takenBillable = localBillable
	}
	localMovedRx := subtractInherited(bw.TotalRx.Load(), bw.inheritedMovedRx)
	localMovedTx := subtractInherited(bw.TotalTx.Load(), bw.inheritedMovedTx)
	localMoved := saturatingAddUint64(localMovedRx, localMovedTx)
	if localMoved > bw.takenMoved {
		moved = localMoved - bw.takenMoved
		bw.takenMoved = localMoved
	}
	return billable, moved
}

// inheritV6 adds restored IPv6 totals to the record. Caller holds proxyHealthMu.
func (self *ProxyBandwidth) inheritV6(c metricsProxyCounters) {
	self.TotalRxV6.Add(c.TotalRxV6)
	self.TotalTxV6.Add(c.TotalTxV6)
	self.BillableRxV6.Add(c.BillableRxV6)
	self.BillableTxV6.Add(c.BillableTxV6)
	self.inheritedV6.TotalRx = saturatingAddUint64(self.inheritedV6.TotalRx, c.TotalRxV6)
	self.inheritedV6.TotalTx = saturatingAddUint64(self.inheritedV6.TotalTx, c.TotalTxV6)
	self.inheritedV6.BillableRx = saturatingAddUint64(self.inheritedV6.BillableRx, c.BillableRxV6)
	self.inheritedV6.BillableTx = saturatingAddUint64(self.inheritedV6.BillableTx, c.BillableTxV6)
}

// LocalIPv6Bytes is LocalBytes for the IPv6 part.
func (self *ProxyBandwidth) LocalIPv6Bytes() ProxyBandwidthFamily {
	var f ProxyBandwidthFamily
	if self != nil {
		self.addLocalV6(&f)
	}
	return f
}

// addLocalV6 adds the record's IPv6 bytes of this process to f.
func (self *ProxyBandwidth) addLocalV6(f *ProxyBandwidthFamily) {
	f.BillableRx += subtractInherited(self.BillableRxV6.Load(), self.inheritedV6.BillableRx)
	f.BillableTx += subtractInherited(self.BillableTxV6.Load(), self.inheritedV6.BillableTx)
	f.TotalRx += subtractInherited(self.TotalRxV6.Load(), self.inheritedV6.TotalRx)
	f.TotalTx += subtractInherited(self.TotalTxV6.Load(), self.inheritedV6.TotalTx)
}

// ProxyBandwidthIpv6Lifetime sums the billable IPv6 bytes of the registered
// proxies and of the direct connection, including what earlier runs of the
// provider counted for them.
func ProxyBandwidthIpv6Lifetime() (proxies, direct uint64) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	for _, h := range proxyHealthByIndex {
		if h.bw == nil {
			continue
		}
		billable := h.bw.BillableRxV6.Load() + h.bw.BillableTxV6.Load()
		if h.key == "direct" {
			direct += billable
		} else {
			proxies += billable
		}
	}
	return proxies, direct
}

func subtractInherited(counter, inherited uint64) uint64 {
	if counter < inherited {
		return 0
	}
	return counter - inherited
}

// LocalBytes returns the process-local byte counters for this record,
// excluding totals inherited from persisted counters or hotswap catch-up.
// Callers reading a detached snapshot from ProxyHealthSnapshot can invoke it
// without holding proxyHealthMu.
func (self *ProxyBandwidth) LocalBytes() (billableRx, billableTx, totalRx, totalTx uint64) {
	if self == nil {
		return 0, 0, 0, 0
	}
	return subtractInherited(self.BillableRx.Load(), self.inheritedBillableRx),
		subtractInherited(self.BillableTx.Load(), self.inheritedBillableTx),
		subtractInherited(self.TotalRx.Load(), self.inheritedMovedRx),
		subtractInherited(self.TotalTx.Load(), self.inheritedMovedTx)
}

// proxyUsageLocalLocked returns bw's process-local bytes as usage counters.
// Caller holds proxyHealthMu.
func proxyUsageLocalLocked(bw *ProxyBandwidth) ProxyUsageCounters {
	if bw == nil {
		return ProxyUsageCounters{}
	}
	billableRx, billableTx, totalRx, totalTx := bw.LocalBytes()
	return ProxyUsageCounters{
		TotalRx:    totalRx,
		TotalTx:    totalTx,
		BillableRx: billableRx,
		BillableTx: billableTx,
	}
}

func proxyUsageAdd(a, b ProxyUsageCounters) ProxyUsageCounters {
	return ProxyUsageCounters{
		TotalRx:    saturatingAddUint64(a.TotalRx, b.TotalRx),
		TotalTx:    saturatingAddUint64(a.TotalTx, b.TotalTx),
		BillableRx: saturatingAddUint64(a.BillableRx, b.BillableRx),
		BillableTx: saturatingAddUint64(a.BillableTx, b.BillableTx),
	}
}

func proxyUsageSub(hi, lo ProxyUsageCounters) ProxyUsageCounters {
	sub := func(a, b uint64) uint64 {
		if b >= a {
			return 0
		}
		return a - b
	}
	return ProxyUsageCounters{
		TotalRx:    sub(hi.TotalRx, lo.TotalRx),
		TotalTx:    sub(hi.TotalTx, lo.TotalTx),
		BillableRx: sub(hi.BillableRx, lo.BillableRx),
		BillableTx: sub(hi.BillableTx, lo.BillableTx),
	}
}

// retireProxyUsageLocked moves bw's contribution for key out of the live
// record so a returning identity continues the same running total. Caller
// holds proxyHealthMu.
func retireProxyUsageLocked(key string, bw *ProxyBandwidth) {
	if key == "" || bw == nil {
		return
	}
	local := proxyUsageLocalLocked(bw)
	contribution := proxyUsageSub(local, bw.usageBase)
	if contribution != (ProxyUsageCounters{}) {
		retiredSession.add(key, contribution)
		proxyUsageRetiredByKey[key] = proxyUsageAdd(proxyUsageRetiredByKey[key], contribution)
	}
	bw.usageBase = local
}

// Keep display totals even after usage history prunes a departed identity.
// The record's usageBase already prevents double counting on a rekey.
type sessionUsage struct{ all, direct ProxyUsageCounters }

var retiredSession sessionUsage // protected by proxyHealthMu

func (s *sessionUsage) add(key string, c ProxyUsageCounters) {
	s.all = proxyUsageAdd(s.all, c)
	if key == "direct" {
		s.direct = proxyUsageAdd(s.direct, c)
	}
}

// ProxySessionUsage reports process-local totals, including bytes before the
// first rate sample and bytes of proxies no longer registered.
func ProxySessionUsage() (all, direct ProxyUsageCounters) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	s := retiredSession
	for _, h := range proxyHealthByIndex {
		if h.bw != nil {
			s.add(h.key, proxyUsageSub(proxyUsageLocalLocked(h.bw), h.bw.usageBase))
		}
	}
	return s.all, s.direct
}

// ProxyUsageByKey returns the process-local byte totals per proxy identity key
// for usage history, including direct traffic under "direct". Identity totals
// continue across a proxy leaving and returning under a new display ID, include
// bytes counted before a proxy left, and exclude totals seeded from persisted
// counters or imported at a hot swap. Guarded by proxyHealthMu.
func ProxyUsageByKey() map[string]ProxyUsageCounters {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	live := make(map[string]struct{}, len(proxyHealthByIndex))
	out := make(map[string]ProxyUsageCounters, len(proxyHealthByIndex)+len(proxyUsageRetiredByKey))
	for _, h := range proxyHealthByIndex {
		if h.key == "" || h.bw == nil {
			continue
		}
		live[h.key] = struct{}{}
		out[h.key] = proxyUsageAdd(out[h.key], proxyUsageSub(proxyUsageLocalLocked(h.bw), h.bw.usageBase))
	}
	if len(proxyUsageRetiredByKey) > 0 {
		metricsPersistMu.Lock()
		for key, counters := range proxyUsageRetiredByKey {
			if _, ok := live[key]; !ok {
				_, hasBase := metricsProxyBase[key]
				if !hasBase && metricsProxyPending[key] == (metricsProxyCounters{}) {
					// The stored total is gone and no live record holds the
					// identity, so its bytes are already in earlier history rows.
					delete(proxyUsageRetiredByKey, key)
					continue
				}
			}
			out[key] = proxyUsageAdd(out[key], counters)
		}
		metricsPersistMu.Unlock()
	}
	return out
}

func saturatingAddUint64(a, b uint64) uint64 {
	sum, carry := bits.Add64(a, b, 0)
	if carry != 0 {
		return ^uint64(0)
	}
	return sum
}

// TakeProxyBandwidthDeltas returns process-local billable and total bytes moved
// since the previous call across all registered and recently unregistered
// proxies, excluding totals inherited from persisted counters or hotswap
// catch-up, and advances each proxy's cursor.
func TakeProxyBandwidthDeltas() (billable, moved uint64) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	billable, moved = proxyRetiredBillable, proxyRetiredMoved
	proxyRetiredBillable, proxyRetiredMoved = 0, 0
	retained := proxyRetiredBandwidth[:0]
	for _, record := range proxyRetiredBandwidth {
		b, m := takeProxyBandwidthDeltaLocked(record.bw)
		billable += b
		moved += m
		if b != 0 || m != 0 {
			record.idleTakes = 0
		} else {
			record.idleTakes++
		}
		if record.idleTakes < retiredProxyIdleTakes {
			retained = append(retained, record)
		}
	}
	clear(proxyRetiredBandwidth[len(retained):])
	proxyRetiredBandwidth = retained
	for _, h := range proxyHealthByIndex {
		b, m := takeProxyBandwidthDeltaLocked(h.bw)
		billable += b
		moved += m
	}
	return billable, moved
}

// ProxyBandwidthTotals sums the cumulative billable and total (rx plus tx) byte
// counters across every registered proxy. Unlike ProxyHealthSnapshot it sorts
// and formats nothing, so it is cheap enough to call many times a second for
// live throughput. The sums still drop when a proxy is removed from the pool
// (its bytes leave the aggregate), so callers derive rates from deltas and skip
// a decrease rather than treating it as negative traffic. They do not drop on a
// provider restart: a re-registered proxy is seeded with its persisted totals.
func ProxyBandwidthTotals() (billable, total uint64) {
	billableRx, billableTx, totalRx, totalTx := ProxyBandwidthDirectionTotals()
	return billableRx + billableTx, totalRx + totalTx
}

// ProxyBandwidthDirectionTotals sums the cumulative byte counters across every
// registered proxy, split by billable versus total and by direction. rx counts
// bytes the provider received (download, toward the client) and tx bytes it sent
// (upload, away from the client): both the packet layer in ip.go and the socket
// layer in net.go credit them that way. BillableRx+BillableTx equals
// ProxyBandwidthTotals' billable and TotalRx+TotalTx its total. The sums drop
// when a proxy is removed from the pool, so callers derive rates from deltas and
// skip a decrease.
func ProxyBandwidthDirectionTotals() (billableRx, billableTx, totalRx, totalTx uint64) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	for _, h := range proxyHealthByIndex {
		if h.bw == nil {
			continue
		}
		billableRx += h.bw.BillableRx.Load()
		billableTx += h.bw.BillableTx.Load()
		totalRx += h.bw.TotalRx.Load()
		totalTx += h.bw.TotalTx.Load()
	}
	return billableRx, billableTx, totalRx, totalTx
}

// ProxyBandwidthPacketTotals sums billable IP packets across registered proxies.
// The sums can decrease when a proxy is removed.
func ProxyBandwidthPacketTotals() (billableRxPackets, billableTxPackets uint64) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	for _, h := range proxyHealthByIndex {
		if h.bw != nil {
			billableRxPackets += h.bw.BillableRxPackets.Load()
			billableTxPackets += h.bw.BillableTxPackets.Load()
		}
	}
	return
}

// ProxyBandwidthFamily is the IPv6 share of the bandwidth counters summed
// across registered proxies. The IPv4 share is each base total minus the field
// here, clamped at zero, so a reader needs no separate IPv4 walk.
type ProxyBandwidthFamily struct {
	BillableRx, BillableTx uint64
	TotalRx, TotalTx       uint64
}

// retireProxyV6Locked carries a departing proxy's IPv6 bytes forward for the
// metrics counter. The counters are read under the record's traffic lock, which
// an IPv6 credit holds across its base and IPv6 adds, so a credit in flight is
// carried whole or left whole instead of being split between the two counters.
// Taking the maximum keeps a second removal of the same record from counting
// its bytes twice. Caller holds proxyHealthMu.
func retireProxyV6Locked(bw *ProxyBandwidth) {
	if bw == nil {
		return
	}
	bw.trafficMu.Lock()
	live := ProxyBandwidthFamily{
		BillableRx: subtractInherited(bw.BillableRxV6.Load(), bw.inheritedV6.BillableRx),
		BillableTx: subtractInherited(bw.BillableTxV6.Load(), bw.inheritedV6.BillableTx),
		TotalRx:    subtractInherited(bw.TotalRxV6.Load(), bw.inheritedV6.TotalRx),
		TotalTx:    subtractInherited(bw.TotalTxV6.Load(), bw.inheritedV6.TotalTx),
	}
	bw.trafficMu.Unlock()
	// Only the increase over what this record already contributed goes into
	// the aggregate, so a second retirement of the same bytes is a no-op.
	seen := bw.retiredV6
	plus := func(live, seen uint64) uint64 {
		if seen < live {
			return live - seen
		}
		return 0
	}
	inc := ProxyBandwidthFamily{
		BillableRx: plus(live.BillableRx, seen.BillableRx),
		BillableTx: plus(live.BillableTx, seen.BillableTx),
		TotalRx:    plus(live.TotalRx, seen.TotalRx),
		TotalTx:    plus(live.TotalTx, seen.TotalTx),
	}
	bw.retiredV6.BillableRx = max(seen.BillableRx, live.BillableRx)
	bw.retiredV6.BillableTx = max(seen.BillableTx, live.BillableTx)
	bw.retiredV6.TotalRx = max(seen.TotalRx, live.TotalRx)
	bw.retiredV6.TotalTx = max(seen.TotalTx, live.TotalTx)
	proxyRetiredV6.BillableRx += uint64(inc.BillableRx)
	proxyRetiredV6.BillableTx += uint64(inc.BillableTx)
	proxyRetiredV6.TotalRx += uint64(inc.TotalRx)
	proxyRetiredV6.TotalTx += uint64(inc.TotalTx)
}

// ProxyBandwidthFamilyTotalsMonotonic is the series the provider exposes as a
// counter: live IPv6 bytes plus the final bytes of proxies that have left.
// The chart keeps using ProxyBandwidthFamilyTotals, whose live sums let it
// derive a consistent IPv4 share from the matching live base totals.
func ProxyBandwidthFamilyTotalsMonotonic() ProxyBandwidthFamily {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	f := proxyRetiredV6
	for _, h := range proxyHealthByIndex {
		if h.bw == nil {
			continue
		}
		h.bw.addLocalV6(&f)
	}
	return f
}

// ProxyBandwidthFamilyTotals sums the IPv6 byte counters across every registered
// proxy. They cover only IPv6 traffic: IPv4 is derived by the reader from the
// matching ProxyBandwidth*Totals figure minus these, which is why the IPv4
// accounting path pays no extra atomic add. Totals restored from
// the store are left out, so those bytes read as IPv4 here. The sums drop
// when a proxy is removed from the pool, so a reader derives rates from deltas
// and skips a decrease.
func ProxyBandwidthFamilyTotals() ProxyBandwidthFamily {
	var f ProxyBandwidthFamily
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	for _, h := range proxyHealthByIndex {
		if h.bw == nil {
			continue
		}
		h.bw.addLocalV6(&f)
	}
	return f
}

// ProxyBandwidthTraffic is the whole set of live counter sums behind one traffic
// reply: the four directional byte totals, the billable packet totals, and the
// IPv6 share of the directional totals. The IPv4 share is each direction minus
// the IPv6 one, clamped at zero.
type ProxyBandwidthTraffic struct {
	BillableRx, BillableTx uint64
	TotalRx, TotalTx       uint64
	BillableRxPackets      uint64
	BillableTxPackets      uint64
	V6                     ProxyBandwidthFamily
}

// Fast display counters have their own retirement carry. They never feed
// accounting. Capture base and family under the same lock on both paths.
var retiredTraffic ProxyBandwidthTraffic // guarded by proxyHealthMu

func (t *ProxyBandwidthTraffic) addRecord(bw *ProxyBandwidth) {
	if bw == nil {
		return
	}
	bw.trafficMu.Lock()
	defer bw.trafficMu.Unlock()
	br, bt, tr, tt := bw.LocalBytes()
	t.BillableRx += br
	t.BillableTx += bt
	t.TotalRx += tr
	t.TotalTx += tt
	t.BillableRxPackets += bw.BillableRxPackets.Load()
	t.BillableTxPackets += bw.BillableTxPackets.Load()
	bw.addLocalV6(&t.V6)
}

// ProxyBandwidthTrafficTotals sums process-local traffic through retirement.
func ProxyBandwidthTrafficTotals() ProxyBandwidthTraffic {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	t := retiredTraffic
	for _, h := range proxyHealthByIndex {
		t.addRecord(h.bw)
	}
	return t
}

// ProxyBandwidthSnapshotByKey returns the live bandwidth map keyed by proxy
// IDENTITY (ProxySettings.Key(): address, or address+user for a shared-
// gateway proxy) instead of ProxyHealthSnapshot's display format
// "proxy[N] (addr)". Consumers that persist or decide per-identity — the
// earnings store, promotion and trust logic — must key by identity so two
// accounts sharing one gateway address never collide and never credit each
// other's traffic. Same values as the bandwidth map of ProxyHealthSnapshot,
// different keys; both read the same registry under the same lock.
func ProxyBandwidthSnapshotByKey() map[string]*ProxyBandwidth {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	return proxyBandwidthSnapshotByKeyLocked()
}

func proxyBandwidthSnapshotByKeyLocked() map[string]*ProxyBandwidth {
	bandwidth := proxyBandwidthRecordsByKeyLocked()
	for key, bw := range bandwidth {
		bandwidth[key] = proxyBandwidthSnapshot(bw)
	}
	return bandwidth
}

func proxyBandwidthRecordsByKeyLocked() map[string]*ProxyBandwidth {
	bandwidth := make(map[string]*ProxyBandwidth)
	for _, idx := range sortedIndicesLocked() {
		h := proxyHealthByIndex[idx]
		if h.key == "" || h.bw == nil {
			continue
		}
		bandwidth[h.key] = h.bw
	}
	return bandwidth
}

// ProxyHealthHeartbeat builds the per-heartbeat report and advances the transition
// baseline. Call exactly once per heartbeat. On the first call it only establishes
// the baseline (no transition events). NewlyDead is populated only when confirmDead
// is true (caller passes uptime >= deadConfirmDelay), once per never-up proxy.
func ProxyHealthHeartbeat(confirmDead bool) ProxyHealthReport {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()

	now := time.Now()
	first := !proxyBaselineSet
	var r ProxyHealthReport
	r.Bandwidth = make(map[string]*ProxyBandwidth)

	for _, idx := range sortedIndicesLocked() {
		h := proxyHealthByIndex[idx]
		until := h.clientLimitUntil(now)

		switch {
		case !until.IsZero():
			r.Held = append(r.Held, HeldProxy{Entry: formatProxyEntry(idx, h.address), Until: until})
		case h.currentlyUp:
			r.Up++
			r.DirectUp = r.DirectUp || h.key == "direct"
		case h.parked:
			r.Parked = append(r.Parked, formatProxyEntry(idx, h.address))
		case h.connectingActive(now):
			// still trying to connect — not degraded or dead. Checked before
			// everUp for the same reason as ProxyHealthSnapshot: a re-registered
			// instance inherits its predecessor's everUp/downSince and must not
			// read as degraded while its fresh connection attempt is running.
			r.Connecting = append(r.Connecting, formatProxyEntry(idx, h.address))
			if h.loginFailing {
				r.LoginFailing = append(r.LoginFailing, formatProxyEntry(idx, h.address))
			}
		case h.everUp && (h.downSince.IsZero() || now.Sub(h.downSince) < 7*24*time.Hour):
			r.Degraded = append(r.Degraded, formatProxyErrorEntry(idx, h.address, &h.failures, h.lastError, h.lastErrorAt))
		default:
			r.Dead = append(r.Dead, formatProxyErrorEntry(idx, h.address, &h.failures, h.lastError, h.lastErrorAt))
		}

		if h.bw != nil {
			entry := formatProxyEntry(idx, h.address)
			pb := proxyBandwidthSnapshot(h.bw)
			r.Bandwidth[entry] = pb
			if h.key != "" {
				if r.BandwidthIdentities == nil {
					r.BandwidthIdentities = make(map[string]string)
				}
				r.BandwidthIdentities[entry] = h.key
			}
		}

		if !first {
			switch {
			case h.currentlyUp && !h.lastSeenUp:
				ev := ProxyEvent{Index: idx, Address: h.address}
				if h.recovered && !h.downSince.IsZero() {
					ev.After = now.Sub(h.downSince)
				}
				r.Recovered = append(r.Recovered, ev)
			case !h.currentlyUp && h.lastSeenUp && until.IsZero():
				r.NewlyDegraded = append(r.NewlyDegraded, ProxyEvent{Index: idx, Address: h.address})
			}
		}

		// Only mark as "newly dead" if the proxy was NOT connecting
		// (never got a chance = still trying = not dead)
		if confirmDead && until.IsZero() && !h.currentlyUp && !h.everUp && !h.connectingActive(now) && !h.deadLogged {
			r.NewlyDead = append(r.NewlyDead, ProxyEvent{Index: idx, Address: h.address})
			h.deadLogged = true
		}

		h.lastSeenUp = h.currentlyUp
		h.recovered = false
	}

	proxyBaselineSet = true
	r.LifetimeRecovered = proxyRecoverEvents
	r.LifetimeLost = proxyLossEvents
	return r
}

// ProxyHealthStatus represents the live health of a proxy
type ProxyHealthStatus struct {
	Health         string
	DownSince      time.Time
	AuthFailures   int64
	TransportDrops int64
	TimeoutFails   int64
	LatencyMs      int64
	SocksLatencyMs int64
}

// ProxyHealthByKey returns the current health classification for each
// registered proxy, keyed by identity key (see ProxySettings.Key()). Used to
// update proxy.state snapshots.
func ProxyHealthByKey() map[string]ProxyHealthStatus {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	now := time.Now()
	result := make(map[string]ProxyHealthStatus, len(proxyHealthByIndex))
	for _, h := range proxyHealthByIndex {
		health := "dead"
		switch {
		case !h.clientLimitUntil(now).IsZero():
			health = "held"
		case h.currentlyUp:
			health = "up"
		case h.connectingActive(now):
			// a re-registered instance reuses the struct and inherits its predecessor's
			// everUp/downSince, so a fresh `connecting` must win over `everUp` or a
			// respawning proxy reads as degraded. Once the connecting window goes stale
			// (connectingStaleAfter), it falls back to the degraded tier so a hung
			// respawn stays visible as degraded rather than "connecting" forever.
			// Mirrors the IsDegraded() guard.
			health = "connecting"
		case h.everUp:
			health = degradedTierFromDuration(time.Since(h.downSince))
		}
		latencyNs := int64(0)
		socksLatencyNs := int64(0)
		if h.bw != nil {
			latencyNs = h.bw.LatencyNs.Load()
			socksLatencyNs = h.bw.SocksLatencyNs.Load()
		}
		result[h.key] = ProxyHealthStatus{
			Health:         health,
			DownSince:      h.downSince,
			AuthFailures:   h.failures.AuthFailures.Load(),
			TransportDrops: h.failures.TransportDrops.Load(),
			TimeoutFails:   h.failures.TimeoutFailures.Load(),
			LatencyMs:      latencyNs / 1_000_000,
			SocksLatencyMs: socksLatencyNs / 1_000_000,
		}
	}
	return result
}

func degradedTierFromDuration(d time.Duration) string {
	switch {
	case d < 24*time.Hour:
		return "recently_offline"
	case d < 72*time.Hour:
		return "offline"
	case d < 7*24*time.Hour:
		return "long_offline"
	default:
		return "inactive"
	}
}

type DegradedProxyEntry struct {
	Index        int
	Address      string // dial target, for operator-facing display
	Key          string // identity (ProxySettings.Key()); what cancelMap and IsDegraded are keyed by
	DownFor      time.Duration
	TotalRxBytes uint64
	TotalTxBytes uint64
}

// IsDegraded reports whether the proxy at key is degraded right now.
// Mirrors DegradedProxies()'s predicate, plus excludes an instance that is
// mid-connect: RegisterProxy sets connecting=true on every (re)registration
// and reuses the existing *proxyHealth struct for that index rather than
// resetting it, so a freshly respawned instance inherits its predecessor's
// stale everUp/downSince fields until it reports its own first up/down
// transition. Without the connecting check, a brand-new instance would read
// as "degraded" before it had ever attempted to connect. Callers use this to
// re-verify a proxy is still the same stuck instance a decision was made
// about moments earlier, not a since-recovered or since-replaced one.
func IsDegraded(key string) bool {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	h, ok := proxyHealthByKey[key]
	if !ok {
		return false
	}
	now := time.Now()
	return h.clientLimitUntil(now).IsZero() && h.everUp && !h.currentlyUp && !h.downSince.IsZero() && !h.connectingActive(now)
}

func DegradedProxies() []DegradedProxyEntry {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()

	now := time.Now()
	var result []DegradedProxyEntry
	for idx, h := range proxyHealthByIndex {
		if h.clientLimitUntil(now).IsZero() && h.everUp && !h.currentlyUp && !h.downSince.IsZero() && !h.connectingActive(now) {
			entry := DegradedProxyEntry{
				Index:   idx,
				Address: h.address,
				Key:     h.key,
				DownFor: now.Sub(h.downSince),
			}
			if h.bw != nil {
				entry.TotalRxBytes = h.bw.TotalRx.Load()
				entry.TotalTxBytes = h.bw.TotalTx.Load()
			}
			result = append(result, entry)
		}
	}

	return result
}

// ResetProxyHealthForTesting clears the process-wide health registry so one
// unit test cannot observe registrations left behind by a shuffled predecessor.
// The registry is a package global shared by every proxy test; a proxy that
// resamples or relaunches keeps its health entry across tests unless the next
// test clears it, which makes assertions that watch the shared map order
// dependent. Test-only.
func ResetProxyHealthForTesting() {
	proxyHealthMu.Lock()
	proxyHealthByIndex = map[int]*proxyHealth{}
	for i := range proxyVitalsStates {
		proxyVitalsStates[i].Store(0)
	}
	proxyHealthByKey = map[string]*proxyHealth{}
	proxyRetiredBillable = 0
	proxyRetiredMoved = 0
	proxyRetiredBandwidth = nil
	proxyUsageRetiredByKey = map[string]ProxyUsageCounters{}
	savedUnreached = nil
	proxyConnectEvents, proxyDisconnectEvents = 0, 0
	retiredSession = sessionUsage{}
	retiredTraffic = ProxyBandwidthTraffic{}
	proxyRecoverEvents, proxyLossEvents = 0, 0
	proxyBaselineSet = false
	proxyHealthMu.Unlock()
}

// RestartLiveProxyHealthDownClock moves a running down clock to at for the given
// identities. Entries with no clock are left alone: only a new failure may start
// one.
func RestartLiveProxyHealthDownClock(keys []string, at time.Time) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	for _, key := range keys {
		h, ok := proxyHealthByKey[key]
		if !ok || h.downSince.IsZero() {
			continue
		}
		h.downSince = at
	}
}

// NoteLiveProxyHealth records an observed health state for an identity (used
// when a cycle learns health from the persisted state or a probe result).
func NoteLiveProxyHealth(key, health string, downSince time.Time) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	h, ok := proxyHealthByKey[key]
	if ok {
		proxyVitalsTransition(h, nil)
	}
	if !ok {
		h = &proxyHealth{key: key, address: key}
		idx := len(proxyHealthByIndex) + 1
		for proxyHealthByIndex[idx] != nil {
			idx++
		}
		proxyHealthByIndex[idx] = h
		proxyHealthByKey[key] = h
	}
	defer proxyVitalsTransition(nil, h)
	switch health {
	case "up":
		delete(savedUnreached, h.key)
		h.currentlyUp = true
		h.everUp = true
		h.downSince = time.Time{}
	case "dead":
		h.currentlyUp = false
		h.everUp = false
		h.downSince = time.Time{}
	default:
		h.currentlyUp = false
		h.everUp = true
		h.downSince = downSince
	}
}

// UnregisterProxyByKey removes an identity from the health registry.
func UnregisterProxyByKey(key string) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	h, ok := proxyHealthByKey[key]
	if !ok {
		return
	}
	proxyVitalsTransition(h, nil)
	retireProxyUsageLocked(h.key, h.bw)
	foldProxyBandwidthLocked(h.key, h.bw)
	b, m := takeProxyBandwidthDeltaLocked(h.bw)
	proxyRetiredBillable += b
	proxyRetiredMoved += m
	if h.bw != nil {
		proxyRetiredBandwidth = append(proxyRetiredBandwidth, retiredProxyBandwidth{bw: h.bw})
	}
	retiredTraffic.addRecord(h.bw)
	retireProxyV6Locked(h.bw)
	delete(proxyHealthByKey, key)
	for idx, entry := range proxyHealthByIndex {
		if entry == h {
			delete(proxyHealthByIndex, idx)
			backendHealth.Forget(idx)
			break
		}
	}
}
