package connect

import (
	"math"
	"sort"
	"sync"
	"time"
)

// metrics_proxy_series.go limits how many proxies get their own per-proxy series
// in the Prometheus output. A host with thousands of proxies would otherwise
// export tens of thousands of lines per scrape, and Prometheus keeps every one as
// a series. The aggregate counters (urnet_billable_bytes_total and so on) are
// not affected: they count every proxy, including the ones left out here.
//
// Membership is sticky. Each proxy has a score: its billable bytes with an
// exponential decay (half-life of about two days). The top N scores are the
// members. A member stays until its rank is past 1.25 x N and it has been a
// member for a day. A proxy that is not a member gets in as soon as its rank is
// within N, so a sudden earner shows within one scrape. A member exports its true
// cumulative counters, so rate() and topk() treat it like any other proxy, and a
// proxy that stays a member never produces a counter reset.

const (
	// DefaultProxySeriesLimit is the number of proxies with per-proxy series when
	// the operator has not set one.
	DefaultProxySeriesLimit = 200

	proxySeriesHysteresis = 1.25
	proxySeriesMinMember  = 24 * time.Hour
	proxySeriesHalfLife   = 48 * time.Hour
	proxySeriesZeroWindow = 24 * time.Hour
)

// proxySeriesLimitFn is read at every render. A value below zero means no limit
// (every proxy), zero means no per-proxy series, a positive value is N.
var proxySeriesLimitFn = func() int { return DefaultProxySeriesLimit }

func proxySeriesLimit() int {
	proxySeriesMu.Lock()
	fn := proxySeriesLimitFn
	proxySeriesMu.Unlock()
	return fn()
}

// SetProxySeriesLimitFunc sets where the render reads the per-proxy series limit.
// The provider passes a function that reads the control setting, so a change of
// the setting applies at the next scrape. A negative result means no limit.
func SetProxySeriesLimitFunc(fn func() int) {
	if fn == nil {
		fn = func() int { return DefaultProxySeriesLimit }
	}
	proxySeriesMu.Lock()
	proxySeriesLimitFn = fn
	proxySeriesMu.Unlock()
}

var proxySeriesMu sync.Mutex

type proxySeriesState struct {
	score        float64
	lastTotal    uint64
	firstSeen    time.Time
	lastBillable time.Time
	member       bool
	memberAt     time.Time
}

// proxySeriesSelector holds the per-proxy scores between scrapes.
type proxySeriesSelector struct {
	state map[string]*proxySeriesState
	last  time.Time
}

func newProxySeriesSelector() *proxySeriesSelector {
	return &proxySeriesSelector{state: map[string]*proxySeriesState{}}
}

// proxySeriesStats describes one selection, for the distribution gauges.
type proxySeriesStats struct {
	Tracked    int
	Exported   int
	ZeroEarner int
	// Share10, Share25 and Share50 are the percentage of the total score held by
	// the lowest 10, 25 and 50 percent of the tracked proxies.
	Share10, Share25, Share50 float64
}

// select updates the scores from the cumulative billable totals (by proxy key)
// and returns the keys that get per-proxy series. limit < 0 selects every key.
func (s *proxySeriesSelector) selectKeys(now time.Time, totals map[string]uint64, limit int) (map[string]bool, proxySeriesStats) {
	decay := 1.0
	if !s.last.IsZero() && now.After(s.last) {
		decay = math.Exp2(-float64(now.Sub(s.last)) / float64(proxySeriesHalfLife))
	}
	s.last = now
	for key := range s.state {
		if _, ok := totals[key]; !ok {
			delete(s.state, key) // the proxy is gone
		}
	}
	keys := make([]string, 0, len(totals))
	for key, total := range totals {
		st := s.state[key]
		if st == nil {
			st = &proxySeriesState{firstSeen: now}
			s.state[key] = st
		}
		var delta uint64
		if total >= st.lastTotal {
			delta = total - st.lastTotal
		} else {
			delta = total // the counter restarted
		}
		st.lastTotal = total
		if delta > 0 {
			st.lastBillable = now
		}
		st.score = st.score*decay + float64(delta)
		keys = append(keys, key)
	}
	// Rank by score, highest first. The key breaks ties so the order is stable.
	sort.Slice(keys, func(i, j int) bool {
		a, b := s.state[keys[i]], s.state[keys[j]]
		if a.score != b.score {
			return a.score > b.score
		}
		return keys[i] < keys[j]
	})
	stats := proxySeriesStats{Tracked: len(keys)}
	var sum float64
	for _, key := range keys {
		st := s.state[key]
		sum += st.score
		if st.lastBillable.IsZero() || now.Sub(st.lastBillable) >= proxySeriesZeroWindow {
			stats.ZeroEarner++
		}
	}
	if n := len(keys); n > 0 && sum > 0 {
		low := func(frac float64) float64 {
			cut := int(float64(n) * frac)
			var part float64
			for _, key := range keys[n-cut:] {
				part += s.state[key].score
			}
			return part / sum * 100
		}
		stats.Share10, stats.Share25, stats.Share50 = low(0.10), low(0.25), low(0.50)
	}

	keep := map[string]bool{}
	if limit == 0 {
		for _, key := range keys {
			s.state[key].member = false
		}
		return keep, stats
	}
	if limit < 0 || limit >= len(keys) {
		for _, key := range keys {
			st := s.state[key]
			if !st.member {
				st.member, st.memberAt = true, now
			}
			keep[key] = true
		}
		stats.Exported = len(keep)
		return keep, stats
	}
	hard := int(math.Ceil(float64(limit) * proxySeriesHysteresis))
	for rank, key := range keys {
		st := s.state[key]
		switch {
		case rank < limit:
			if !st.member {
				st.member, st.memberAt = true, now
			}
		case st.member && (rank >= hard && now.Sub(st.memberAt) >= proxySeriesMinMember):
			st.member = false
		}
		if st.member {
			keep[key] = true
		}
	}
	stats.Exported = len(keep)
	return keep, stats
}
