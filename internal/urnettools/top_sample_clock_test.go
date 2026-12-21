package urnettools

import (
	"strings"

	"github.com/urnetwork/connect/internal/tui"
	"math"
	"testing"
	"time"
)

// directionSnapshot is a provider snapshot whose direction histories carry the
// same bursty per-second series as the rate history, so a direction page has
// something to place on its time axis.
func (f fakeProvider) directionSnapshot(t *testing.T, at float64) *NodeSnapshot {
	s := f.snapshot(t, at)
	hist := s.Rate.HistoryBps
	dir := SnapshotTrafficDirection{HistoryBps: hist}
	s.Traffic.Directions = &SnapshotTrafficDirections{BillableRx: dir, BillableTx: dir, TotalRx: dir, TotalTx: dir}
	return s
}

// The user-visible rule for the Remote, Billable and Total pages: a sample is
// drawn at a place that only ever moves left as time passes. A peak that steps
// back to the right, even by a little, reads as the graph jerking. This drives
// the real model with a provider whose ticks sit off the wall clock and polls
// that jitter across that phase, redraws every 100ms, and follows one peak.
func TestTopDirectionGraphSamplesNeverMoveRight(t *testing.T) {
	for _, level := range []int{0, 1, 2} { // 10s, 1m, 5m
		f := fakeProvider{phase: 0.37, epoch: 1_790_000_000}
		m, clock := liveModel(t, 100*time.Millisecond)
		m.winLevel = level
		base := clock.Now()
		snapshotAt := func(k int) float64 { return 30 + float64(k) + 0.2 + 0.35*math.Sin(float64(k)*1.7) }

		// follow the biggest burst among the samples that exist at 40s
		peakJ, peakV := int64(0), 0.0
		for j := f.newest(40) - 8; j <= f.newest(40); j++ {
			if v := burst(j); v > peakV {
				peakJ, peakV = j, v
			}
		}

		const dots = 240
		prevX, frames, right, k := math.NaN(), 0, 0, 0
		worst := 0.0
		for at := 30.0; at < 30+100; at += 0.1 {
			clock.t = base.Add(time.Duration((at - 30) * float64(time.Second)))
			for at >= snapshotAt(k) {
				m.apply(m.gen, f.directionSnapshot(t, snapshotAt(k)), nil)
				k++
			}
			if k == 0 {
				continue // no snapshot with a direction block yet
			}
			up, _, _, _, newest, interval, ok := m.directionData(true)
			if !ok {
				t.Fatal("the direction block is not available")
			}
			chart := remoteChart{Window: m.remoteWindow(), Now: m.now(), Newest: newest, Interval: interval}
			x := math.NaN()
			for _, p := range remotePointsOf(chart, up, dots) {
				if p.v == peakV {
					x = p.x
				}
			}
			if math.IsNaN(x) || at < 41 {
				prevX = math.NaN()
				continue
			}
			frames++
			if !math.IsNaN(prevX) {
				if d := x - prevX; d > 0.05 {
					right++
					worst = math.Max(worst, d)
				}
			}
			prevX = x
		}
		_ = peakJ
		if frames < 20 {
			t.Fatalf("window level %d: the peak was on screen for only %d frames; the test does not exercise the graph", level, frames)
		}
		if right > 0 {
			t.Errorf("window level %d: the peak moved right %d times in %d frames, by up to %.2f dots of %d", level, right, frames, worst, dots)
		}
	}
}

// Polls that arrive with different delays do not move a sample once the clock
// has seen a prompt one: the date of a given sample stays within a few
// milliseconds for the rest of the run.
func TestTopSampleClockHoldsASampleStill(t *testing.T) {
	var c topSampleClock
	base := time.Unix(1_790_000_000, 0)
	const phase = 0.4
	var first time.Time
	worst := time.Duration(0)
	for k := 0; k < 120; k++ {
		arrive := 100 + float64(k) + 0.1 + 0.5*math.Abs(math.Sin(float64(k)*1.3)) // 0.1s to 0.6s late
		seq := uint64(math.Floor(arrive - phase))
		c.observe(base.Add(time.Duration(arrive*float64(time.Second))), seq, time.Second)
		got, ok := c.at(150)
		if !ok {
			t.Fatal("no date after an observation")
		}
		if k == 30 {
			first = got
		}
		if k > 30 {
			if d := got.Sub(first); d < -worst {
				worst = -d
			} else if d > worst {
				worst = d
			}
		}
	}
	if worst > 150*time.Millisecond {
		t.Fatalf("sample 150 moved by %v between polls", worst)
	}
}

