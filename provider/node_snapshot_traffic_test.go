package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// Session totals accumulate the same deltas the rate uses, so a proxy that was
// removed or respawned (its counters start over) never adds phantom bytes or
// subtracts real ones.
func TestRateSamplerSessionBytes(t *testing.T) {
	s := newRateSampler()
	s.sample(map[string]uint64{"a": 100, "b": 10}, snapT0) // baseline, counts nothing
	if got := s.session(); got != 0 {
		t.Fatalf("baseline counted %d bytes", got)
	}
	s.sample(map[string]uint64{"a": 150, "b": 10}, snapT0.Add(time.Second)) // a +50
	s.sample(map[string]uint64{"a": 10, "b": 30, "c": 999}, snapT0.Add(2*time.Second))
	// a went down (respawn) so it adds nothing, b +20, c is new and ignored.
	if got := s.session(); got != 70 {
		t.Fatalf("session bytes = %d, want 70", got)
	}
}

func TestSnapshotReportsBillableAndTotalTraffic(t *testing.T) {
	env := &fakeSnapshotEnv{
		now: snapT0, proxies: SnapshotProxies{Up: 1},
		billable: map[string]uint64{"p": 0}, traffic: map[string]uint64{"p": 0},
	}
	c := newNodeSnapshotCollector(env.sources())
	c.tick()
	env.now = env.now.Add(time.Second)
	env.billable, env.traffic = map[string]uint64{"p": 1000}, map[string]uint64{"p": 4000}
	c.tick()
	env.now = env.now.Add(time.Second)
	env.billable, env.traffic = map[string]uint64{"p": 3000}, map[string]uint64{"p": 9000}
	c.tick()

	snap := c.Get()
	tr := snap.Traffic
	if tr.BillableBytes != 3000 || tr.TotalBytes != 9000 {
		t.Fatalf("session totals = %d billable / %d total, want 3000 / 9000", tr.BillableBytes, tr.TotalBytes)
	}
	if tr.TotalNowBps != 5000 || tr.TotalAvg1mBps != 4500 {
		t.Fatalf("total rates now=%d avg1m=%d, want 5000 and 4500", tr.TotalNowBps, tr.TotalAvg1mBps)
	}
	if len(tr.TotalHistoryBps) != 2 || tr.TotalHistoryBps[0] != 4000 || tr.TotalHistoryBps[1] != 5000 {
		t.Fatalf("total history = %v", tr.TotalHistoryBps)
	}
	// The existing billable rate is unchanged.
	if snap.Rate.NowBps != 2000 {
		t.Fatalf("billable rate now = %d, want 2000", snap.Rate.NowBps)
	}
	if tr.LifetimeBillableBytes != nil {
		t.Fatalf("lifetime billable present without a source: %d", *tr.LifetimeBillableBytes)
	}
}

func TestSnapshotLifetimeBillableIsOptional(t *testing.T) {
	env := &fakeSnapshotEnv{now: snapT0.Add(time.Hour), proxies: SnapshotProxies{Up: 1}, lifetime: 12345, hasLifetime: true}
	c := newNodeSnapshotCollector(env.sources())
	got := c.Get().Traffic.LifetimeBillableBytes
	if got == nil || *got != 12345 {
		t.Fatalf("lifetime billable = %v, want 12345", got)
	}
}

// The per-direction block is present only when the provider reports the
// directional counters. An older provider leaves it nil, which is how top knows
// to hide the direction pages.
func TestSnapshotDirectionsBlock(t *testing.T) {
	old := &fakeSnapshotEnv{now: snapT0.Add(time.Hour), proxies: SnapshotProxies{Up: 1}}
	if tr := newNodeSnapshotCollector(old.sources()).Get().Traffic; tr.Directions != nil {
		t.Fatalf("provider without directional counters reported a block: %+v", tr.Directions)
	}

	var state map[string]directionLanes
	env := &fakeSnapshotEnv{now: snapT0, proxies: SnapshotProxies{Up: 1}, dirSource: func() map[string]directionLanes { return state }}
	c := newNodeSnapshotCollector(env.sources())

	state = map[string]directionLanes{"p": {billableRx: 1000, billableTx: 100, totalRx: 5000, totalTx: 500}}
	c.tick() // baseline, counts nothing
	env.now = env.now.Add(time.Second)
	state = map[string]directionLanes{"p": {billableRx: 1300, billableTx: 200, totalRx: 5400, totalTx: 700}}
	c.tick()
	env.now = env.now.Add(time.Second)
	state = map[string]directionLanes{"p": {billableRx: 1600, billableTx: 400, totalRx: 5800, totalTx: 1000}}
	c.tick()

	d := c.Get().Traffic.Directions
	if d == nil {
		t.Fatal("provider with directional counters did not report a block")
	}
	// rx is download (bytes received) and tx is upload (bytes sent). The four
	// lanes carry distinct deltas so a swapped mapping cannot pass.
	wantBillableRx := []int64{300, 300}
	wantBillableTx := []int64{100, 200}
	wantTotalRx := []int64{400, 400}
	wantTotalTx := []int64{200, 300}
	if !reflect.DeepEqual(d.BillableRx.HistoryBps, wantBillableRx) || !reflect.DeepEqual(d.BillableTx.HistoryBps, wantBillableTx) ||
		!reflect.DeepEqual(d.TotalRx.HistoryBps, wantTotalRx) || !reflect.DeepEqual(d.TotalTx.HistoryBps, wantTotalTx) {
		t.Fatalf("history = %v/%v/%v/%v, want %v/%v/%v/%v",
			d.BillableRx.HistoryBps, d.BillableTx.HistoryBps, d.TotalRx.HistoryBps, d.TotalTx.HistoryBps,
			wantBillableRx, wantBillableTx, wantTotalRx, wantTotalTx)
	}
	if d.BillableRx.NowBps != 300 || d.BillableRx.Avg1mBps != 300 ||
		d.BillableTx.NowBps != 200 || d.BillableTx.Avg1mBps != 150 ||
		d.TotalRx.NowBps != 400 || d.TotalRx.Avg1mBps != 400 ||
		d.TotalTx.NowBps != 300 || d.TotalTx.Avg1mBps != 250 {
		t.Fatalf("rates = %+v", d)
	}
}

