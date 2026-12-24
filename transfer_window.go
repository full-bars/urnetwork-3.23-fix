package connect

import (
	"math"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// The send window of a sequence: what its peer advertises it can hold, the
// counters that say how often the window is what limits sending, and the limit
// the sequence admits against. Growth above the configured window is in
// transfer_window_growth.go.

// The advertisement is the peer's capacity to hold data that arrived out of
// order. Data that arrives in order is delivered at once and never held, so the
// advertisement limits a sender only for this long after the peer last reported
// holding something.
const sendWindowHoldLapse = 30 * time.Second

// how often a sequence with data outstanding samples its peer window and
// minimum round trip into the histograms
const sendWindowStatsInterval = time.Second

// upper bounds of the histograms, the last bucket being everything above
var peerWindowBounds = []float64{
	float64(kib(320)), float64(mib(1)), float64(mib(2) + kib(512)), float64(mib(4)),
	float64(mib(8)), float64(mib(16)), float64(mib(32)), math.Inf(1),
}

var minRttBounds = []float64{0.02, 0.05, 0.1, 0.2, 0.5, 1, math.Inf(1)}

var transferWindowCounters struct {
	blockedCount      atomic.Int64
	blockedOwnNanos   atomic.Int64
	blockedPeerNanos  atomic.Int64
	peerWindow        [8]atomic.Int64
	peerWindowSum     atomic.Int64
	peerWindowUnknown atomic.Int64
	minRtt            [7]atomic.Int64
	minRttSumNanos    atomic.Int64
}

// TransferHistogram holds counts per bucket, not cumulative. Counts[i] is the
// samples above Bounds[i-1] and at or below Bounds[i].
type TransferHistogram struct {
	Bounds []float64
	Counts []int64
	Sum    float64
}

func (self TransferHistogram) Count() int64 {
	total := int64(0)
	for _, count := range self.Counts {
		total += count
	}
	return total
}

// TransferWindowStats is a snapshot of the process-wide send window counters.
type TransferWindowStats struct {
	// BlockedCount counts waits for window space. BlockedOwn is the time spent
	// waiting on the sender's own window and BlockedPeer on the smaller window
	// a peer advertised.
	BlockedCount int64
	BlockedOwn   time.Duration
	BlockedPeer  time.Duration
	// PeerWindow and MinRtt are sampled once a second from every sequence with
	// data outstanding. PeerWindow is in bytes, MinRtt in seconds.
	PeerWindow        TransferHistogram
	PeerWindowUnknown int64
	MinRtt            TransferHistogram
	// GrowthHeld is the bytes sequences hold now above their configured windows.
	GrowthHeld ByteCount
}

func TransferWindowStatsNow() TransferWindowStats {
	stats := TransferWindowStats{
		BlockedCount:      transferWindowCounters.blockedCount.Load(),
		BlockedOwn:        time.Duration(transferWindowCounters.blockedOwnNanos.Load()),
		BlockedPeer:       time.Duration(transferWindowCounters.blockedPeerNanos.Load()),
		PeerWindowUnknown: transferWindowCounters.peerWindowUnknown.Load(),
		GrowthHeld:        sendWindowGrowth.budget.UsedByteCount(),
		PeerWindow: TransferHistogram{
			Bounds: append([]float64(nil), peerWindowBounds...),
			Counts: make([]int64, len(peerWindowBounds)),
			Sum:    float64(transferWindowCounters.peerWindowSum.Load()),
		},
		MinRtt: TransferHistogram{
			Bounds: append([]float64(nil), minRttBounds...),
			Counts: make([]int64, len(minRttBounds)),
			Sum:    time.Duration(transferWindowCounters.minRttSumNanos.Load()).Seconds(),
		},
	}
	for i := range stats.PeerWindow.Counts {
		stats.PeerWindow.Counts[i] = transferWindowCounters.peerWindow[i].Load()
	}
	for i := range stats.MinRtt.Counts {
		stats.MinRtt.Counts[i] = transferWindowCounters.minRtt[i].Load()
	}
	return stats
}

func histogramBucket(bounds []float64, value float64) int {
	i := 0
	for i < len(bounds)-1 && bounds[i] < value {
		i += 1
	}
	return i
}

// sendWindowState is one sequence's window state. The advertisement is written
// by the ack worker; everything else is owned by the run loop.
type sendWindowState struct {
	// advertised+1, so zero means the peer never advertised
	advertisedPlusOne atomic.Int64
	// when the peer last acknowledged an item out of order, in nanoseconds
	// elapsed since sendWindowHoldOrigin (the monotonic clock in production).
	// Written by the ack worker, zero until it happens.
	heldAt     atomic.Int64
	nextSample time.Time
	// growth above the configured window, reserved from budget
	held    ByteCount
	budget  *TransferMemoryBudget
	samples *sendWindowSamples
}

func (self *sendWindowState) observeAdvertisement(ack *protocol.Ack) {
	if ack.ReceiveWindowByteCount != nil {
		// bounded so that a hostile value cannot wrap
		self.advertisedPlusOne.Store(int64(min(*ack.ReceiveWindowByteCount, 1<<40)) + 1)
	}
	// a selective ack with a tag is the peer saying it holds an item behind a
	// gap. A window update repeats the latest ack with no tag, which is no new
	// gap and must not restart the hold.
	if ack.Selective && ack.Tag != nil {
		self.observeHeld(time.Now())
	}
}

// advertised is the last window the peer advertised.
func (self *sendWindowState) advertised() (ByteCount, bool) {
	v := self.advertisedPlusOne.Load()
	return ByteCount(v - 1), 0 < v
}

// sendWindowHoldOrigin is the process start value the hold timer counts from,
// so a wall clock step cannot move the hold.
var sendWindowHoldOrigin = time.Now()

func (self *sendWindowState) observeHeld(now time.Time) {
	self.heldAt.Store(now.Sub(sendWindowHoldOrigin).Nanoseconds())
}

// holdClock is the time limit needs. It reads the clock only once the peer has
// held something, which keeps the send path free of it on a clean path.
func (self *sendWindowState) holdClock() time.Time {
	if self.heldAt.Load() == 0 {
		return time.Time{}
	}
	return time.Now()
}

func (self *sendWindowState) holding(now time.Time) bool {
	heldAt := self.heldAt.Load()
	return heldAt != 0 && now.Sub(sendWindowHoldOrigin).Nanoseconds()-heldAt < int64(sendWindowHoldLapse)
}

// The peer window clamp, on unless an operator turns it off. It limits a
// sequence for a short while after its peer reports holding an item out of
// order, to the smaller of its own window and the peer's advertised capacity.
type sendWindowPeerLimitPolicy struct {
	enabled atomic.Bool
}

var sendWindowPeerLimit = func() *sendWindowPeerLimitPolicy {
	policy := &sendWindowPeerLimitPolicy{}
	policy.enabled.Store(true)
	return policy
}()

// SetSendWindowPeerLimit turns the peer window clamp on or off. Running
// sequences follow at once.
func SetSendWindowPeerLimit(enabled bool) {
	sendWindowPeerLimit.enabled.Store(enabled)
}

// SendWindowPeerLimitEnabled reports whether the peer window clamp is on.
func SendWindowPeerLimitEnabled() bool {
	return sendWindowPeerLimit.enabled.Load()
}

// limit is the most a sequence keeps outstanding: the configured window plus any
// held growth, or the peer's advertisement when that is smaller and the peer is
// holding data, in which case byPeer is true. The result is at least one byte,
// so a zero advertisement cannot make an empty queue refuse every item.
func (self *sendWindowState) limit(configured ByteCount, now time.Time) (window ByteCount, byPeer bool) {
	window = configured + self.held
	if sendWindowPeerLimit.enabled.Load() {
		if advertised, ok := self.advertised(); ok && advertised < window && self.holding(now) {
			window, byPeer = advertised, true
		}
	}
	if window < 1 {
		window = 1
	}
	return window, byPeer
}

// sample records the histograms at most once per sendWindowStatsInterval.
func (self *sendWindowState) sample(now time.Time, rttWindow *RttWindow) {
	if now.Before(self.nextSample) {
		return
	}
	self.nextSample = now.Add(sendWindowStatsInterval)
	if window, ok := self.advertised(); ok {
		transferWindowCounters.peerWindow[histogramBucket(peerWindowBounds, float64(window))].Add(1)
		transferWindowCounters.peerWindowSum.Add(int64(window))
	} else {
		transferWindowCounters.peerWindowUnknown.Add(1)
	}
	if rtt := rttWindow.minRtt(now); 0 < rtt {
		transferWindowCounters.minRtt[histogramBucket(minRttBounds, rtt.Seconds())].Add(1)
		transferWindowCounters.minRttSumNanos.Add(int64(rtt))
	}
}

func recordSendWindowBlocked(d time.Duration, byPeer bool) {
	transferWindowCounters.blockedCount.Add(1)
	if byPeer {
		transferWindowCounters.blockedPeerNanos.Add(int64(d))
	} else {
		transferWindowCounters.blockedOwnNanos.Add(int64(d))
	}
}