func TestTopSampleClockStartsOverWhenTheProviderRestarts(t *testing.T) {
	var c topSampleClock
	base := time.Unix(1_790_000_000, 0)
	c.observe(base, 5000, time.Second)
	if _, ok := c.at(5000); !ok {
		t.Fatal("no date for a sample the clock has seen")
	}
	// the provider restarted: its count is lower, so the old offsets are wrong
	c.observe(base.Add(10*time.Second), 3, time.Second)
	got, _ := c.at(3)
	if want := base.Add(10 * time.Second); got.Sub(want).Abs() > time.Millisecond {
		t.Fatalf("after a restart sample 3 is dated %v, want %v", got, want)
	}
}

func TestTopSampleClockIgnoresAProviderWithoutAnIndex(t *testing.T) {
	var c topSampleClock
	c.observe(time.Unix(1_790_000_000, 0), 0, time.Second)
	if _, ok := c.at(0); ok {
		t.Fatal("a snapshot with no sample index must not date anything")
	}
	if _, ok := c.at(10); ok {
		t.Fatal("the clock dated a sample before it saw one")
	}
}

// The Traffic page follows the same rule as the direction pages. It is driven at
// the default one second poll, where the client keeps one column per poll and
// the polls land a little off the wall second, and the snapshot carries the
// provider's own history besides. The biggest peak on screen is followed from
// frame to frame and must only ever move left.
func TestTopRemotePageSamplesNeverMoveRight(t *testing.T) {
	for _, level := range []int{0, 1, 2} {
		f := fakeProvider{phase: 0.37, epoch: 1_790_000_000}
		m, clock := liveModel(t, time.Second)
		m.winLevel = level
		base := clock.Now()
		snapshotAt := func(k int) float64 { return 30 + float64(k) + 0.2 + 0.35*math.Sin(float64(k)*1.7) }
		latency := func(n int) float64 { return 0.02 + 0.45*math.Abs(math.Sin(float64(n)*2.3)) }

		type pending struct {
			at         float64
			gen        int
			billable   uint64
			total      uint64
			providerAt float64
		}
		var inflight []pending
		const dots = 240
		peakV := math.NaN()
		prevX, frames, right, k, polls := math.NaN(), 0, 0, 0, 0
		worst := 0.0
		for at := 30.0; at < 30+100; at += 0.1 {
			clock.t = base.Add(time.Duration((at - 30) * float64(time.Second)))
			if gen, _, ok := m.wantTraffic(clock.Now()); ok {
				b, tot := f.counters(at)
				inflight = append(inflight, pending{at: at + latency(polls), gen: gen, billable: b, total: tot, providerAt: at})
				polls++
			}
			for len(inflight) > 0 && at >= inflight[0].at {
				p := inflight[0]
				inflight = inflight[1:]
				m.applyTraffic(p.gen, &LiveTraffic{AtUnixNano: int64(p.providerAt * 1e9), BillableBytes: p.billable, TotalBytes: p.total}, nil)
			}
			for at >= snapshotAt(k) {
				m.apply(m.gen, f.directionSnapshot(t, snapshotAt(k)), nil)
				k++
			}
			if at < 41 {
				continue
			}
			up, _, newest, interval, ok := m.remoteData()
			if !ok {
				continue
			}
			chart := remoteChart{Window: m.remoteWindow(), Now: m.now(), Newest: newest, Interval: interval}
			pts := remotePointsOf(chart, up, dots)
			if math.IsNaN(peakV) {
				for _, p := range pts {
					if p.x > 20 && p.x < dots-60 && (math.IsNaN(peakV) || p.v > peakV) {
						peakV = p.v
					}
				}
			}
			x := math.NaN()
			for _, p := range pts {
				if p.v == peakV {
					x = p.x
				}
			}
			if math.IsNaN(x) {
				prevX = math.NaN()
				continue
			}
			frames++
			if !math.IsNaN(prevX) {
				if d := x - prevX; d > 0.05 {
					right++
					worst = math.Max(worst, d)
				}
			}
			prevX = x
		}
		if frames < 10 {
			t.Fatalf("window level %d: the peak was on screen for only %d frames; the test does not exercise the page", level, frames)
		}
		if right > 0 {
			t.Errorf("window level %d: the peak moved right %d times in %d frames, by up to %.2f dots of %d", level, right, frames, worst, dots)
		}
	}
}