// One block comes from one sampler generation: every lane it carries is read
// under a single lock acquisition, so a sample() landing between two lane reads
// cannot report one row from one tick and another row from the next. Every lane
// advances by the same amount per tick, so a block built across two ticks shows
// lanes holding different newest values.
func TestDirectionSamplerBlockReadsOneGeneration(t *testing.T) {
	s := newDirectionSampler()
	t0 := time.Unix(1_800_000_000, 0)
	s.sample(map[string]directionLanes{"p": {}}, t0)

	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		// The counters grow by i at tick i, so each tick writes the value i to
		// every base and IPv4 lane. The IPv6 lanes stay zero.
		var sum uint64
		for i := 1; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			sum += uint64(i)
			s.sample(map[string]directionLanes{"p": {billableRx: sum, billableTx: sum, totalRx: sum, totalTx: sum}},
				t0.Add(time.Duration(i)*time.Second))
		}
	}()
	defer func() {
		close(stop)
		writer.Wait()
	}()

	for blocks := 0; blocks < 4000; blocks++ {
		b := s.block()
		base := []struct {
			name string
			d    SnapshotTrafficDirection
		}{
			{"billable rx", b.BillableRx},
			{"billable tx", b.BillableTx},
			{"total rx", b.TotalRx},
			{"total tx", b.TotalTx},
		}
		want := base[0].d.NowBps
		for _, l := range base {
			if l.d.NowBps != want {
				t.Fatalf("block %d mixes two sampler generations: the %s lane holds %d, the billable rx lane %d",
					blocks, l.name, l.d.NowBps, want)
			}
		}

		f := s.familyBlock()
		families := []struct {
			name string
			s    SnapshotFamilySplit
		}{
			{"billable rx", f.BillableRx},
			{"billable tx", f.BillableTx},
			{"total rx", f.TotalRx},
			{"total tx", f.TotalTx},
		}
		wantV4 := families[0].s.V4.NowBps
		for _, l := range families {
			if l.s.V4.NowBps != wantV4 {
				t.Fatalf("block %d mixes two sampler generations: the %s v4 lane holds %d, the billable rx v4 lane %d",
					blocks, l.name, l.s.V4.NowBps, wantV4)
			}
			if l.s.V6.NowBps != 0 {
				t.Fatalf("block %d: the %s v6 lane holds %d, want 0", blocks, l.name, l.s.V6.NowBps)
			}
		}
	}
}

// A respawned proxy restarts its counters at zero. The direction sampler must
// add nothing for that tick instead of wrapping the uint64 subtraction.
func TestDirectionSamplerSkipsDecreases(t *testing.T) {
	s := newDirectionSampler()
	s.sample(map[string]directionLanes{"p": {billableRx: 1000, billableTx: 100, totalRx: 5000, totalTx: 500}}, snapT0) // baseline
	s.sample(map[string]directionLanes{"p": {billableRx: 10, billableTx: 20, totalRx: 30, totalTx: 40}}, snapT0.Add(time.Second))

	for lane := 0; lane < directionLaneCount; lane++ {
		if got := s.history(lane); len(got) != 1 || got[0] != 0 {
			t.Fatalf("lane %d history = %v, want [0]", lane, got)
		}
	}

	// A proxy that disappears adds nothing, and a new key contributes from its
	// own baseline, not from zero.
	s.sample(map[string]directionLanes{}, snapT0.Add(2*time.Second))
	s.sample(map[string]directionLanes{"q": {billableRx: 9000, billableTx: 9000, totalRx: 9000, totalTx: 9000}}, snapT0.Add(3*time.Second))
	if got := s.history(dirTotalTx); !reflect.DeepEqual(got, []int64{0, 0, 0}) {
		t.Fatalf("total tx history = %v, want [0 0 0]", got)
	}
}

