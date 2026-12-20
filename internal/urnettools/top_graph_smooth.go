package urnettools

import (
	"sync"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// graphSmoothState holds per-graph easing and sub-cell scroll tracking keyed by
// the model's *topScale pointer. This keeps smooth state scoped to each graph
// without changing topModel or topScale fields.
type graphSmoothState struct {
	axis         tui.GraphAxisEase
	lastAnchor   int64
	lastAnchorAt time.Time
	hasAnchor    bool
	seq          uint64
}

var (
	graphSmoothMu    sync.Mutex
	graphSmoothCache = map[*topScale]*graphSmoothState{}
	graphSmoothSeq   uint64
)

const graphSmoothMaxEntries = 128

func getGraphSmoothState(scale *topScale) *graphSmoothState {
	graphSmoothMu.Lock()
	defer graphSmoothMu.Unlock()
	graphSmoothSeq++
	st, ok := graphSmoothCache[scale]
	if !ok {
		if len(graphSmoothCache) >= graphSmoothMaxEntries {
			// Evict the oldest entry so repeated test models do not grow the map.
			var oldestKey *topScale
			var oldestSeq uint64 = ^uint64(0)
			for k, v := range graphSmoothCache {
				if v.seq < oldestSeq {
					oldestSeq = v.seq
					oldestKey = k
				}
			}
			if oldestKey != nil {
				delete(graphSmoothCache, oldestKey)
			}
		}
		st = &graphSmoothState{}
		graphSmoothCache[scale] = st
	}
	// A zeroed topScale means the model reset its scales (for example on
	// provider switch), so reset the easing and scroll anchor state too.
	if scale.top == 0 && st.axis.Current != 0 {
		st.axis.Reset()
		st.hasAnchor = false
		st.lastAnchor = 0
		st.lastAnchorAt = time.Time{}
	}
	st.seq = graphSmoothSeq
	return st
}

// smoothAxisTop advances the eased axis ceiling for scale and mirrors the
// resulting ceiling into scale.top so callers reading scale.top stay in sync.
// If a sudden spike exceeds the eased ceiling, the drawn ceiling rises to at
// least peak so the spike is never clipped off the top of the plot while
// headroom and downward rescaling continue easing smoothly.
func smoothAxisTop(scale *topScale, peak float64, now time.Time, binary bool, hold time.Duration) float64 {
	if scale == nil {
		return tui.NiceCeil(peak, binary)
	}
	st := getGraphSmoothState(scale)
	top := st.axis.Step(peak, now, binary, hold)
	if peak > top {
		top = peak
		st.axis.Current = peak
	}
	scale.top = top
	scale.lowSince = st.axis.LowSince
	return top
}

// smoothViewEnd computes the effective right-edge timestamp for sub-cell
// scrolling. Between traffic readings, the view advances smoothly with the
// render clock (up to maxLead) so the trace shifts by single braille dot
// columns instead of freezing and jumping when the next reading arrives.
func smoothViewEnd(scale *topScale, anchor int64, now time.Time, maxLead time.Duration) int64 {
	if scale == nil || anchor <= 0 {
		return anchor
	}
	st := getGraphSmoothState(scale)
	if !st.hasAnchor || anchor != st.lastAnchor {
		st.lastAnchor = anchor
		st.lastAnchorAt = now
		st.hasAnchor = true
		return anchor
	}
	elapsed := now.Sub(st.lastAnchorAt)
	if elapsed <= 0 {
		return anchor
	}
	if maxLead > 0 && elapsed > maxLead {
		elapsed = maxLead
	}
	return anchor + int64(elapsed)
}
