package urnettools

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
)

// braillePeakDotCol returns the rightmost dot column (0 .. 2*w-1) of the
// highest lit braille dot in the upper plot area of b, or -1 if no braille dot
// is drawn. For a series with one dominant spike, this tracks the exact
// rendered column of that spike on screen.
func braillePeakDotCol(b *tui.Buffer, l remoteChartLayout) int {
	// Top-to-bottom within each cell: bit masks for dot rows 0..3.
	leftBits := [4]rune{0x01, 0x02, 0x04, 0x40}
	rightBits := [4]rune{0x08, 0x10, 0x20, 0x80}
	for y := l.upY; y < l.upY+l.upRows; y++ {
		for dotRow := 0; dotRow < 4; dotRow++ {
			col := -1
			for x := 0; x < b.Width(); x++ {
				r := b.Cell(x, y).Rune
				if r < 0x2800 || r > 0x28ff {
					continue
				}
				bits := r - 0x2800
				if bits&leftBits[dotRow] != 0 {
					col = 2 * x
				}
				if bits&rightBits[dotRow] != 0 {
					col = 2*x + 1
				}
			}
			if col >= 0 {
				return col
			}
		}
	}
	return -1
}

// TestTopRemoteClientRingNeverStepsRight reproduces the right-stepping bug on
// the Traffic (Remote) panel when using the client-side traffic ring
// (m.trafficHistory), which top --demo and unindexed or fast-polled providers
// take. With jittered polls (0.0s, 1.3s, 2.1s, 3.4s, ...) and 10 rendered
// frames between each pair of polls, a fixed spike must only move left
// (non-increasing drawn column) and the newest sample time must never decrease.
func TestTopRemoteClientRingNeverStepsRight(t *testing.T) {
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: base}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.winLevel = 1 // 1m window

	// Initial snapshot without HistorySeq (same path as top --demo and older
	// providers) carrying one clear spike 10 seconds before t=0.
	snap := topFlowing(t)
	snap.Rate.HistorySeq = 0
	hist := make([]float64, 60)
	total := make([]float64, 60)
	for i := range hist {
		hist[i] = 100 * 1024
		total[i] = 160 * 1024
	}
	hist[50] = 10 * 1024 * 1024 // single dominant spike
	total[50] = 16 * 1024 * 1024
	snap.Rate.HistoryBps = hist
	snap.Traffic.TotalHistoryBps = total
	m.apply(m.gen, snap, nil)

	// Seed the live counter window with an initial reading at t=0.0s so the
	// next traffic poll populates m.trafficHistory from snap + live delta.
	var billableBytes, totalBytes uint64 = 1_000_000, 1_600_000
	m.applyTraffic(m.gen, &LiveTraffic{
		AtUnixNano:    base.UnixNano(),
		BillableBytes: billableBytes,
		TotalBytes:    totalBytes,
	}, nil)

	// Jittered poll schedule crossing second boundaries unevenly.
	polls := []time.Duration{
		0,
		1300 * time.Millisecond,
		2100 * time.Millisecond,
		3400 * time.Millisecond,
		4200 * time.Millisecond,
		5500 * time.Millisecond,
	}

	const w, h = 80, 13
	layout := remoteLayout(h)

	prevCol := -1
	var prevNewest time.Time
	frames := 0

	for i := 1; i < len(polls); i++ {
		prevPoll := polls[i-1]
		nextPoll := polls[i]

		// Apply a traffic poll at prevPoll (skipping i==1 since t=0 was applied
		// above; apply at i>1 and also apply a 100ms-later priming poll before
		// the loop would be unnecessary once i==2 runs, so trigger at each poll).
		if i == 1 {
			// Push one traffic reading at 0.2s so trafficHistory is populated
			// right from the first interval.
			clock.t = base.Add(200 * time.Millisecond)
			billableBytes += 20 * 1024
			totalBytes += 32 * 1024
			m.applyTraffic(m.gen, &LiveTraffic{
				AtUnixNano:    clock.t.UnixNano(),
				BillableBytes: billableBytes,
				TotalBytes:    totalBytes,
			}, nil)
		} else {
			dt := prevPoll - polls[i-2]
			clock.t = base.Add(prevPoll)
			billableBytes += uint64(100 * 1024 * dt.Seconds())
			totalBytes += uint64(160 * 1024 * dt.Seconds())
			m.applyTraffic(m.gen, &LiveTraffic{
				AtUnixNano:    clock.t.UnixNano(),
				BillableBytes: billableBytes,
				TotalBytes:    totalBytes,
			}, nil)
		}

		// Render 10 evenly spaced frames between prevPoll and nextPoll.
		start := prevPoll
		if i == 1 {
			start = 200 * time.Millisecond
		}
		step := (nextPoll - start) / 10
		for f := 0; f < 10; f++ {
			clock.t = base.Add(start + time.Duration(f)*step)
			_, _, newest, _, ok := m.remoteData()
			if !ok {
				t.Fatalf("frame %d at %v: remoteData returned !ok", frames, clock.t.Sub(base))
			}
			if !prevNewest.IsZero() && newest.Before(prevNewest) {
				t.Errorf("frame %d at %v: newest decreased from %v to %v", frames, clock.t.Sub(base), prevNewest.Sub(base), newest.Sub(base))
			}
			prevNewest = newest

			b := tui.New(w, h)
			m.drawRemote(b)
			col := braillePeakDotCol(b, layout)
			if col < 0 {
				t.Fatalf("frame %d at %v: no braille peak drawn", frames, clock.t.Sub(base))
			}
			if prevCol >= 0 && col > prevCol {
				t.Errorf("frame %d at %v: rendered spike stepped right from dot col %d to %d (newest=%v)",
					frames, clock.t.Sub(base), prevCol, col, newest.Sub(base))
			}
			prevCol = col
			frames++
		}
	}
	if frames < 40 {
		t.Fatalf("only checked %d frames", frames)
	}
}

