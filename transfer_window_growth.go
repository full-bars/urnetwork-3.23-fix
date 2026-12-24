package connect

import (
	"sync"
	"sync/atomic"
	"time"
)

// Send window growth, off unless an operator turns it on. A sequence may keep
// more than its configured window outstanding when its path delivers enough to
// use it: twice the delivered rate times the minimum round trip, never more than
// its peer advertises. Only the bytes above the configured window are charged to
// one budget shared by every sequence in the process. There is no pacing.

type sendWindowGrowthPolicy struct {
	enabled       atomic.Bool
	budget        *TransferMemoryBudget
	hostByteCount func() int64
}

var sendWindowGrowth = sendWindowGrowthPolicy{
	budget:        NewTransferMemoryBudget(mib(32)),
	hostByteCount: sync.OnceValue(DetectEffectiveRAMLimitBytes),
}

// SetSendWindowGrowth turns growth on or off. Running sequences follow on their
// next acknowledgement.
func SetSendWindowGrowth(enabled bool) {
	sendWindowGrowth.enabled.Store(enabled)
}

// SendWindowGrowthEnabled reports whether growth is on.
func SendWindowGrowthEnabled() bool {
	return sendWindowGrowth.enabled.Load()
}

// allows reports whether a sequence with this configured window may grow. A
// configured window under 4 MiB, a host under the performance tier and a memory
// target under the reference all hold the configured window.
func (self *sendWindowGrowthPolicy) allows(configured ByteCount) bool {
	if !self.enabled.Load() || configured < mib(4) || isLowMemoryBudget() {
		return false
	}
	switch selectTier(self.hostByteCount()) {
	case Tier3Performance, Tier4Extreme:
		return true
	}
	return false
}

const sendWindowSampleCount = 64
const sendWindowSampleInterval = 10 * time.Millisecond

type sendWindowSample struct {
	at    time.Time
	total ByteCount
}

// the delivered byte count over time, allocated only for a sequence that may grow
type sendWindowSamples struct {
	ring  [sendWindowSampleCount]sendWindowSample
	head  int
	count int
	total ByteCount
}

// growthActive is false when there is nothing for observeAcked to do: growth is
// off and this sequence has none of it left to return.
func (self *sendWindowState) growthActive() bool {
	return sendWindowGrowth.enabled.Load() || self.samples != nil
}

// observeAcked records delivered bytes and, at most once per sample interval,
// resizes the growth held above configured.
func (self *sendWindowState) observeAcked(
	byteCount ByteCount,
	now time.Time,
	configured ByteCount,
	roundTrip func(time.Time) time.Duration,
) {
	if !sendWindowGrowth.allows(configured) {
		self.release()
		self.samples = nil
		return
	}
	if self.samples == nil {
		self.samples = &sendWindowSamples{}
	}
	samples := self.samples
	samples.total += byteCount
	if 0 < samples.count && now.Sub(samples.ring[samples.head].at) < sendWindowSampleInterval {
		return
	}
	samples.head = (samples.head + 1) % sendWindowSampleCount
	samples.ring[samples.head] = sendWindowSample{at: now, total: samples.total}
	samples.count = min(samples.count+1, sendWindowSampleCount)

	advertised, ok := self.advertised()
	rtt := roundTrip(now)
	if !ok || rtt <= 0 || samples.count < 2 {
		self.release()
		return
	}
	// the rate over the last two round trips, or as far back as the ring goes
	newest := samples.ring[samples.head]
	older := newest
	for i := 1; i < samples.count; i += 1 {
		older = samples.ring[(samples.head-i+sendWindowSampleCount)%sendWindowSampleCount]
		if max(2*rtt, 4*sendWindowSampleInterval) <= newest.at.Sub(older.at) {
			break
		}
	}
	span := newest.at.Sub(older.at)
	if span <= 0 {
		return
	}
	perRoundTrip := ByteCount(float64(newest.total-older.total) * float64(rtt) / float64(span))
	self.resize(min(2*perRoundTrip, advertised) - configured)
}

// resize moves the held growth toward want. One sequence takes no more than a
// quarter of the budget.
func (self *sendWindowState) resize(want ByteCount) {
	budget := sendWindowGrowth.budget
	want = max(0, min(want, budget.TotalByteCount()/4))
	if want < self.held {
		self.budget.Release(self.held - want)
		self.held = want
		return
	}
	more := min(want-self.held, budget.Available())
	if 0 < more && budget.TryReserve(more) {
		self.held += more
		self.budget = budget
	}
}

// release returns the held growth to the shared budget.
func (self *sendWindowState) release() {
	if 0 < self.held {
		self.budget.Release(self.held)
		self.held = 0
	}
}
