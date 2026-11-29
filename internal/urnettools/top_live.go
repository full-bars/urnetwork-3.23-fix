package urnettools

import "time"

// topLive turns polled counter sums into live rates, the way btop does: the rate
// is the counter delta over a short sliding window, so it moves with every poll
// (down to 100ms) instead of once a second.
//
// The counters are sums across the provider's proxies, so they drop when a
// proxy is removed or respawns. A drop is never read as negative traffic: the
// window starts over and the rate is unknown until two samples exist again.
const (
	// topLiveWindow is how much history a rate averages over. One second is
	// long enough to smooth a 100ms poll and short enough to feel live.
	topLiveWindow = time.Second
	// topLiveMinSpan is the shortest span a rate is computed over; samples any
	// closer than this say too little about the rate.
	topLiveMinSpan = 50 * time.Millisecond
)

type liveSample struct {
	at         int64 // provider clock, unix nanoseconds
	billable   uint64
	total      uint64
	hasV6      bool
	billableV6 uint64
	totalV6    uint64
}

type topLive struct {
	samples []liveSample
}

func (l *topLive) reset() {
	l.samples = l.samples[:0]
}

// add records one reading without IPv6 counters.
func (l *topLive) add(at int64, billable, total uint64) {
	l.addWithV6(at, billable, total, false, 0, 0)
}

// addWithV6 records one reading. Readings are timed by the provider's clock,
// not the arrival time, so socket latency does not show up as rate noise.
// A decrease in either the parent sums or the IPv6 sums resets the shared
// window so the parent rate and the IPv4 / IPv6 split always share one span.
func (l *topLive) addWithV6(at int64, billable, total uint64, hasV6 bool, billableV6, totalV6 uint64) {
	if n := len(l.samples); n > 0 {
		last := l.samples[n-1]
		if at <= last.at {
			return // the clock did not advance: nothing to learn from it
		}
		v6Dropped := last.hasV6 && hasV6 && (billableV6 < last.billableV6 || totalV6 < last.totalV6)
		if billable < last.billable || total < last.total || v6Dropped {
			l.samples = l.samples[:0] // counters restarted: begin a new window
		}
	}
	l.samples = append(l.samples, liveSample{
		at:         at,
		billable:   billable,
		total:      total,
		hasV6:      hasV6,
		billableV6: billableV6,
		totalV6:    totalV6,
	})
	// Keep the youngest sample that is at least a window old and everything
	// after it, but never fewer than two, so a slow poll still has a span.
	for len(l.samples) > 2 && time.Duration(at-l.samples[1].at) >= topLiveWindow {
		l.samples = l.samples[1:]
	}
}

// rates returns billable and total bytes per second over the window. ok is
// false until there are two readings far enough apart to say anything.
func (l *topLive) rates() (billable, total float64, ok bool) {
	if len(l.samples) < 2 {
		return 0, 0, false
	}
	first, last := l.samples[0], l.samples[len(l.samples)-1]
	span := time.Duration(last.at - first.at)
	if span < topLiveMinSpan {
		return 0, 0, false
	}
	secs := span.Seconds()
	return float64(last.billable-first.billable) / secs, float64(last.total-first.total) / secs, true
}

// familyRates returns the IPv4 and IPv6 billable and total bytes per second
// over the same window as rates. IPv6 is the v6 counter delta rate and IPv4 is
// the parent rate minus IPv6, clamped at zero. ok is false until two readings
// with IPv6 counters span at least topLiveMinSpan.
func (l *topLive) familyRates() (billableV4, billableV6, totalV4, totalV6 float64, ok bool) {
	if len(l.samples) < 2 {
		return 0, 0, 0, 0, false
	}
	first, last := l.samples[0], l.samples[len(l.samples)-1]
	if !first.hasV6 || !last.hasV6 {
		return 0, 0, 0, 0, false
	}
	if last.billableV6 < first.billableV6 || last.totalV6 < first.totalV6 {
		return 0, 0, 0, 0, false
	}
	span := time.Duration(last.at - first.at)
	if span < topLiveMinSpan {
		return 0, 0, 0, 0, false
	}
	secs := span.Seconds()
	billable := float64(last.billable-first.billable) / secs
	total := float64(last.total-first.total) / secs
	billableV6 = float64(last.billableV6-first.billableV6) / secs
	totalV6 = float64(last.totalV6-first.totalV6) / secs
	billableV4 = clampNonNeg(billable - billableV6)
	totalV4 = clampNonNeg(total - totalV6)
	return billableV4, billableV6, totalV4, totalV6, true
}

// recent is rates over the newest span of at least minSpan, for the zoom graph:
// short enough that it moves with each poll, long enough that a 100ms poll's
// counter granularity does not turn it into noise. ok is false until the window
// holds a span that long.
func (l *topLive) recent(minSpan time.Duration) (billable, total float64, ok bool) {
	if len(l.samples) < 2 {
		return 0, 0, false
	}
	last := l.samples[len(l.samples)-1]
	from := l.samples[0]
	for i := len(l.samples) - 2; i >= 0; i-- {
		if time.Duration(last.at-l.samples[i].at) >= minSpan {
			from = l.samples[i]
			break
		}
	}
	span := time.Duration(last.at - from.at)
	if span < topLiveMinSpan {
		return 0, 0, false
	}
	secs := span.Seconds()
	return float64(last.billable-from.billable) / secs, float64(last.total-from.total) / secs, true
}
