package cpuwindow

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"runtime"
	"testing"
	"time"
)

func varint(v uint64) []byte        { var b [10]byte; n := binary.PutUvarint(b[:], v); return b[:n] }
func number(n int, v uint64) []byte { return append(varint(uint64(n<<3)), varint(v)...) }
func message(n int, b []byte) []byte {
	out := varint(uint64(n<<3 | 2))
	out = append(out, varint(uint64(len(b)))...)
	return append(out, b...)
}
func fixture(name string) []byte {
	var p []byte
	for _, v := range [][2]uint64{{1, 2}, {3, 4}} {
		p = append(p, message(1, append(number(1, v[0]), number(2, v[1])...))...)
	}
	sample := append(message(1, varint(1)), message(2, append(varint(3), varint(30)...))...)
	p = append(p, message(2, sample)...)
	line := number(1, 1)
	loc := append(number(1, 1), message(4, line)...)
	p = append(p, message(4, loc)...)
	p = append(p, message(5, append(number(1, 1), number(2, 5)...))...)
	for _, s := range []string{"", "samples", "count", "cpu", "nanoseconds", name} {
		p = append(p, message(6, []byte(s))...)
	}
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	_, _ = z.Write(p)
	_ = z.Close()
	return b.Bytes()
}
func TestCollectorProfileFixture(t *testing.T) {
	samples, n, lost, err := parseProfile(fixture("x.PlatformTransport).runH3"))
	if err != nil || n != 3 || lost != 0 || len(samples) != 1 {
		t.Fatalf("%v %d %d %+v", err, n, lost, samples)
	}
	r := Aggregate(samples, RuntimeDelta{TotalSec: 10, IdleSec: 2, GCSec: 1, ScavengeSec: 1, UserSec: 6}, lost, false)
	if !r.Valid || r.Rows[H3] != 600 || r.Rows[GC] != 200 || r.Rows[Idle] != 200 {
		t.Fatalf("%+v", r)
	}
	_, _, lost, err = parseProfile(fixture("runtime/pprof.lostProfileEvent"))
	if err != nil || lost != 3 {
		t.Fatalf("lost=%d err=%v", lost, err)
	}
	if _, _, _, err := parseProfile([]byte("bad")); err == nil {
		t.Fatal("accepted invalid profile")
	}
}

// A failure that lands after a full capture still holds its cooldown.
func TestCollectorCooldownStartsAtFailure(t *testing.T) {
	now := time.Unix(100, 0)
	calls := 0
	c := NewCollector(0)
	c.now = func() time.Time { return now }
	c.capture = func(time.Duration) (Result, string) {
		calls++
		now = now.Add(5 * time.Second)
		return Result{}, "unavailable"
	}
	waitIdle := func() {
		for {
			c.mu.Lock()
			running := c.running
			c.mu.Unlock()
			if !running {
				return
			}
			runtime.Gosched()
		}
	}
	c.Get()
	waitIdle()
	if got := c.Get().State; got != "unavailable" || calls != 1 {
		t.Fatalf("state=%s calls=%d", got, calls)
	}
	now = now.Add(5 * time.Second)
	if got := c.Get().State; got != "warming" {
		t.Fatal(got)
	}
	waitIdle()
	if calls != 2 {
		t.Fatalf("calls=%d", calls)
	}
}

// A truncated refresh does not replace the last good result. The reply keeps
// that result with its own age and reports truncation as the latest status.
func TestCollectorTruncatedRefreshKeepsResultAndAge(t *testing.T) {
	now := time.Unix(100, 0)
	c := NewCollector(0)
	c.now = func() time.Time { return now }
	good := Aggregate(nil, RuntimeDelta{TotalSec: 1, IdleSec: 1}, 0, false)
	next := func() (Result, string) { return good, "ok" }
	c.capture = func(time.Duration) (Result, string) { return next() }
	waitIdle := func() {
		for {
			c.mu.Lock()
			running := c.running
			c.mu.Unlock()
			if !running {
				return
			}
			runtime.Gosched()
		}
	}
	c.Get()
	waitIdle()
	next = func() (Result, string) { return Result{Truncated: true}, "unavailable" }
	now = now.Add(20 * time.Second)
	c.Get()
	waitIdle()
	got := c.Get()
	if got.State != "unavailable" || !got.Truncated || got.AgeMS != 20000 || len(got.Rows) == 0 || got.Rows[Idle].Tenths != 1000 {
		t.Fatalf("%+v", got)
	}
	next = func() (Result, string) { return good, "ok" }
	now = now.Add(5 * time.Second)
	c.Get()
	waitIdle()
	if got := c.Get(); got.State != "ok" || got.Truncated || got.AgeMS != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestCollectorStates(t *testing.T) {
	now := time.Unix(100, 0)
	started := make(chan struct{}, 4)
	release := make(chan string, 4)
	done := make(chan struct{}, 4)
	c := NewCollector(0)
	c.now = func() time.Time { return now }
	c.capture = func(time.Duration) (Result, string) {
		started <- struct{}{}
		state := <-release
		defer func() { done <- struct{}{} }()
		return Aggregate(nil, RuntimeDelta{TotalSec: 1, IdleSec: 1}, 0, false), state
	}
	if got := c.Get().State; got != "warming" {
		t.Fatal(got)
	}
	<-started
	if got := c.Get().State; got != "warming" {
		t.Fatal(got)
	}
	release <- "busy"
	<-done
	c.mu.Lock()
	c.mu.Unlock()
	// Synchronize with collect after capture returns.
	for {
		c.mu.Lock()
		running := c.running
		c.mu.Unlock()
		if !running {
			break
		}
	}
	if got := c.Get().State; got != "busy" {
		t.Fatal(got)
	}
	now = now.Add(5 * time.Second)
	if got := c.Get().State; got != "warming" {
		t.Fatal(got)
	}
	<-started
	release <- "unavailable"
	<-done
	for {
		c.mu.Lock()
		running := c.running
		c.mu.Unlock()
		if !running {
			break
		}
	}
	if got := c.Get().State; got != "unavailable" {
		t.Fatal(got)
	}
	now = now.Add(5 * time.Second)
	c.Get()
	<-started
	release <- "ok"
	<-done
	for {
		c.mu.Lock()
		running := c.running
		c.mu.Unlock()
		if !running {
			break
		}
	}
	got := c.Get()
	if got.State != "ok" || got.Rows[Idle].Tenths != 1000 {
		t.Fatalf("%+v", got)
	}
	now = now.Add(14 * time.Second)
	if got := c.Get(); got.State != "ok" || got.AgeMS != 14000 {
		t.Fatalf("%+v", got)
	}
	now = now.Add(time.Second)
	if got := c.Get().State; got != "warming" {
		t.Fatal(got)
	}
	<-started
	release <- "busy"
	<-done
	for {
		c.mu.Lock()
		running := c.running
		c.mu.Unlock()
		if !running {
			break
		}
	}
}
