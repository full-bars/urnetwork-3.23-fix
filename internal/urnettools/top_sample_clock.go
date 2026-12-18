package urnettools

import "time"

// topSampleClock gives every provider history sample one local time that does
// not change from one snapshot to the next.
//
// The provider numbers its per-second history samples (Rate.HistorySeq is the
// index of the newest). A graph that dates the newest sample by the local clock
// instead, say "the second now is in", moves every sample whenever the poll and
// the provider's tick fall on different sides of a second boundary, and the
// graph steps back to the right before the next poll brings it forward again.
//
// A sample with index n was recorded at a fixed time, so (arrival of a snapshot
// that holds n) minus n times the interval is the same constant for every n,
// plus the delay of that one poll. The smallest value seen lately is the one
// with the least delay, so the clock keeps the smallest of the last
// topSampleClockKeep observations, and dates sample n at that constant plus n
// times the interval.
type topSampleClock struct {
	interval time.Duration
	lastSeq  uint64
	base     time.Time
	offsets  []time.Duration
	next     int
	min      time.Duration // the smallest offset of the last topSampleClockKeep observations
	cur      time.Duration // the offset samples are dated by: follows min, but only creeps up
	ok       bool
}

// topSampleClockKeep is how many recent snapshots the minimum is taken over,
// about five minutes of polls at one a second. It is long enough to hold a poll
// that arrived promptly and short enough to follow a slow drift between the two
// clocks.
const topSampleClockKeep = 300

// topSampleClockCreep is the most the dating may move later on one poll. A
// millisecond a second is far below a dot of the graph, and still follows a
// drift of 0.1% between the provider's clock and ours.
const topSampleClockCreep = time.Millisecond

func (c *topSampleClock) reset() { *c = topSampleClock{} }

// observe records a snapshot that arrived at arrival and whose newest history
// sample has index seq. A provider that sends no index (seq 0) is ignored. An
// index that went down means the provider restarted, and a changed interval
// means the samples are spaced differently, so the clock starts over.
func (c *topSampleClock) observe(arrival time.Time, seq uint64, interval time.Duration) {
	if seq == 0 || interval <= 0 {
		return
	}
	if c.ok && (seq < c.lastSeq || interval != c.interval) {
		c.reset()
	}
	c.interval, c.lastSeq = interval, seq
	if !c.ok {
		c.base = arrival
	}
	c.observeElapsed(arrival.Sub(c.base), seq, interval)
}

// observeElapsed applies an elapsed arrival time from the clock base.
func (c *topSampleClock) observeElapsed(elapsed time.Duration, seq uint64, interval time.Duration) {
	offset := elapsed - time.Duration(seq)*interval
	if len(c.offsets) < topSampleClockKeep {
		c.offsets = append(c.offsets, offset)
	} else {
		c.offsets[c.next] = offset
		c.next = (c.next + 1) % topSampleClockKeep
	}
	c.min = c.offsets[0]
	for _, o := range c.offsets[1:] {
		c.min = min(c.min, o)
	}
	// A better poll moves the dating at once, which moves samples earlier and
	// so the same way the graph scrolls. When the best poll ages out of the
	// window the dating creeps up by at most topSampleClockCreep a poll instead
	// of jumping, so a retained sample never steps right.
	switch {
	case !c.ok || c.min < c.cur:
		c.cur = c.min
	default:
		c.cur = min(c.min, c.cur+topSampleClockCreep)
	}
	c.ok = true
}

// at is the local time of the history sample with index seq. ok is false until a
// snapshot with an index has been observed.
func (c *topSampleClock) at(seq uint64) (time.Time, bool) {
	if !c.ok || seq == 0 {
		return time.Time{}, false
	}
	return c.base.Add(c.cur + time.Duration(seq)*c.interval), true
}

// historyNewest is the local time of the newest sample of the current snapshot's
// history, for a graph that places the whole history on a time axis. It falls
// back to the clock second for a provider that sends no sample index.
func (m *topModel) historyNewest(interval time.Duration) time.Time {
	if m.snap != nil {
		if t, ok := m.sampleClock.at(m.snap.Rate.HistorySeq); ok {
			return t
		}
	}
	// No sample count: date the history from when the snapshot was accepted, so
	// it stays put between snapshots and ages when they stop.
	if !m.snapAt.IsZero() {
		return m.snapAt.Truncate(interval)
	}
	return m.now().Truncate(interval)
}