// The light reply top polls at 100ms: live counter sums plus a timestamp, no
// snapshot build. The timestamp is the provider's, so rates are computed
// against the provider's clock, not the socket round trip.
func TestLiveTrafficSample(t *testing.T) {
	at := snapT0.Add(90 * time.Minute)
	got := liveTrafficSample(at, func() connect.ProxyBandwidthTraffic {
		return connect.ProxyBandwidthTraffic{
			BillableRx: 300, BillableTx: 400, TotalRx: 900, TotalTx: 1200,
			BillableRxPackets: 5, BillableTxPackets: 7,
			V6: connect.ProxyBandwidthFamily{BillableRx: 10, BillableTx: 12, TotalRx: 20, TotalTx: 30},
		}
	})
	if got.AtUnixNano != at.UnixNano() {
		t.Fatalf("timestamp = %d, want %d", got.AtUnixNano, at.UnixNano())
	}
	if got.BillableBytes != 700 || got.TotalBytes != 2100 {
		t.Fatalf("sums = %d/%d, want 700/2100", got.BillableBytes, got.TotalBytes)
	}
	if got.BillableRxBytes != 300 || got.BillableTxBytes != 400 || got.TotalRxBytes != 900 || got.TotalTxBytes != 1200 {
		t.Fatalf("directions = %+v", got)
	}
	if got.BillableRxBytesV6 != 10 || got.BillableTxBytesV6 != 12 ||
		got.TotalRxBytesV6 != 20 || got.TotalTxBytesV6 != 30 {
		t.Fatalf("ipv6 counters = %+v", got)
	}
}

// The traffic reply reads each proxy's base counter and IPv6 counter together.
// The IPv6 credit writes both under the record's lock, and a reader that took
// the base before the credit and the IPv6 counter after it would report IPv6
// bytes above the matching base, so a client deriving IPv4 from the pair would
// see a value below zero. This holds the credit mid-update and requires the
// reply to carry one pair or the other.
func TestLiveTrafficSamplePairsBaseWithIPv6(t *testing.T) {
	const index = 992712
	connect.RegisterProxy(index, "traffic-pair-test", "traffic-pair-test")
	bw := connect.RegisterProxyBandwidth(index)
	t.Cleanup(func() { connect.UnregisterProxy(index) })

	before := liveTrafficSample(snapT0, connect.ProxyBandwidthTrafficTotals)
	beforeV4 := before.TotalRxBytes - before.TotalRxBytesV6

	partial := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		bw.WithTrafficUpdate(func() {
			bw.TotalRx.Add(100)
			close(partial)
			<-release
			bw.TotalRxV6.Add(100)
		})
	}()
	<-partial

	// The probe sits past the record read, so a signal means the reply's figures
	// were copied while the credit was parked, not that the reader goroutine has
	// only started. A reader that waits for the record's lock signals after the
	// release, so the window is only waited out; whatever the reply carries then
	// has to be a whole pair.
	read := make(chan struct{})
	result := make(chan *LiveTraffic, 1)
	go func() {
		sample := liveTrafficSample(snapT0, func() connect.ProxyBandwidthTraffic {
			totals := connect.ProxyBandwidthTrafficTotals()
			close(read)
			return totals
		})
		result <- sample
	}()
	select {
	case <-read:
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-finished
	observed := <-result
	if v4 := observed.TotalRxBytes - observed.TotalRxBytesV6; v4 != beforeV4 {
		t.Fatalf("the reply mixed a base from one moment with an IPv6 counter from another: ipv4 total = %d, want %d (reply base %d, ipv6 %d)",
			v4, beforeV4, observed.TotalRxBytes, observed.TotalRxBytesV6)
	}
}