// TestTopDirectionUnindexedNeverStepsRight reproduces the right-stepping bug on
// the Overview, Billable and Total direction charts when a provider does not
// send HistorySeq (HistorySeq == 0) and polls land with jitter across the
// provider's sub-second tick phase.
func TestTopDirectionUnindexedNeverStepsRight(t *testing.T) {
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: base}
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.winLevel = 1 // 1m window

	// Synthetic unindexed provider ticking at phase 0.37s with a single
	// dominant spike at sample index 20.
	const phase = 0.37
	const spikeIdx = 20
	makeSnap := func(atSec float64) *NodeSnapshot {
		s := topFlowing(t)
		s.Rate.HistorySeq = 0
		newestIdx := int(atSec - phase)
		if atSec-phase < float64(newestIdx) {
			newestIdx--
		}
		hist := make([]float64, 60)
		for i := range hist {
			idx := newestIdx - 59 + i
			if idx == spikeIdx {
				hist[i] = 10 * 1024 * 1024
			} else {
				hist[i] = 100 * 1024
			}
		}
		s.Rate.HistoryBps = hist
		dir := SnapshotTrafficDirection{HistoryBps: hist}
		s.Traffic.TotalHistoryBps = hist
		s.Traffic.Directions = &SnapshotTrafficDirections{
			BillableRx: dir, BillableTx: dir, TotalRx: dir, TotalTx: dir,
		}
		return s
	}

	// Jittered polls: at 30.0s, 31.3s, 32.1s, 33.4s, 34.1s, 35.4s.
	// Notice 33.4s -> newestIdx=33 (2 new samples) and 34.1s -> newestIdx=33
	// (0 new samples, while wall second jumped from 33 to 34).
	polls := []time.Duration{
		0,
		1300 * time.Millisecond,
		2100 * time.Millisecond,
		3400 * time.Millisecond,
		4100 * time.Millisecond,
		5400 * time.Millisecond,
	}

	const w, h = 80, 13
	layout := remoteLayout(h)

	prevCol := -1
	var prevNewest time.Time
	frames := 0

	for i := 0; i < len(polls)-1; i++ {
		pollAt := polls[i]
		nextPoll := polls[i+1]
		clock.t = base.Add(pollAt)
		m.apply(m.gen, makeSnap(30.0+pollAt.Seconds()), nil)

		step := (nextPoll - pollAt) / 10
		for f := 0; f < 10; f++ {
			clock.t = base.Add(pollAt + time.Duration(f)*step)
			_, _, _, _, newest, _, ok := m.directionData(true)
			if !ok {
				t.Fatalf("frame %d at %v: directionData returned !ok", frames, clock.t.Sub(base))
			}
			if !prevNewest.IsZero() && newest.Before(prevNewest) {
				t.Errorf("frame %d at %v: newest decreased from %v to %v", frames, clock.t.Sub(base), prevNewest.Sub(base), newest.Sub(base))
			}
			prevNewest = newest

			b := tui.New(w, h)
			m.drawDirectionChart(b, "billable", true, false)
			col := braillePeakDotCol(b, layout)
			if col < 0 {
				t.Fatalf("frame %d at %v: no braille peak drawn", frames, clock.t.Sub(base))
			}
			if prevCol >= 0 && col > prevCol {
				t.Errorf("frame %d at %v: rendered spike stepped right from dot col %d to %d (newest=%v)",
					frames, clock.t.Sub(base), prevCol, col, newest.Sub(base))
			}
			prevCol = col
			frames++
		}
	}
	if frames < 40 {
		t.Fatalf("only checked %d frames", frames)
	}
}