func TestEaseNewestSampleGlidesFromThePreviousValue(t *testing.T) {
	now := time.Unix(1_790_000_000, 0)
	mk := func(age time.Duration) []remoteSample {
		return []remoteSample{{now.Add(-age - time.Second).UnixNano(), 10}, {now.Add(-age).UnixNano(), 110}}
	}
	for _, c := range []struct {
		age        time.Duration
		wantLow    float64
		wantHigh   float64
		wantPrefix string
	}{
		{0, 10, 10, "just recorded starts at the previous value"},
		{250 * time.Millisecond, 70, 105, "halfway in time is most of the way in value"},
		{500 * time.Millisecond, 110, 110, "after the glide it is the real value"},
		{900 * time.Millisecond, 110, 110, "old samples are untouched"},
	} {
		s := mk(c.age)
		easeNewestSample(s, now)
		if got := s[1].v; got < c.wantLow-0.001 || got > c.wantHigh+0.001 {
			t.Errorf("%s: got %.2f, want %.1f..%.1f", c.wantPrefix, got, c.wantLow, c.wantHigh)
		}
		if s[0].v != 10 {
			t.Errorf("%s: an older sample changed to %.2f", c.wantPrefix, s[0].v)
		}
	}
	one := []remoteSample{{now.UnixNano(), 5}}
	easeNewestSample(one, now)
	if one[0].v != 5 {
		t.Errorf("a lone sample changed to %.2f", one[0].v)
	}
}

// The Overview draws Billable and Total as the mirrored upload and download
// chart, filled solid, whenever the provider's direction samples are fresh.
func TestTopOverviewDrawsMirroredFilledGraphs(t *testing.T) {
	f := fakeProvider{phase: 0.37, epoch: 1_790_000_000}
	m, clock := liveModel(t, time.Second)
	base := clock.Now()
	for at := 30.0; at < 75; at += 1 {
		clock.t = base.Add(time.Duration((at - 30) * float64(time.Second)))
		m.apply(m.gen, f.directionSnapshot(t, at), nil)
	}
	b := tui.New(120, 40)
	renderFresh(m, b)
	text := b.String()
	for _, want := range []string{"upload", "download", "Billable", "Total traffic"} {
		if !strings.Contains(text, want) {
			t.Errorf("the Overview graphs do not say %q:\n%s", want, text)
		}
	}
	if strings.Count(text, "▲") < 4 || strings.Count(text, "▼") < 4 {
		t.Errorf("each graph needs a peak label above and below its center line:\n%s", text)
	}
	solid := 0
	for _, r := range text {
		if r == '⣿' || r == '⣷' || r == '⣾' || r == '⣧' || r == '⣼' || r == '⣶' {
			solid++
		}
	}
	if solid < 100 {
		t.Errorf("the graphs are not filled solid: %d dense cells\n%s", solid, text)
	}
	t.Log("\n" + text)
}

// The Resources box keeps the resident memory of each snapshot and draws it as a
// trend after the rss figure, starting over with a new provider.
func TestTopResourcesShowsRSSTrend(t *testing.T) {
	m, clock := liveModel(t, time.Second)
	for i := 0; i < 30; i++ {
		clock.Advance(time.Second)
		s := topFlowing(t)
		rss := uint64(2<<30) + uint64(i)*(40<<20)
		s.Resources.RSSBytes = &rss
		m.apply(m.gen, s, nil)
	}
	if got := len(m.rssHist); got < 30 {
		t.Fatalf("kept %d readings of resident memory, want at least 30", got)
	}
	b := tui.New(120, 40)
	renderFresh(m, b)
	var line string
	for _, l := range strings.Split(b.String(), "\n") {
		if strings.Contains(l, "rss ") {
			line = l
		}
	}
	if !strings.ContainsAny(line, "▁▂▃▄▅▆▇█") {
		t.Fatalf("the rss row has no trend: %q", line)
	}
}

// When the best poll ages out of the window the dating may only creep later, so
// a sample the graph already shows never steps right.
func TestTopSampleClockNeverMovesASampleLaterWhenTheBestPollAgesOut(t *testing.T) {
	var c topSampleClock
	base := time.Unix(1_790_000_000, 0)
	var prev time.Time
	worst := time.Duration(0)
	for k := 0; k < 700; k++ {
		late := 800 * time.Millisecond // every poll but the first
		if k == 0 {
			late = 0
		}
		seq := uint64(1000 + k)
		c.observe(base.Add(time.Duration(k)*time.Second+late), seq, time.Second)
		got, _ := c.at(1150)
		if !prev.IsZero() {
			worst = max(worst, got.Sub(prev))
		}
		prev = got
	}
	if worst > topSampleClockCreep {
		t.Fatalf("a retained sample moved %v later in one poll, want at most %v", worst, topSampleClockCreep)
	}
}