// The IP family split reports the IPv6 lane as counted and IPv4 as the base
// lane minus it. The two are separate counters, so a tick can read the IPv6
// delta ahead of its base and drive the difference negative; the split clamps
// it to zero rather than reporting a negative rate.
func TestSnapshotFamilySplit(t *testing.T) {
	// Each quantity moves by a different amount in both families, so a split
	// that reports one quantity's lanes under another's name cannot pass. The
	// last tick reads the IPv6 counter ahead of its base, which must clamp the
	// derived IPv4 lane at zero rather than wrap it.
	var state map[string]directionLanes
	env := &fakeSnapshotEnv{now: snapT0, proxies: SnapshotProxies{Up: 1}, dirSource: func() map[string]directionLanes { return state }}
	src := env.sources()
	src.familyCounters = true
	c := newNodeSnapshotCollector(src)

	state = map[string]directionLanes{"p": {billableRx: 1000, billableTx: 2000, totalRx: 3000, totalTx: 4000, billableRxV6: 100, billableTxV6: 200, totalRxV6: 300, totalTxV6: 400}}
	c.tick() // baseline
	env.now = env.now.Add(time.Second)
	// All v4: the base lanes move and the IPv6 lanes stand still.
	state = map[string]directionLanes{"p": {billableRx: 1400, billableTx: 2300, totalRx: 3200, totalTx: 4100, billableRxV6: 100, billableTxV6: 200, totalRxV6: 300, totalTxV6: 400}}
	c.tick()
	env.now = env.now.Add(time.Second)
	// Mixed: both families move, by a different amount per quantity.
	state = map[string]directionLanes{"p": {billableRx: 2400, billableTx: 3500, totalRx: 4000, totalTx: 5600, billableRxV6: 500, billableTxV6: 700, totalRxV6: 550, totalTxV6: 1100}}
	c.tick()
	env.now = env.now.Add(time.Second)
	// The IPv6 counters arrive one sample before their bases: +300 IPv6 over a
	// +100 base everywhere. IPv4 must read 0, not -200.
	state = map[string]directionLanes{"p": {billableRx: 2500, billableTx: 3600, totalRx: 4100, totalTx: 5700, billableRxV6: 800, billableTxV6: 1000, totalRxV6: 850, totalTxV6: 1400}}
	c.tick()

	d := c.Get().Traffic.Directions
	if d == nil || d.Families == nil {
		t.Fatalf("family counters present but no split reported: %+v", d)
	}
	for _, q := range []struct {
		name   string
		split  SnapshotFamilySplit
		v4Want []int64
		v6Want []int64
	}{
		{"billable rx", d.Families.BillableRx, []int64{400, 600, 0}, []int64{0, 400, 300}},
		{"billable tx", d.Families.BillableTx, []int64{300, 700, 0}, []int64{0, 500, 300}},
		{"total rx", d.Families.TotalRx, []int64{200, 550, 0}, []int64{0, 250, 300}},
		{"total tx", d.Families.TotalTx, []int64{100, 800, 0}, []int64{0, 700, 300}},
	} {
		if !reflect.DeepEqual(q.split.V4.HistoryBps, q.v4Want) || !reflect.DeepEqual(q.split.V6.HistoryBps, q.v6Want) {
			t.Fatalf("%s history = v4 %v v6 %v, want v4 %v v6 %v", q.name, q.split.V4.HistoryBps, q.split.V6.HistoryBps, q.v4Want, q.v6Want)
		}
		if q.split.V4.NowBps != q.v4Want[len(q.v4Want)-1] || q.split.V6.NowBps != q.v6Want[len(q.v6Want)-1] {
			t.Fatalf("%s now = v4 %d v6 %d, want v4 %d v6 %d", q.name, q.split.V4.NowBps, q.split.V6.NowBps, q.v4Want[len(q.v4Want)-1], q.v6Want[len(q.v6Want)-1])
		}
	}
}

// A source that does not count IPv6 traffic reports directional rates without a
// family split, so a reader draws the old page instead of a flat IPv6 line.
func TestSnapshotFamilySplitAbsentWithoutCounters(t *testing.T) {
	state := map[string]directionLanes{"p": {billableRx: 1000, totalRx: 1000}}
	env := &fakeSnapshotEnv{now: snapT0, proxies: SnapshotProxies{Up: 1}, dirSource: func() map[string]directionLanes { return state }}
	c := newNodeSnapshotCollector(env.sources())
	c.tick()
	env.now = env.now.Add(time.Second)
	state = map[string]directionLanes{"p": {billableRx: 2000, totalRx: 2000}}
	c.tick()

	d := c.Get().Traffic.Directions
	if d == nil {
		t.Fatal("directional block missing")
	}
	if d.Families != nil {
		t.Fatalf("family split reported without family counters: %+v", d.Families)
	}
}

// The billable and total samplers read the same per-proxy counters. Building the
// proxy snapshot is the expensive part (about 2ms and 35k allocations at 5000
// proxies), so a tick that samples both must build it once, not twice.
func TestBandwidthShareBuildsOncePerTick(t *testing.T) {
	now := snapT0
	reads := 0
	share := newBandwidthShare(func() time.Time { return now }, 500*time.Millisecond, func() proxyBandwidthRead {
		reads++
		return proxyBandwidthRead{
			billable:   map[string]uint64{"p": uint64(reads)},
			total:      map[string]uint64{"p": uint64(reads) * 10},
			directions: map[string]directionLanes{"p": {billableRx: 1, billableTx: 2, totalRx: 3, totalTx: 4}},
		}
	})

	b1, t1, d1 := share.get()
	if reads != 1 || b1["p"] != 1 || t1["p"] != 10 || d1["p"].billableRx != 1 || d1["p"].totalTx != 4 {
		t.Fatalf("reads=%d billable=%v total=%v directions=%v, want one read serving both", reads, b1, t1, d1)
	}

	now = now.Add(time.Second) // the next tick
	b2, t2, d2 := share.get()
	if reads != 2 || b2["p"] != 2 || t2["p"] != 20 || d2["p"].billableTx != 2 {
		t.Fatalf("next tick: reads=%d billable=%v total=%v directions=%v, want a fresh read", reads, b2, t2, d2)
	}
}

