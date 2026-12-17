package urnettools

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// The load is the change in CPU seconds over the time between the polls that
// saw it, and a cached reply with the same figure takes no sample.
func TestTopCPULoadFromChangeInSeconds(t *testing.T) {
	var c topCPU
	base := time.Unix(1_790_000_000, 0)
	c.observe(10.0, base)
	if len(c.hist) != 0 {
		t.Fatalf("the first reading made a sample: %v", c.hist)
	}
	c.observe(10.0, base.Add(300*time.Millisecond)) // a cached reply
	c.observe(10.5, base.Add(time.Second))          // half a core over one second
	if len(c.hist) != 1 || math.Abs(c.load-0.5) > 1e-9 {
		t.Fatalf("load = %v after %d samples, want 0.5 after 1", c.load, len(c.hist))
	}
	c.observe(10.5, base.Add(1500*time.Millisecond)) // cached again
	if len(c.hist) != 1 {
		t.Fatalf("a repeated figure took a sample: %v", c.hist)
	}
	c.observe(12.5, base.Add(3*time.Second)) // two cores for two seconds
	if len(c.hist) != 2 || math.Abs(c.load-1.0) > 1e-9 {
		t.Fatalf("load = %v after %d samples, want 1.0 after 2", c.load, len(c.hist))
	}
}

// A figure that goes back means a new provider process. The history starts again.
func TestTopCPUResetsWhenTheFigureGoesBack(t *testing.T) {
	var c topCPU
	base := time.Unix(1_790_000_000, 0)
	c.observe(100, base)
	c.observe(101, base.Add(time.Second))
	c.observe(1, base.Add(2*time.Second))
	if len(c.hist) != 0 || c.load != 0 {
		t.Fatalf("history kept across a restart: %v load %v", c.hist, c.load)
	}
	c.observe(1.25, base.Add(3*time.Second))
	if len(c.hist) != 1 || math.Abs(c.load-0.25) > 1e-9 {
		t.Fatalf("load = %v after the restart, want 0.25", c.load)
	}
}

// The history is bounded.
func TestTopCPUHistoryIsBounded(t *testing.T) {
	var c topCPU
	base := time.Unix(1_790_000_000, 0)
	for i := 0; i < topCPUHistory+50; i++ {
		c.observe(float64(i)*0.1, base.Add(time.Duration(i)*time.Second))
	}
	if len(c.hist) != topCPUHistory {
		t.Fatalf("kept %d samples, want %d", len(c.hist), topCPUHistory)
	}
}

// The Resources panel shows the load and a trend beside it, and a provider that
// sends no CPU figure has no cpu row.
func TestTopResourcesShowsCPULoad(t *testing.T) {
	m, clock := liveModel(t, time.Second)
	for i := 0; i < 30; i++ {
		clock.Advance(time.Second)
		s := topFlowing(t)
		sec := float64(i) * (0.3 + 0.01*float64(i))
		s.Resources.CPUSeconds = &sec
		m.apply(m.gen, s, nil)
	}
	b := tui.New(120, 40)
	renderFresh(m, b)
	var line string
	for _, l := range strings.Split(b.String(), "\n") {
		if strings.Contains(l, "cpu ") {
			line = l
		}
	}
	if !strings.Contains(line, "%") || !strings.ContainsAny(line, "▁▂▃▄▅▆▇█") {
		t.Fatalf("the cpu row has no load and trend: %q", line)
	}

	m2, clock2 := liveModel(t, time.Second)
	clock2.Advance(time.Second)
	m2.apply(m2.gen, topFlowing(t), nil)
	b2 := tui.New(120, 40)
	renderFresh(m2, b2)
	if strings.Contains(b2.String(), "cpu ") {
		t.Fatalf("a provider with no CPU figure drew a cpu row:\n%s", b2.String())
	}
}