// TestTopRemoteFastAndSlowIntervalsNeverStepsRight verifies the client-ring
// path both at sub-second poll intervals (pushColumn, even when the provider
// sends HistorySeq) and at >1s poll intervals (pushSlot).
func TestTopRemoteFastAndSlowIntervalsNeverStepsRight(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interval time.Duration
		polls    []time.Duration
	}{
		{
			name:     "fast-500ms",
			interval: 500 * time.Millisecond,
			polls: []time.Duration{
				0,
				600 * time.Millisecond,
				1300 * time.Millisecond,
				1900 * time.Millisecond,
				2600 * time.Millisecond,
				3400 * time.Millisecond,
			},
		},
		{
			name:     "slow-2s",
			interval: 2 * time.Second,
			polls: []time.Duration{
				0,
				2300 * time.Millisecond,
				4100 * time.Millisecond,
				6400 * time.Millisecond,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
			clock := &fakeClock{t: base}
			m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
			m.interval = tc.interval
			m.winLevel = 1 // 1m window

			snap := topFlowing(t)
			snap.Rate.HistorySeq = 500 // real provider with HistorySeq
			if tc.interval > time.Second {
				snap.Rate.HistorySeq = 0 // force client-ring fallback on slow interval
			}
			hist := make([]float64, 60)
			total := make([]float64, 60)
			for i := range hist {
				hist[i] = 100 * 1024
				total[i] = 160 * 1024
			}
			hist[50] = 10 * 1024 * 1024
			total[50] = 16 * 1024 * 1024
			snap.Rate.HistoryBps = hist
			snap.Traffic.TotalHistoryBps = total
			m.apply(m.gen, snap, nil)

			var billableBytes, totalBytes uint64 = 1_000_000, 1_600_000
			m.applyTraffic(m.gen, &LiveTraffic{
				AtUnixNano:    base.UnixNano(),
				BillableBytes: billableBytes,
				TotalBytes:    totalBytes,
			}, nil)

			const w, h = 80, 13
			layout := remoteLayout(h)
			prevCol := -1
			var prevNewest time.Time
			frames := 0

			for i := 1; i < len(tc.polls); i++ {
				prevPoll := tc.polls[i-1]
				nextPoll := tc.polls[i]
				start := prevPoll
				if i == 1 {
					start = 200 * time.Millisecond
					clock.t = base.Add(start)
					billableBytes += 20 * 1024
					totalBytes += 32 * 1024
					m.applyTraffic(m.gen, &LiveTraffic{
						AtUnixNano:    clock.t.UnixNano(),
						BillableBytes: billableBytes,
						TotalBytes:    totalBytes,
					}, nil)
				} else {
					dt := prevPoll - tc.polls[i-2]
					clock.t = base.Add(prevPoll)
					billableBytes += uint64(100 * 1024 * dt.Seconds())
					totalBytes += uint64(160 * 1024 * dt.Seconds())
					m.applyTraffic(m.gen, &LiveTraffic{
						AtUnixNano:    clock.t.UnixNano(),
						BillableBytes: billableBytes,
						TotalBytes:    totalBytes,
					}, nil)
				}

				step := (nextPoll - start) / 10
				for f := 0; f < 10; f++ {
					clock.t = base.Add(start + time.Duration(f)*step)
					_, _, newest, _, ok := m.remoteData()
					if !ok {
						t.Fatalf("frame %d: remoteData returned !ok", frames)
					}
					if !prevNewest.IsZero() && newest.Before(prevNewest) {
						t.Errorf("frame %d: newest decreased from %v to %v", frames, prevNewest.Sub(base), newest.Sub(base))
					}
					prevNewest = newest

					b := tui.New(w, h)
					m.drawRemote(b)
					col := braillePeakDotCol(b, layout)
					if col < 0 {
						t.Fatalf("frame %d: no braille peak drawn", frames)
					}
					if prevCol >= 0 && col > prevCol {
						t.Errorf("frame %d at %v: rendered spike stepped right from dot col %d to %d (newest=%v)",
							frames, clock.t.Sub(base), prevCol, col, newest.Sub(base))
					}
					prevCol = col
					frames++
				}
			}
			if frames < 20 {
				t.Fatalf("only checked %d frames", frames)
			}
		})
	}
}

