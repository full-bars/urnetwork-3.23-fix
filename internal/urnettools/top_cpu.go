package urnettools

import "time"

// topCPUHistory is how many load samples top keeps for the cpu trend.
const topCPUHistory = 600

// topCPU turns the provider's cumulative CPU seconds into a load, where 1.0 is
// one core. The provider builds its snapshot at most once a second, so two
// polls can carry the same figure. A sample is taken only when the figure
// changed, dated by the poll that first saw it, so a cached reply never reads as
// an idle second.
type topCPU struct {
	sec  float64
	at   time.Time
	ok   bool
	load float64
	hist []float64
}

// observe takes the CPU seconds of one snapshot accepted at now. A figure that
// went back means a new provider process, so the history starts again.
func (c *topCPU) observe(sec float64, now time.Time) {
	if !c.ok || sec < c.sec {
		if c.ok {
			c.hist = nil
		}
		c.sec, c.at, c.ok, c.load = sec, now, true, 0
		return
	}
	dt := now.Sub(c.at).Seconds()
	if sec == c.sec || dt <= 0 {
		return
	}
	c.load = (sec - c.sec) / dt
	c.sec, c.at = sec, now
	c.hist = append(c.hist, c.load)
	if len(c.hist) > topCPUHistory {
		c.hist = c.hist[len(c.hist)-topCPUHistory:]
	}
}

func (c *topCPU) reset() { *c = topCPU{} }