// A restarted provider counts its history from its own start, even when the new
// count is already higher than the last one the old process reported.
func TestTopSampleClockStartsOverOnARestartWithAHigherCount(t *testing.T) {
	f := fakeProvider{phase: 0.37, epoch: 1_790_000_000}
	m, clock := liveModel(t, time.Second)
	base := clock.Now()
	for at := 30.0; at < 40; at++ {
		clock.t = base.Add(time.Duration((at - 30) * float64(time.Second)))
		m.apply(m.gen, f.directionSnapshot(t, at), nil)
	}
	clock.t = base.Add(10 * time.Second)
	s := f.directionSnapshot(t, 40)
	s.StartedAt = "2026-12-17T09:00:00Z" // a different process
	s.UptimeSeconds = 2
	s.Rate.HistorySeq += 5000 // already past the old process's count
	m.apply(m.gen, s, nil)
	got, ok := m.sampleClock.at(s.Rate.HistorySeq)
	if !ok || got.Sub(clock.Now()).Abs() > time.Millisecond {
		t.Fatalf("the new process's newest sample is dated %v, want the arrival %v", got, clock.Now())
	}
}

// The 1 hour and 24 hour zooms of the Overview plot their own history, so the
// direction chart, which shows the last minutes, is not used for them.
func TestTopOverviewKeepsItsOwnGraphsForTheLongZooms(t *testing.T) {
	f := fakeProvider{phase: 0.37, epoch: 1_790_000_000}
	m, clock := liveModel(t, time.Second)
	base := clock.Now()
	for at := 30.0; at < 45; at++ {
		clock.t = base.Add(time.Duration((at - 30) * float64(time.Second)))
		m.apply(m.gen, f.directionSnapshot(t, at), nil)
	}
	if !m.directionHasSamples() {
		t.Fatal("the live zoom should use the direction chart")
	}
	for _, hours := range []int{1, 24} {
		m.windowHours = hours
		if m.directionHasSamples() {
			t.Errorf("the %d hour zoom used the direction chart", hours)
		}
	}
}

// A provider that sends no sample count is judged by when its snapshot arrived:
// a snapshot older than the window sends the Overview back to its live graph.
func TestTopOverviewFallsBackWhenAnUnindexedSnapshotGoesStale(t *testing.T) {
	f := fakeProvider{phase: 0.37, epoch: 1_790_000_000}
	m, clock := liveModel(t, time.Second)
	s := f.directionSnapshot(t, 30)
	s.Rate.HistorySeq = 0
	m.apply(m.gen, s, nil)
	if !m.directionHasSamples() {
		t.Fatal("a fresh unindexed snapshot should draw the direction chart")
	}
	clock.Advance(m.remoteWindow() + time.Minute)
	if m.directionHasSamples() {
		t.Fatal("a stale unindexed snapshot kept the direction chart")
	}
}

// When snapshots stop but the traffic polls go on, the Traffic page leaves the
// stale provider history for the client's live ring.
func TestTopRemoteLeavesStaleProviderHistoryForTheLiveRing(t *testing.T) {
	f := fakeProvider{phase: 0.37, epoch: 1_790_000_000}
	m, clock := liveModel(t, time.Second)
	m.apply(m.gen, f.directionSnapshot(t, 30), nil)
	m.trafficHistory.billable = remoteFlat(60, 5)
	m.trafficHistory.total = remoteFlat(60, 9)
	up, _, _, _, ok := m.remoteData()
	if !ok || len(up) != len(m.snap.Rate.HistoryBps) {
		t.Fatalf("a fresh snapshot should give the provider history, got %d samples", len(up))
	}
	clock.Advance(m.remoteWindow() + time.Minute)
	up, _, _, _, ok = m.remoteData()
	if !ok || len(up) != 60 {
		t.Fatalf("stale provider history should give way to the client ring of 60, got %d", len(up))
	}
}