// The graph buckets history against the absolute index of its newest sample, so
// that index must only ever grow by one per recorded sample, and must keep
// growing after the 600 slot ring wraps.
func TestRateSamplerSeqCountsEverySampleAndSurvivesTheRingWrapping(t *testing.T) {
	s := newRateSampler()
	if s.seq() != 0 {
		t.Fatalf("seq = %d before any sample", s.seq())
	}
	at := snapT0
	s.sample(map[string]uint64{"a": 0}, at) // the baseline records nothing
	if s.seq() != 0 {
		t.Fatalf("the baseline sample was counted: seq = %d", s.seq())
	}
	for i := 1; i <= snapshotRingSize+250; i++ {
		at = at.Add(time.Second)
		s.sample(map[string]uint64{"a": uint64(i)}, at)
		if got := s.seq(); got != uint64(i) {
			t.Fatalf("after %d samples seq = %d", i, got)
		}
	}
	if len(s.history()) != snapshotRingSize {
		t.Fatalf("history holds %d samples, want the ring's %d", len(s.history()), snapshotRingSize)
	}
}

func TestSnapshotCarriesTheHistorySeqOfItsNewestSample(t *testing.T) {
	env := &fakeSnapshotEnv{now: snapT0, proxies: SnapshotProxies{Up: 1}, billable: map[string]uint64{"p": 0}, traffic: map[string]uint64{"p": 0}}
	c := newNodeSnapshotCollector(env.sources())
	c.tick()
	for i := 1; i <= 5; i++ {
		env.now = env.now.Add(time.Second)
		env.billable = map[string]uint64{"p": uint64(i) * 100}
		env.traffic = map[string]uint64{"p": uint64(i) * 250}
		c.tick()
	}
	snap := c.Get()
	if snap.Rate.HistorySeq != 5 || len(snap.Rate.HistoryBps) != 5 {
		t.Fatalf("history_seq = %d with %d samples, want 5 and 5", snap.Rate.HistorySeq, len(snap.Rate.HistoryBps))
	}
	// The billable and total samplers tick together, so one index serves both.
	if len(snap.Traffic.TotalHistoryBps) != 5 {
		t.Fatalf("total history has %d samples, want 5 to match the shared index", len(snap.Traffic.TotalHistoryBps))
	}
}

func TestSnapshotPacketRates(t *testing.T) {
	old := &fakeSnapshotEnv{now: snapT0}
	if newNodeSnapshotCollector(old.sources()).Get().Traffic.Packets != nil {
		t.Fatal("old source has packets")
	}
	var state map[string]directionLanes
	env := &fakeSnapshotEnv{now: snapT0, dirSource: func() map[string]directionLanes { return state }}
	src := env.sources()
	src.packetCounters = true
	c := newNodeSnapshotCollector(src)
	state = map[string]directionLanes{"p": {packetRx: 10, packetTx: 20}}
	c.tick()
	env.now = env.now.Add(time.Second)
	state = map[string]directionLanes{"p": {packetRx: 13, packetTx: 27}}
	c.tick()
	env.now = env.now.Add(time.Second)
	state = map[string]directionLanes{"p": {packetRx: 1, packetTx: 30}}
	c.tick()
	got := c.Get().Traffic.Packets
	if got == nil || !reflect.DeepEqual(got.BillableRx.HistoryPps, []int64{3, 0}) || !reflect.DeepEqual(got.BillableTx.HistoryPps, []int64{7, 3}) {
		t.Fatalf("packet rates: %+v", got)
	}
}

func TestFamilySplit(t *testing.T) {
	const index = 992711
	connect.RegisterProxy(index, "family-test", "family-test")
	bw := connect.RegisterProxyBandwidth(index)
	t.Cleanup(func() { connect.UnregisterProxy(index) })

	s := newDirectionSampler()
	_, _, initial := readProxyBandwidth()
	s.sample(initial, snapT0)

	partial := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		bw.WithTrafficUpdate(func() {
			bw.TotalRx.Add(100)
			close(partial)
			<-release
			bw.TotalRxV6.Add(100)
		})
	}()
	<-partial

	// The probe sits past the lane read, so a signal means the counters were
	// copied while the credit was parked, not that the reader goroutine has only
	// started. A reader that waits for the record's lock signals after the
	// release and copies a whole credit.
	read := make(chan struct{})
	result := make(chan map[string]directionLanes, 1)
	go func() {
		_, _, directions := readProxyBandwidth()
		close(read)
		result <- directions
	}()
	select {
	case <-read:
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-finished
	observed := <-result
	s.sample(observed, snapT0.Add(time.Second))
	// A complete IPv6-only sample moves the IPv6 lane by the whole write and
	// leaves the IPv4 lane, derived as the base minus it, at zero. A sample that
	// missed the write or the proxy would leave both lanes at zero.
	split := s.familySplit(dirTotalRxV4, dirTotalRxV6)
	if got := split.V4.HistoryBps; len(got) != 1 || got[0] != 0 {
		t.Fatalf("pure IPv6 write produced IPv4 history %v, want [0]", got)
	}
	if got := split.V6.HistoryBps; len(got) != 1 || got[0] != 100 {
		t.Fatalf("pure IPv6 write produced IPv6 history %v, want [100]", got)
	}
}

