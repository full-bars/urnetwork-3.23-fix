package cpuwindow

import (
	"bytes"
	"math"
	"runtime"
	"runtime/metrics"
	"runtime/pprof"
	"sync"
	"time"
)

const profileLimit = 512 << 10

type cappedBuffer struct {
	bytes.Buffer
	truncated bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	left := profileLimit - b.Len()
	if left < n {
		b.truncated = true
		if left < 0 {
			left = 0
		}
		p = p[:left]
	}
	_, _ = b.Buffer.Write(p)
	return n, nil
}

type captureFunc func(time.Duration) (Result, string)
type Collector struct {
	mu               sync.Mutex
	window           time.Duration
	capture          captureFunc
	now              func() time.Time
	start, completed time.Time
	failed           time.Time
	running          bool
	state            string
	result           Result
	// truncated is the status of the latest attempt. The result and completed
	// always belong to the last successful capture.
	truncated bool
}

// NewCollector creates an on-demand collector. Durations outside the supported
// range use the default or are capped at ten seconds.
func NewCollector(window time.Duration) *Collector {
	if window <= 0 {
		window = 5 * time.Second
	}
	if window > 10*time.Second {
		window = 10 * time.Second
	}
	return &Collector{window: window, capture: capture, now: time.Now}
}

// Get returns immediately and starts a window only when the cached result has expired.
func (c *Collector) Get() Reply {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	age := int64(0)
	if !c.completed.IsZero() {
		age = now.Sub(c.completed).Milliseconds()
		if age < 0 {
			age = 0
		}
	}
	if c.running {
		return c.reply("warming", age)
	}
	if !c.completed.IsZero() && now.Sub(c.completed) < 15*time.Second && c.state == "ok" {
		return c.reply("ok", age)
	}
	if !c.failed.IsZero() && c.state != "ok" && now.Sub(c.failed) < 5*time.Second {
		return c.reply(c.state, age)
	}
	c.running = true
	c.start = now
	c.state = "warming"
	go c.collect()
	return c.reply("warming", age)
}

// reply sends the last successful result with its own age. The truncated flag
// comes from the latest attempt.
func (c *Collector) reply(state string, age int64) Reply {
	r := c.result.Reply(state, age)
	r.Truncated = c.truncated
	return r
}
func (c *Collector) collect() {
	result, state := c.capture(c.window)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.running = false
	c.state = state
	if state != "ok" {
		c.failed = c.now()
	}
	c.truncated = result.Truncated
	if state == "ok" {
		c.result = result
		c.completed = c.now()
	}
}

var metricNames = []string{"/cpu/classes/total:cpu-seconds", "/cpu/classes/idle:cpu-seconds", "/cpu/classes/gc/total:cpu-seconds", "/cpu/classes/scavenge/total:cpu-seconds", "/cpu/classes/user:cpu-seconds"}

func readMetrics() ([5]float64, bool) {
	var out [5]float64
	m := make([]metrics.Sample, len(metricNames))
	for i, n := range metricNames {
		m[i].Name = n
	}
	metrics.Read(m)
	for i := range m {
		if m[i].Value.Kind() != metrics.KindFloat64 {
			return out, false
		}
		out[i] = m[i].Value.Float64()
	}
	return out, true
}
func capture(window time.Duration) (Result, string) {
	var buf cappedBuffer
	before, ok := readMetrics()
	if !ok {
		return Result{}, "unavailable"
	}
	if err := pprof.StartCPUProfile(&buf); err != nil {
		return Result{}, "busy"
	}
	began := time.Now()
	time.Sleep(window)
	elapsed := stopProfile(began, time.Now, pprof.StopCPUProfile)
	after, ok := readMetrics()
	if !ok {
		return Result{}, "unavailable"
	}
	if buf.truncated {
		return Result{Truncated: true}, "unavailable"
	}
	samples, count, lost, err := parseProfile(buf.Bytes())
	if err != nil {
		return Result{}, "unavailable"
	}
	d := RuntimeDelta{after[0] - before[0], after[1] - before[1], after[2] - before[2], after[3] - before[3], after[4] - before[4]}
	d = windowDelta(d, samples, measuredWindow(window, elapsed), runtime.GOMAXPROCS(0))
	r := Aggregate(samples, d, lost, false)
	r.Samples = count
	if !r.Valid {
		return Result{}, "unavailable"
	}
	return r, "ok"
}

// stopProfile reads the clock before it stops the profiler. Stopping waits for
// the profile writer, and sampling is already off during that wait, so the wait
// must not count as profiled time. A late wake-up before the stop still counts.
func stopProfile(began time.Time, now func() time.Time, stop func()) time.Duration {
	elapsed := now().Sub(began)
	stop()
	return elapsed
}

// measuredWindow returns the time the profiler really ran. A sleep can return
// late, so capacity must use the measured time. A clock that went back or
// stopped gives the requested window.
func measuredWindow(window, elapsed time.Duration) time.Duration {
	if elapsed < window {
		return window
	}
	return elapsed
}

// windowDelta keeps the runtime figures only when they span about one window.
// The runtime refreshes the counters when a GC cycle ends. A quiet window with
// no GC leaves them unchanged, and one GC after a long quiet period makes them
// span many windows. In both cases the profile alone gives the split, with idle
// as the capacity it did not see used. The runtime reads its counters from the
// last stop-the-world snapshot, so a span of the right length can still be
// shifted off the profile. The user time and the GC time (with scavenging) of
// the runtime figures must then each match the profile, or the profile alone is
// used. Equal busy totals are not enough, because the same total can hold a
// different split.
func windowDelta(d RuntimeDelta, samples []Sample, window time.Duration, procs int) RuntimeDelta {
	want := window.Seconds() * float64(procs)
	if d.TotalSec < want/2 || d.TotalSec > want*2 {
		return profileDelta(samples, window, procs)
	}
	p := profileDelta(samples, window, procs)
	limit := want * windowBusyTolerance
	if math.Abs(d.UserSec-p.UserSec) > limit || math.Abs((d.GCSec+d.ScavengeSec)-(p.GCSec+p.ScavengeSec)) > limit {
		return p
	}
	return d
}

// windowBusyTolerance is the share of window capacity by which the runtime and
// profile busy time may differ before the runtime span counts as shifted.
const windowBusyTolerance = 0.15

// profileDelta builds the runtime figures from the profile samples alone.
func profileDelta(samples []Sample, window time.Duration, procs int) RuntimeDelta {
	var user, gc, lost float64
	for _, s := range samples {
		if s.Nanos < 0 {
			return RuntimeDelta{}
		}
		if isLostSample(s) {
			// Lost records keep CPU time that has no stack. It is neither
			// user time nor idle time, so it stays unattributed: it is left
			// out of the split and out of the idle capacity.
			lost += float64(s.Nanos) / 1e9
			continue
		}
		if Classify(s.Stack) == GC {
			gc += float64(s.Nanos) / 1e9
		} else {
			user += float64(s.Nanos) / 1e9
		}
	}
	total := window.Seconds() * float64(procs)
	idle := total - user - gc - lost
	if idle < 0 {
		idle, total = 0, user+gc
	}
	return RuntimeDelta{TotalSec: total, IdleSec: idle, GCSec: gc, UserSec: user}
}

// isLostSample reports the record the profiler writes for samples it dropped.
func isLostSample(s Sample) bool {
	for _, f := range s.Stack {
		if f == "runtime/pprof.lostProfileEvent" {
			return true
		}
	}
	return false
}