// An empty count draws an empty bar, not a full one beside 0 B.
func TestBytesFamilyBarIsEmptyWithoutBytes(t *testing.T) {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), &fakeClock{t: topBase})
	b := tui.New(80, 1)
	m.familyBarRow(b, 0, "billable", 0, 0)
	got := b.String()
	if strings.ContainsAny(got, "█▓") || !strings.Contains(got, "0 B") {
		t.Fatalf("a zero count drew %q", got)
	}
}

// Times carrying monotonic readings keep elapsed time and dates tied to the
// first observation even if the wall representation of that base changes.
func TestTopSampleClockUsesMonotonicElapsed(t *testing.T) {
	base := time.Now()
	var c topSampleClock
	c.observe(base, 10, time.Second)
	for i := 1; i <= topSampleClockKeep+2; i++ {
		c.observe(base.Add(time.Duration(i)*time.Second), uint64(10+i), time.Second)
	}
	got, ok := c.at(10)
	if !ok || !got.Equal(base) {
		t.Fatalf("date = %v, want %v", got, base)
	}
	if c.offsets[0] != -10*time.Second {
		t.Fatalf("offset = %v", c.offsets[0])
	}
}

func TestTopSampleClockForwardWallJump(t *testing.T) {
	base := time.Unix(1790000000, 0)
	var c topSampleClock
	c.observe(base, 10, time.Second)
	// Model arrivals whose wall clock has jumped forward while elapsed time has
	// advanced normally, including long enough to replace the minimum window.
	for i := 1; i <= topSampleClockKeep+2; i++ {
		wall := base.Add(time.Hour + time.Duration(i)*time.Second)
		elapsed := wall.Sub(base) - time.Hour
		c.lastSeq = uint64(10 + i)
		c.observeElapsed(elapsed, c.lastSeq, time.Second)
	}
	got, ok := c.at(10)
	if !ok || !got.Equal(base) {
		t.Fatalf("date = %v, want %v", got, base)
	}
}

func TestTopSampleClockAmbiguousPeriodicHistoryAdvances(t *testing.T) {
	base := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	hist := []float64{1, 2, 1, 2}
	var c topSampleClock
	c.observeUnindexed(base, hist, time.Second)
	first := c.unindexedNewest
	c.observeUnindexed(base.Add(2*time.Second), hist, time.Second)
	if !c.unindexedNewest.After(first) {
		t.Fatalf("periodic history froze the newest time at %v", c.unindexedNewest)
	}
	if want := base.Add(2 * time.Second); !c.unindexedNewest.Equal(want) {
		t.Fatalf("periodic history newest = %v, want elapsed fallback %v", c.unindexedNewest, want)
	}
}

func TestTopSampleClockAmbiguousPeriod3HistoryAdvances(t *testing.T) {
	base := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	hist := []float64{1, 2, 3, 1, 2}
	if !unindexedHistoryPeriodic(hist) {
		t.Fatal("period-3 history was not detected as periodic")
	}
	var c topSampleClock
	c.observeUnindexed(base, hist, time.Second)
	first := c.unindexedNewest
	c.observeUnindexed(base.Add(3*time.Second), hist, time.Second)
	if !c.unindexedNewest.After(first) {
		t.Fatalf("period-3 history froze the newest time at %v", c.unindexedNewest)
	}
	if want := base.Add(3 * time.Second); !c.unindexedNewest.Equal(want) {
		t.Fatalf("period-3 history newest = %v, want elapsed fallback %v", c.unindexedNewest, want)
	}
}

func TestTopSampleClockNonPeriodicDuplicateStaysPut(t *testing.T) {
	base := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	hist := []float64{1, 2, 3, 4, 5}
	if unindexedHistoryPeriodic(hist) {
		t.Fatal("non-periodic history was detected as periodic")
	}
	var c topSampleClock
	c.observeUnindexed(base, hist, time.Second)
	first := c.unindexedNewest
	c.observeUnindexed(base.Add(2*time.Second), hist, time.Second)
	if !c.unindexedNewest.Equal(first) {
		t.Fatalf("non-periodic duplicate moved newest from %v to %v", first, c.unindexedNewest)
	}
}

func TestTopSampleClockDuplicateSnapshotStaysPut(t *testing.T) {
	base := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	hist := []float64{1, 4, 2, 8}
	var c topSampleClock
	c.observeUnindexed(base, hist, time.Second)
	first := c.unindexedNewest
	c.observeUnindexed(base.Add(2*time.Second), hist, time.Second)
	if !c.unindexedNewest.Equal(first) {
		t.Fatalf("identifiable duplicate moved newest from %v to %v", first, c.unindexedNewest)
	}
}
