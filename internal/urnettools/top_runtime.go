package urnettools

import (
	"errors"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// The parts of `urnet-tools top` that sit beside the throughput picture: the
// zoom window, the steady graph axis and the runtime (Internals) panel. All of it
// is fed by the run loop and drawn from the model alone, like the rest.

const (
	// topZoomSpan is the span each zoom column's rate is taken over. Two or
	// three polls at 100ms: motion on every poll without counter-granularity
	// noise.
	topZoomSpan = 250 * time.Millisecond

	// topScaleHeadroom is how far above the peak a raised axis is put, so a burst
	// a little above the last one does not rescale the chart again.
	topScaleHeadroom = 1.25
	// topScaleHold caps the time the peak must stay well below the axis
	// before it comes down. Short graph windows use their own duration.
	topScaleHold    = 30 * time.Second
	topScaleLowFrac = 0.6

	// topRuntimeHistory bounds the goroutine trend.
	topRuntimeHistory = 120
	// topRateSpan is the window a counter's rate is taken over. At a 100ms poll,
	// two adjacent readings would show a GC counter as 0, 0, 10/s, 0: a rate
	// means events over a stretch long enough to have some.
	topRateSpan = time.Second
	// topRecentKeep bounds the readings held for those rates.
	topRecentKeep = 2 * topRateSpan
	// topGroupsEvery is how often the goroutine profile is asked for while shown.
	// The provider rate-limits itself to the same period; asking faster gains
	// nothing.
	topGroupsEvery = 5 * time.Second

	// Internals panel geometry: frame plus eight rows, and the goroutine list
	// fits the same box. The transport split draws inside whatever height is
	// left, so it never changes whether the panel appears at all.
	topInternalsRows = 10
)

// topScale holds one graph's axis top steady. The top rises at once when the
// data outgrows it, with room for smaller bursts. It comes back down only
// after the peak stays below the low threshold for the hold duration.
type topScale struct {
	top      float64
	lowSince time.Time
}

// update folds in the current peak of the series and returns the axis top to
// use, zero when there is nothing to scale to.
func (s *topScale) update(peak float64, now time.Time, binary bool, hold time.Duration) float64 {
	want := tui.NiceCeil(peak*topScaleHeadroom, binary)
	switch {
	case peak > s.top:
		// The data no longer fits: raise at once, with headroom, so the next
		// burst a little higher does not need another rescale.
		s.top, s.lowSince = want, time.Time{}
	case s.top > 0 && want <= s.top*topScaleLowFrac:
		if s.lowSince.IsZero() {
			s.lowSince = now
		} else if now.Sub(s.lowSince) >= hold {
			s.top, s.lowSince = want, time.Time{}
		}
	default:
		s.lowSince = time.Time{}
	}
	return s.top
}

func (s *topScale) reset() { *s = topScale{} }

func seriesPeak(v []float64) float64 {
	p := 0.0
	for _, x := range v {
		if x > p {
			p = x
		}
	}
	return p
}

// topTrafficHistory keeps sampled rates and the time represented by each column.
// Slow polling uses one-second slots and leaves missing seconds unknown.
type topTrafficHistory struct {
	billable, total []float64
	times           []time.Time
	second          int64
	spans           []time.Duration
	seq             int64
}

func (h *topTrafficHistory) push(at int64, b, t float64) {
	h.pushSlot(at, time.Unix(0, at), b, t)
}

func (h *topTrafficHistory) pushAt(at int64, stamp time.Time, b, t float64) {
	h.pushSlot(at, stamp, b, t)
}

func (h *topTrafficHistory) pushSlot(at int64, stamp time.Time, b, t float64) {
	second := at / int64(time.Second)
	if len(h.billable) > 0 && second < h.second {
		return
	}
	if len(h.billable) == 0 {
		h.second = second
		h.billable, h.total = []float64{b}, []float64{t}
		h.times = []time.Time{stamp}
		h.spans = []time.Duration{time.Second}
		h.seq++
		return
	}
	gap := second - h.second
	if gap >= topGraphCapacity {
		h.billable, h.total, h.times, h.spans = nil, nil, nil, nil
		gap = topGraphCapacity
	}
	if gap > 0 {
		var prev time.Time
		if len(h.times) > 0 {
			prev = h.times[len(h.times)-1]
			if stamp.Before(prev) {
				stamp = prev
			}
		}
		for i := int64(0); i < gap; i++ {
			slotTime := stamp.Add(-time.Duration(gap-1-i) * time.Second)
			if !prev.IsZero() && slotTime.Before(prev) {
				slotTime = prev
			}
			h.billable = append(h.billable, math.NaN())
			h.total = append(h.total, math.NaN())
			h.times = append(h.times, slotTime)
			h.spans = append(h.spans, time.Second)
			h.seq++
			prev = slotTime
		}
	}
	if len(h.billable) > topGraphCapacity {
		trim := len(h.billable) - topGraphCapacity
		h.billable = h.billable[trim:]
		h.total = h.total[trim:]
		if len(h.times) > topGraphCapacity {
			h.times = h.times[len(h.times)-topGraphCapacity:]
		}
		h.spans = h.spans[trim:]
	}
	h.second = second
	h.billable[len(h.billable)-1], h.total[len(h.total)-1] = b, t
}

// pushColumn retains a reading with its actual elapsed span and arrival time.
func (h *topTrafficHistory) pushColumn(at int64, stamp time.Time, span time.Duration, b, t float64) {
	const keep = 8192
	if len(h.times) > 0 && stamp.Before(h.times[len(h.times)-1]) {
		stamp = h.times[len(h.times)-1]
	}
	h.billable = append(h.billable, b)
	h.total = append(h.total, t)
	h.times = append(h.times, stamp)
	h.spans = append(h.spans, span)
	h.second = at / int64(time.Second)
	h.seq++
	if len(h.billable) > keep {
		trim := len(h.billable) - keep
		h.billable = h.billable[trim:]
		h.total = h.total[trim:]
		if len(h.times) > keep {
			h.times = h.times[len(h.times)-keep:]
		}
		h.spans = h.spans[trim:]
	}
}

// topRuntime is what the Internals panel shows and how it is fed.
type topRuntime struct {
	received, groupsReceived time.Time
	ok                       bool // false once the provider says it does not know the command
	busy                     bool
	last                     time.Time
	cur                      *NodeInternals
	recent                   []*NodeInternals // readings of the last topRecentKeep, for rates
	gor                      []float64        // goroutine count per second, oldest first
	gorAt                    int64            // provider clock of the newest gor point
	groups                   *GoroutineGroups
	showing                  bool // the goroutine list replaces the runtime rows
	gOK                      bool
	gBusy                    bool
	gLast                    time.Time
}

func (r *topRuntime) reset() { *r = topRuntime{ok: true, gOK: true} }

// wantInternals is wantTraffic for the runtime read: every poll interval. The
// provider caches it for 100ms, so the counters move at the poll rate.
func (m *topModel) wantInternals(now time.Time) (gen int, p Provider, ok bool) {
	r := &m.rt
	if r.busy || !r.ok || m.conn != topConnected || len(m.providers) == 0 {
		return 0, Provider{}, false
	}
	if m.isSlow() {
		return 0, Provider{}, false // optional: the first thing dropped when the provider struggles
	}
	if !r.last.IsZero() && now.Sub(r.last) < m.interval {
		return 0, Provider{}, false
	}
	r.busy, r.last = true, now
	return m.gen, m.provider(), true
}

// applyInternals folds one runtime reading in. A missed reading only skips a
// sample; a provider that does not know the command drops the panel.
func (m *topModel) applyInternals(gen int, in *NodeInternals, err error) {
	if gen != m.gen {
		return
	}
	r := &m.rt
	r.busy = false
	if m.conn != topConnected {
		return
	}
	switch {
	case errors.Is(err, errRuntimeViewUnsupported):
		r.ok, r.gOK, r.showing = false, false, false
		r.cur, r.recent, r.groups, r.gor = nil, nil, nil, nil
	case isTimeoutErr(err):
		// keep the last reading; expireReadings drops it when it gets old
	case err != nil || in == nil:
		r.clearReading()
	default:
		r.received = m.now()
		r.cur = in
		r.recent = append(r.recent, in)
		// Drop readings older than the rate window needs, and never fewer than
		// two so a slow poll still has a span.
		for len(r.recent) > 2 && time.Duration(in.AtUnixNano-r.recent[1].AtUnixNano) >= topRecentKeep {
			r.recent = r.recent[1:]
		}
		// Keep each fast reading, or one point per second with slow polling.
		if len(r.gor) == 0 || (in.AtUnixNano > r.gorAt && (m.interval <= time.Second || time.Duration(in.AtUnixNano-r.gorAt) >= time.Second)) {
			r.gor = append(r.gor, float64(in.Goroutines))
			r.gorAt = in.AtUnixNano
			if n := len(r.gor) - topRuntimeHistory; n > 0 {
				r.gor = r.gor[n:]
			}
		}
	}
}

// wantGroups asks for the goroutine profile, only while the list is shown.
func (m *topModel) wantGroups(now time.Time) (gen int, p Provider, ok bool) {
	r := &m.rt
	if !r.showing || r.gBusy || !r.gOK || m.conn != topConnected || len(m.providers) == 0 {
		return 0, Provider{}, false
	}
	if m.isSlow() {
		return 0, Provider{}, false // the goroutine profile is the costliest thing top asks for
	}
	if !r.gLast.IsZero() && now.Sub(r.gLast) < topGroupsEvery {
		return 0, Provider{}, false
	}
	r.gBusy, r.gLast = true, now
	return m.gen, m.provider(), true
}

func (m *topModel) applyGroups(gen int, g *GoroutineGroups, err error) {
	if gen != m.gen {
		return
	}
	r := &m.rt
	r.gBusy = false
	if m.conn != topConnected {
		return
	}
	switch {
	case errors.Is(err, errRuntimeViewUnsupported):
		r.gOK, r.showing = false, false
	case isTimeoutErr(err):
		// keep the last reading; expireReadings drops it when it gets old
	case err != nil || g == nil:
		r.groups = nil
	default:
		r.groupsReceived = m.now()
		r.groups = g
	}
}

// hasInternals reports whether there is a runtime reading to draw.
func (m *topModel) hasInternals() bool { return m.rt.ok && m.rt.cur != nil }

// hasTransport reports whether the provider has sent the per-mode transport
// split. A box that has never attempted H3 sends none, and the panel then draws
// exactly the rows it drew before.
func (m *topModel) hasTransport() bool {
	return m.rt.cur != nil && m.rt.cur.Transport != nil
}

// internalsRate is a counter's rate over the newest stretch of at least
// topRateSpan, per second; a younger series uses what it has once that is at
// least a quarter second. ok is false with no usable span, or when the counter
// went backwards (the provider restarted between readings).
func (r *topRuntime) internalsRate(get func(*NodeInternals) uint64) (float64, bool) {
	if r.cur == nil || len(r.recent) < 2 {
		return 0, false
	}
	ref := r.recent[0]
	for i := len(r.recent) - 2; i >= 0; i-- {
		if time.Duration(r.cur.AtUnixNano-r.recent[i].AtUnixNano) >= topRateSpan {
			ref = r.recent[i]
			break
		}
	}
	span := time.Duration(r.cur.AtUnixNano - ref.AtUnixNano)
	a, b := get(ref), get(r.cur)
	if span < topZoomSpan || b < a {
		return 0, false
	}
	return float64(b-a) / span.Seconds(), true
}

// shortFunc trims a profile function name to what fits a narrow column: the
// import path goes, "connect.(*Client).run" stays.
func shortFunc(fn string) string {
	if i := strings.LastIndex(fn, "/"); i >= 0 {
		fn = fn[i+1:]
	}
	fn = strings.TrimPrefix(fn, "connect.")
	// "(*Client).run" is "Client.run": four cells saved, which in a 28 wide
	// panel is the difference between telling two long names apart or not.
	return ptrRecv.ReplaceAllString(fn, "$1")
}

var ptrRecv = regexp.MustCompile(`\(\*([^)]+)\)`)
