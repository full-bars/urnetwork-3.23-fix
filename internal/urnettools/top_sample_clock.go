package urnettools

import (
	"math"
	"time"
)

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

	// Unindexed fallback (providers that omit HistorySeq): keeps the newest
	// sample's date monotonic and bounded by how many new samples actually
	// arrived, so retained samples are never re-dated forward.
	unindexedNewest   time.Time
	unindexedInterval time.Duration
	unindexedTail     []float64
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

// observeUnindexed dates a snapshot from a provider that sends no HistorySeq.
// It detects how many new samples arrived since the previous snapshot and caps
// the new newest time so retained samples never move later (right) and the
// newest time never decreases.
func (c *topSampleClock) observeUnindexed(arrival time.Time, hist []float64, interval time.Duration) {
	if interval <= 0 {
		return
	}
	candidate := arrival.Truncate(interval)
	if c.unindexedNewest.IsZero() || c.unindexedInterval != interval || len(c.unindexedTail) == 0 || len(hist) == 0 {
		if !c.unindexedNewest.IsZero() && candidate.Before(c.unindexedNewest) {
			candidate = c.unindexedNewest
		}
		c.unindexedNewest = candidate
		c.unindexedInterval = interval
		c.unindexedTail = append(c.unindexedTail[:0], hist...)
		return
	}
	next := candidate
	if shift, ok := unindexedHistoryShift(c.unindexedTail, hist); ok {
		if shift == 0 && unindexedHistoryPeriodic(hist) {
			// A repeated periodic history could be the same snapshot or a
			// full period of new samples. Treat it as ambiguous and fall back
			// to the elapsed arrival time instead of freezing the clock.
			if next.Before(c.unindexedNewest) {
				next = c.unindexedNewest
			}
		} else {
			maxAllowed := c.unindexedNewest.Add(time.Duration(shift) * interval)
			if next.After(maxAllowed) {
				next = maxAllowed
			}
		}
	}
	if next.Before(c.unindexedNewest) {
		next = c.unindexedNewest
	}
	c.unindexedNewest = next
	c.unindexedTail = append(c.unindexedTail[:0], hist...)
}

// unindexedHistoryShift finds the smallest non-negative shift k such that prev
// aligns with cur shifted left by k samples. It returns ok=false when the
// overlapping region is constant (for example all zeros) or no shift matches.
func unindexedHistoryShift(prev, cur []float64) (int, bool) {
	if len(prev) == 0 || len(cur) == 0 {
		return 0, false
	}
	minOverlap := min(len(prev), 4)
	for k := 0; k < len(cur); k++ {
		overlap := min(len(prev), len(cur)-k)
		if overlap < minOverlap {
			break
		}
		pStart := len(prev) - overlap
		cStart := len(cur) - k - overlap
		match := true
		constant := true
		first := prev[pStart]
		for i := 0; i < overlap; i++ {
			a, b := prev[pStart+i], cur[cStart+i]
			if a != b && !(math.IsNaN(a) && math.IsNaN(b)) {
				match = false
				break
			}
			if a != first && !(math.IsNaN(a) && math.IsNaN(first)) {
				constant = false
			}
		}
		if match {
			if constant {
				return 0, false
			}
			return k, true
		}
	}
	return 0, false
}

// unindexedHistoryPeriodic reports whether hist repeats with a shorter period,
// so an unchanged history is ambiguous between a duplicate snapshot and a full
// period of new samples.
func unindexedHistoryPeriodic(hist []float64) bool {
	n := len(hist)
	if n < 2 {
		return false
	}
	for period := 1; period < n; period++ {
		// Require a meaningful overlap: a short prefix/tail match with a long
		// uncompared middle is not evidence of a repeating pattern.
		if n-period < (period+1)/2 {
			continue
		}
		match := true
		for i := period; i < n; i++ {
			a, b := hist[i], hist[i-period]
			if a != b && !(math.IsNaN(a) && math.IsNaN(b)) {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// historyNewest is the local time of the newest sample of the current snapshot's
// history, for a graph that places the whole history on a time axis. It falls
// back to the unindexed monotonic clock for a provider that sends no sample index.
func (m *topModel) historyNewest(interval time.Duration) time.Time {
	if m.snap != nil {
		if t, ok := m.sampleClock.at(m.snap.Rate.HistorySeq); ok {
			return t
		}
		if !m.sampleClock.unindexedNewest.IsZero() && m.sampleClock.unindexedInterval == interval {
			return m.sampleClock.unindexedNewest
		}
	}
	// No sample count: date the history from when the snapshot was accepted, so
	// it stays put between snapshots and ages when they stop.
	if !m.snapAt.IsZero() {
		return m.snapAt.Truncate(interval)
	}
	return m.now().Truncate(interval)
}
