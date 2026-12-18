package urnettools

import "time"

// topCPUHistory is how many load samples top keeps for the cpu trend.
const topCPUHistory = 600

// topCPUCachedWithin is how close two readings dated by the poll must be for an
// unchanged figure to count as the same cached reply.
const topCPUCachedWithin = 2 * time.Second

// topCPU turns the provider's cumulative CPU seconds into a load, where 1.0 is
// one core.
//
// A provider that sends the time it read the figure (exact) gives the best
// answer: the load is the change in CPU time over the change in that time, so
// reply latency does not matter and a repeated reading, which has the same
// time, is skipped. Without it the poll's arrival time stands in. The provider
// builds its snapshot at most once a second, so an unchanged figure within a
// short gap is then a cached reply and takes no sample. After a longer gap the
// process really used no CPU, and a zero load is recorded.
type topCPU struct {
	sec    float64
	at     time.Time
	ok     bool
	load   float64
	hist   []float64
	histAt []time.Time
	// seen is when the client received the reading. The history is plotted on
	// the client clock, so a provider clock that runs ahead or behind cannot
	// push samples out of the chart window. The load still uses the provider time.
	seen time.Time
}

// observe takes the CPU seconds of one snapshot read at the given time. A figure
// that went back means a new provider process, so the history starts again.
func (c *topCPU) observe(sec float64, at time.Time, exact bool) {
	if !c.ok || sec < c.sec {
		if c.ok {
			c.hist, c.histAt = nil, nil
		}
		c.sec, c.at, c.ok, c.load = sec, at, true, 0
		return
	}
	dt := at.Sub(c.at)
	if dt <= 0 {
		return
	}
	if sec == c.sec && !exact && dt < topCPUCachedWithin {
		return
	}
	c.load = (sec - c.sec) / dt.Seconds()
	c.sec, c.at = sec, at
	c.hist = append(c.hist, c.load)
	plotAt := at
	if !c.seen.IsZero() {
		plotAt = c.seen
	}
	c.histAt = append(c.histAt, plotAt)
	if len(c.hist) > topCPUHistory {
		c.hist = c.hist[len(c.hist)-topCPUHistory:]
		c.histAt = c.histAt[len(c.histAt)-topCPUHistory:]
	}
}

func (c *topCPU) reset() { *c = topCPU{} }