func TestFamilySplitReconcilesSameProxyCatchUp(t *testing.T) {
	s := newDirectionSampler()
	s.sample(map[string]directionLanes{"p": {}}, snapT0)
	s.sample(map[string]directionLanes{"p": {totalRxV6: 100}}, snapT0.Add(time.Second))
	s.sample(map[string]directionLanes{"p": {totalRx: 100, totalRxV6: 100}}, snapT0.Add(2*time.Second))

	got := s.familySplit(dirTotalRxV4, dirTotalRxV6).V4.HistoryBps
	if len(got) != 2 || got[0] != 0 || got[1] != 0 {
		t.Fatalf("derived V4 history = %v, want [0 0]", got)
	}
}

func TestFamilySplitReconcilesBytesAcrossUnequalIntervals(t *testing.T) {
	s := newDirectionSampler()
	s.sample(map[string]directionLanes{"p": {}}, snapT0)
	s.sample(map[string]directionLanes{"p": {totalRxV6: 100}}, snapT0.Add(time.Second))
	s.sample(map[string]directionLanes{"p": {totalRx: 100, totalRxV6: 100}}, snapT0.Add(3*time.Second))
	s.sample(map[string]directionLanes{"p": {totalRx: 150, totalRxV6: 100}}, snapT0.Add(4*time.Second))

	got := s.familySplit(dirTotalRxV4, dirTotalRxV6).V4.HistoryBps
	if len(got) != 3 || got[0] != 0 || got[1] != 0 || got[2] != 50 {
		t.Fatalf("derived V4 history = %v, want [0 0 50]", got)
	}
}

func TestFamilySplitDoesNotChargeDebtToAnotherProxy(t *testing.T) {
	s := newDirectionSampler()
	s.sample(map[string]directionLanes{"p": {}, "q": {}}, snapT0)
	s.sample(map[string]directionLanes{"p": {totalRxV6: 100}, "q": {}}, snapT0.Add(time.Second))
	// p leaves before its base catches up; q's own IPv4 bytes must not pay p's debt.
	s.sample(map[string]directionLanes{"q": {totalRx: 100}}, snapT0.Add(2*time.Second))

	got := s.familySplit(dirTotalRxV4, dirTotalRxV6).V4.HistoryBps
	if len(got) != 2 || got[0] != 0 || got[1] != 100 {
		t.Fatalf("derived V4 history = %v, want [0 100]", got)
	}
}

func TestFamilySplitClearsDebtAfterCounterReset(t *testing.T) {
	s := newDirectionSampler()
	s.sample(map[string]directionLanes{"p": {totalRx: 100, totalRxV6: 100}}, snapT0)
	s.sample(map[string]directionLanes{"p": {totalRx: 100, totalRxV6: 200}}, snapT0.Add(time.Second))
	// The proxy respawns with zeroed counters; its old debt must not follow.
	s.sample(map[string]directionLanes{"p": {}}, snapT0.Add(2*time.Second))
	s.sample(map[string]directionLanes{"p": {totalRx: 100}}, snapT0.Add(3*time.Second))

	got := s.familySplit(dirTotalRxV4, dirTotalRxV6).V4.HistoryBps
	if len(got) != 3 || got[0] != 0 || got[1] != 0 || got[2] != 100 {
		t.Fatalf("derived V4 history = %v, want [0 0 100]", got)
	}
}

func TestFamilySplitKeepsReconciledSampleAfterRingRollover(t *testing.T) {
	s := newDirectionSampler()
	s.sample(map[string]directionLanes{"p": {}}, snapT0)
	s.sample(map[string]directionLanes{"p": {totalRxV6: 100}}, snapT0.Add(time.Second))
	s.sample(map[string]directionLanes{"p": {totalRx: 100, totalRxV6: 100}}, snapT0.Add(2*time.Second))
	now := snapT0.Add(2 * time.Second)
	for i := 0; i < snapshotRingSize; i++ {
		now = now.Add(time.Second)
		s.sample(map[string]directionLanes{"p": {totalRx: 100, totalRxV6: 100}}, now)
	}

	got := s.familySplit(dirTotalRxV4, dirTotalRxV6).V4.HistoryBps
	if len(got) != snapshotRingSize {
		t.Fatalf("history length = %d, want %d", len(got), snapshotRingSize)
	}
	// The catch-up sample was the second recorded sample and has been evicted
	// with the deficit, but no later sample may turn that debt into IPv4.
	for i, v := range got {
		if v != 0 {
			t.Fatalf("history[%d] = %d, want 0", i, v)
		}
	}
}