// TestTopDemoSourceProvidesHistorySeqAndMonotonicNewest verifies that top
// --demo sets HistorySeq on snapshots and keeps newest monotonic across
// jittered polls on both Overview direction charts and the Traffic panel.
func TestTopDemoSourceProvidesHistorySeqAndMonotonicNewest(t *testing.T) {
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: base}
	src := newDemoTopSource(clock.Now).(demoTopSource)
	m := newTestModel(tui.DefaultTheme(), []Provider{demoProvider()}, clock)
	m.winLevel = 1

	polls := []time.Duration{
		0,
		1300 * time.Millisecond,
		2100 * time.Millisecond,
		3400 * time.Millisecond,
		4200 * time.Millisecond,
	}
	var prevDirNewest, prevRemoteNewest time.Time
	for i := 0; i < len(polls)-1; i++ {
		pollAt := polls[i]
		nextPoll := polls[i+1]
		clock.t = base.Add(pollAt)
		snap, err := src.Fetch(demoProvider())
		if err != nil {
			t.Fatalf("demo Fetch failed: %v", err)
		}
		if snap.Rate.HistorySeq == 0 {
			t.Fatalf("demo Fetch returned HistorySeq == 0 at %v", pollAt)
		}
		m.apply(m.gen, snap, nil)
		lt, err := src.FetchTraffic(demoProvider())
		if err != nil {
			t.Fatalf("demo FetchTraffic failed: %v", err)
		}
		m.applyTraffic(m.gen, lt, nil)

		step := (nextPoll - pollAt) / 10
		for f := 0; f < 10; f++ {
			clock.t = base.Add(pollAt + time.Duration(f)*step)
			_, _, _, _, dirNewest, _, ok := m.directionData(true)
			if !ok {
				t.Fatalf("directionData returned !ok at %v", clock.t.Sub(base))
			}
			if !prevDirNewest.IsZero() && dirNewest.Before(prevDirNewest) {
				t.Errorf("direction newest decreased from %v to %v", prevDirNewest.Sub(base), dirNewest.Sub(base))
			}
			prevDirNewest = dirNewest

			_, _, remNewest, _, ok := m.remoteData()
			if !ok {
				t.Fatalf("remoteData returned !ok at %v", clock.t.Sub(base))
			}
			if !prevRemoteNewest.IsZero() && remNewest.Before(prevRemoteNewest) {
				t.Errorf("remote newest decreased from %v to %v", prevRemoteNewest.Sub(base), remNewest.Sub(base))
			}
			prevRemoteNewest = remNewest
		}
	}
}