func TestSnapshotLifetimeTotalIsOptional(t *testing.T) {
	env := &fakeSnapshotEnv{now: snapT0.Add(time.Hour), proxies: SnapshotProxies{Up: 1}}
	src := env.sources()
	src.lifetimeMoved = func() (uint64, bool) { return 456, true }
	c := newNodeSnapshotCollector(src)
	got := c.Get().Traffic.LifetimeTotalBytes
	if got == nil || *got != 456 {
		t.Fatalf("lifetime total = %v, want 456", got)
	}
}

// The traffic start date rides with the lifetime totals and is omitted when
// the store is not running or has no exact start to show.
func TestSnapshotLifetimeTrafficSinceIsOptional(t *testing.T) {
	start := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		source func() (time.Time, bool)
		want   *time.Time
	}{
		{name: "not reported", source: nil},
		{name: "no exact start", source: func() (time.Time, bool) { return time.Time{}, false }},
		{name: "zero time", source: func() (time.Time, bool) { return time.Time{}, true }},
		{name: "reported", source: func() (time.Time, bool) { return start, true }, want: &start},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := &fakeSnapshotEnv{now: snapT0.Add(time.Hour), proxies: SnapshotProxies{Up: 1}}
			src := env.sources()
			src.lifetimeTrafficSince = c.source
			snap := newNodeSnapshotCollector(src).Get()
			got := snap.Traffic.LifetimeTrafficSince
			if c.want == nil {
				if got != nil {
					t.Fatalf("traffic since = %v, want absent", got)
				}
			} else if got == nil || !got.Equal(*c.want) {
				t.Fatalf("traffic since = %v, want %v", got, *c.want)
			}
			// The wire field is additive and omit-empty, so a reader that does
			// not know it sees the same document as before.
			body, err := json.Marshal(snap)
			if err != nil {
				t.Fatal(err)
			}
			if has := strings.Contains(string(body), "lifetime_traffic_since"); has != (c.want != nil) {
				t.Fatalf("wire field present = %v, want %v: %s", has, c.want != nil, body)
			}
		})
	}
}

// A delayed hotswap catch-up raises a live proxy's persisted cumulative
// counters after the snapshot sampler has already taken its baseline. Those
// inherited bytes belong to the retiring parent, so session totals, rates and
// directional lanes must exclude them just as TakeProxyBandwidthDeltas does.
func TestSnapshotSessionIgnoresHotswapCatchUp(t *testing.T) {
	connect.ResetProxyHealthForTesting()
	connect.ResetMetricsPersistForTesting()
	t.Cleanup(func() {
		connect.ResetProxyHealthForTesting()
		connect.ResetMetricsPersistForTesting()
	})

	countersPath := filepath.Join(t.TempDir(), "metrics_counters.json")
	key := "10.9.9.9:1080"
	writeCounters := func(billableRx, billableTx, totalRx, totalTx uint64) {
		t.Helper()
		blob := fmt.Sprintf(
			`{"version":1,"saved_at":%q,"proxies":{%q:{"total_rx":%d,"total_tx":%d,"billable_rx":%d,"billable_tx":%d,"last_seen_unix":%d}}}`,
			time.Now().UTC().Format(time.RFC3339), key, totalRx, totalTx, billableRx, billableTx, time.Now().Unix(),
		)
		if err := os.WriteFile(countersPath, []byte(blob), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeCounters(600, 400, 2000, 1000)
	if err := connect.RestoreMetricsCounters(countersPath); err != nil {
		t.Fatal(err)
	}
	connect.RegisterProxy(77001, key, key)
	bw := connect.RegisterProxyBandwidth(77001)
	defer connect.UnregisterProxy(77001)
	if bw.BillableRx.Load() != 600 || bw.TotalRx.Load() != 2000 {
		t.Fatalf("seeded counters = billable_rx %d total_rx %d, want 600 / 2000", bw.BillableRx.Load(), bw.TotalRx.Load())
	}

	env := &fakeSnapshotEnv{now: snapT0, proxies: SnapshotProxies{Up: 1}}
	share := newBandwidthShare(func() time.Time { return env.now }, 500*time.Millisecond, func() proxyBandwidthRead {
		b, tot, d := readProxyBandwidth()
		return proxyBandwidthRead{billable: b, total: tot, directions: d}
	})
	src := env.sources()
	src.billable = func() map[string]uint64 {
		b, _, _ := share.get()
		return b
	}
	src.traffic = func() map[string]uint64 {
		_, tot, _ := share.get()
		return tot
	}
	src.directions = func() map[string]directionLanes {
		_, _, d := share.get()
		return d
	}
	c := newNodeSnapshotCollector(src)

	// Tick 1: baseline.
	c.tick()

	// Genuine traffic handled by this process.
	bw.BillableRx.Add(150)
	bw.BillableTx.Add(50)
	bw.TotalRx.Add(500)
	bw.TotalTx.Add(300)
	env.now = env.now.Add(time.Second)
	c.tick()

	// Retiring parent flushes its final drain window and the successor catches up.
	writeCounters(5600, 2400, 22000, 11000)
	if err := connect.CatchUpMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	// Catch-up adds the parent's foreign delta (5000 / 20000) on top of this
	// process's seeded + local counts (750 / 2500) instead of maxing them.
	if bw.BillableRx.Load() != 5750 || bw.TotalRx.Load() != 22500 {
		t.Fatalf("catch-up did not add foreign delta to raw counters: billable_rx=%d total_rx=%d, want 5750 / 22500", bw.BillableRx.Load(), bw.TotalRx.Load())
	}
	env.now = env.now.Add(time.Second)
	c.tick()

	// Genuine traffic after catch-up must continue to count normally.
	bw.BillableRx.Add(25)
	bw.TotalTx.Add(75)
	env.now = env.now.Add(time.Second)
	c.tick()

	snap := c.Get()
	tr := snap.Traffic
	if tr.BillableBytes != 225 || tr.TotalBytes != 875 {
		t.Fatalf("session totals after catch-up = %d billable / %d total, want 225 / 875", tr.BillableBytes, tr.TotalBytes)
	}
	wantTotalHistory := []int64{800, 0, 75}
	if !reflect.DeepEqual(tr.TotalHistoryBps, wantTotalHistory) {
		t.Fatalf("total history = %v, want %v", tr.TotalHistoryBps, wantTotalHistory)
	}
	wantBillableRx := []int64{150, 0, 25}
	wantTotalTx := []int64{300, 0, 75}
	if !reflect.DeepEqual(tr.Directions.BillableRx.HistoryBps, wantBillableRx) ||
		!reflect.DeepEqual(tr.Directions.TotalTx.HistoryBps, wantTotalTx) {
		t.Fatalf("direction history billable_rx=%v total_tx=%v, want %v / %v",
			tr.Directions.BillableRx.HistoryBps, tr.Directions.TotalTx.HistoryBps, wantBillableRx, wantTotalTx)
	}
	gotBillable, gotMoved := connect.TakeProxyBandwidthDeltas()
	if gotBillable != tr.BillableBytes || gotMoved != tr.TotalBytes {
		t.Fatalf("lifetime deltas = %d / %d, session = %d / %d", gotBillable, gotMoved, tr.BillableBytes, tr.TotalBytes)
	}
}

func TestSnapshotLifetimeMovedSince(t *testing.T) {
	start := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	for _, approx := range []bool{false, true} {
		env := &fakeSnapshotEnv{now: snapT0.Add(time.Hour), proxies: SnapshotProxies{Up: 1}}
		src := env.sources()
		src.lifetimeMovedSince = func() (time.Time, bool) { return start, approx }
		snap := newNodeSnapshotCollector(src).Get()
		if snap.Traffic.LifetimeMovedSince == nil || !snap.Traffic.LifetimeMovedSince.Equal(start) || snap.Traffic.LifetimeMovedSinceApprox != approx {
			t.Fatalf("moved start = %v approx=%v", snap.Traffic.LifetimeMovedSince, snap.Traffic.LifetimeMovedSinceApprox)
		}
		body, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), `"lifetime_moved_since"`) || strings.Contains(string(body), `"lifetime_moved_since_approx"`) != approx {
			t.Fatalf("wire fields: %s", body)
		}
	}
}

func TestSessionReportIncludesFirstSampleWithoutSeedingRates(t *testing.T) {
	env := &fakeSnapshotEnv{now: snapT0, billable: map[string]uint64{"proxy": 400}, traffic: map[string]uint64{"proxy": 1600}}
	src := env.sources()
	src.sessionUsage = func() (connect.ProxyUsageCounters, connect.ProxyUsageCounters) {
		return connect.ProxyUsageCounters{BillableRx: 3, TotalTx: 7}, connect.ProxyUsageCounters{BillableRx: 1, TotalTx: 2}
	}
	c := newNodeSnapshotCollector(src)
	c.tick()
	tr := c.Get().Traffic
	if tr.BillableBytes != 3 || tr.TotalBytes != 7 || tr.TotalNowBps != 0 || tr.DirectSession == nil || *tr.DirectSession != (SessionBytes{Billable: 1, Total: 2}) {
		t.Fatalf("%+v", tr)
	}
}
