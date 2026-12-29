package urnettools

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/internal/tui"
	"github.com/urnetwork/connect/internal/tui/tcellui"
)

func pressKey(m *topModel, r rune) {
	m.handle(tcellui.Event{Kind: tcellui.EventRune, Rune: r})
}

// --- steady axis ---------------------------------------------------------

func TestTopScaleRisesAtOnceWithHeadroom(t *testing.T) {
	var s topScale
	now := topBase
	const mib = 1 << 20
	got := s.update(40*mib, now, true, topScaleHold)
	if want := tui.NiceCeil(40*mib*topScaleHeadroom, true); got != want || got <= 40*mib {
		t.Fatalf("axis = %v, want %v (above the peak)", got, want)
	}
	// A burst a little above the last one fits under the headroom: the axis, and
	// so every column drawn against it, does not move.
	if again := s.update(45*mib, now.Add(time.Second), true, topScaleHold); again != got {
		t.Fatalf("axis moved %v -> %v for a small burst", got, again)
	}
	// A real jump raises it immediately.
	if up := s.update(200*mib, now.Add(2*time.Second), true, topScaleHold); up <= got {
		t.Fatalf("axis did not rise for a big burst: %v", up)
	}
}

func TestTopScaleFallsOnlyAfterTheHold(t *testing.T) {
	var s topScale
	now := topBase
	const mib = 1 << 20
	high := s.update(100*mib, now, true, topScaleHold)

	// The burst scrolls off and the peak drops to a tenth. The axis holds.
	for d := time.Second; d < topScaleHold; d += time.Second {
		if got := s.update(10*mib, now.Add(d), true, topScaleHold); got != high {
			t.Fatalf("axis fell to %v after %v; it must hold %v for %v", got, d, high, topScaleHold)
		}
	}
	// The hold is timed from the first low reading (at +1s).
	got := s.update(10*mib, now.Add(time.Second+topScaleHold), true, topScaleHold)
	if got >= high {
		t.Fatalf("axis still %v after the hold", got)
	}
	if got < 10*mib {
		t.Fatalf("axis %v fell below the peak", got)
	}
}

func TestTopScaleHoldRestartsWhenThePeakComesBack(t *testing.T) {
	var s topScale
	now := topBase
	const mib = 1 << 20
	high := s.update(100*mib, now, true, topScaleHold)
	s.update(10*mib, now.Add(time.Second), true, topScaleHold)    // low spell begins
	s.update(90*mib, now.Add(20*time.Second), true, topScaleHold) // peak returns: spell over
	// 25s of low after that is not yet a hold of 30s from the return.
	if got := s.update(10*mib, now.Add(21*time.Second), true, topScaleHold); got != high {
		t.Fatalf("axis = %v", got)
	}
	if got := s.update(10*mib, now.Add(45*time.Second), true, topScaleHold); got != high {
		t.Fatalf("axis fell at %v, only 24s into the new low spell", got)
	}
}

func TestTopScaleIgnoresModestDips(t *testing.T) {
	var s topScale
	now := topBase
	const mib = 1 << 20
	high := s.update(100*mib, now, true, topScaleHold)
	// 80% of the peak is not "well under": never lowered, however long.
	for d := time.Duration(0); d < 5*time.Minute; d += 10 * time.Second {
		if got := s.update(80*mib, now.Add(d), true, topScaleHold); got != high {
			t.Fatalf("axis moved to %v on a modest dip", got)
		}
	}
}

func TestTopScaleZeroPeak(t *testing.T) {
	var s topScale
	if got := s.update(0, topBase, true, topScaleHold); got != 0 {
		t.Fatalf("no traffic must give no axis, got %v", got)
	}
}

func TestTopScaleShortHoldAndRecovery(t *testing.T) {
	var s topScale
	now := topBase
	hold := topGraphWindows[0]
	high := s.update(200, now, false, hold)
	lowAt := now.Add(time.Second)
	for _, at := range []time.Time{lowAt, lowAt.Add(hold - time.Nanosecond)} {
		if got := s.update(2, at, false, hold); got != high {
			t.Fatalf("axis changed during the hold: got %v, want %v", got, high)
		}
	}
	at := lowAt.Add(hold)
	want := tui.NiceCeil(2*topScaleHeadroom, false)
	if got := s.update(2, at, false, hold); got != want {
		t.Fatalf("axis after the hold: got %v, want %v", got, want)
	}
	at = at.Add(time.Second)
	s.update(0, at, false, hold)
	if got := s.update(0, at.Add(hold), false, hold); got != 0 {
		t.Fatalf("idle axis after the hold: got %v, want zero", got)
	}
}

// --- live recent rate ------------------------------------------------------

func TestTopLiveRecentUsesTheNewestSpan(t *testing.T) {
	var l topLive
	const step = 100 * time.Millisecond
	// 10 MB/s for a second, then 50 MB/s.
	var at int64
	var bytes uint64
	for i := 0; i < 10; i++ {
		at += int64(step)
		bytes += 1_000_000
		l.add(at, bytes, bytes)
	}
	for i := 0; i < 4; i++ {
		at += int64(step)
		bytes += 5_000_000
		l.add(at, bytes, bytes)
	}
	b, _, ok := l.recent(250 * time.Millisecond)
	if !ok || math.Abs(b-50e6) > 1 {
		t.Fatalf("recent = %v %v, want 50 MB/s from the newest 300ms", b, ok)
	}
	// The whole-window rate still averages the old and new traffic.
	if w, _, _ := l.rates(); w >= 50e6 || w <= 10e6 {
		t.Fatalf("window rate %v should sit between the two", w)
	}
}

func TestTopLiveRecentNeedsASpan(t *testing.T) {
	var l topLive
	if _, _, ok := l.recent(time.Second); ok {
		t.Fatal("no samples must not give a rate")
	}
	l.add(int64(time.Second), 100, 100)
	if _, _, ok := l.recent(time.Second); ok {
		t.Fatal("one sample must not give a rate")
	}
}

// --- the graph window ------------------------------------------------------

// feed applies n traffic readings 100ms apart at the given byte rate.
func feedTraffic(t *testing.T, m *topModel, clock *fakeClock, n int, bytesPerStep uint64, start *int64, bytes *uint64) {
	t.Helper()
	for i := 0; i < n; i++ {
		clock.Advance(100 * time.Millisecond)
		gen, _, ok := m.wantTraffic(clock.Now())
		if !ok {
			t.Fatal("traffic not requested")
		}
		*start += int64(100 * time.Millisecond)
		*bytes += bytesPerStep
		m.applyTraffic(gen, &LiveTraffic{AtUnixNano: *start, BillableBytes: *bytes, TotalBytes: *bytes * 2}, nil)
	}
}

func TestTopGraphWindowReadsTheLiveCounters(t *testing.T) {
	m, clock := liveModel(t, 100*time.Millisecond)
	var at int64 = 1_000_000_000_000
	var bytes uint64
	feedTraffic(t, m, clock, 60, 1_000_000, &at, &bytes) // six seconds at 10 MB/s
	// The ring starts from the provider's own history, so the short levels are
	// already full while the longest one is still filling.
	sr := m.series()
	if !sr.window || !sr.full || topGraphWindowNames[sr.level] != "1m" {
		t.Fatalf("window %v level %q full %v", sr.window, topGraphWindowNames[sr.level], sr.full)
	}
	if sr.anchor != at {
		t.Fatalf("the series ends at %d, want the newest reading %d", sr.anchor, at)
	}
	m.winLevel = len(topGraphWindows) - 1
	if sr = m.series(); sr.full || sr.covered < 9*time.Minute {
		t.Fatalf("the longest level claims to be full at %v", sr.covered)
	}
	m.winLevel = topGraphWindowDefault
	if n := len(m.winRing.at); n <= len(m.winRing.at)-1 || n == 0 {
		t.Fatal("the ring holds no readings")
	}
	if last := sr.billable[len(sr.billable)-1]; math.Abs(last-1e7) > 1e5 {
		t.Fatalf("newest reading = %v, want about 10 MB/s", last)
	}
}

func TestTopGraphWindowKeepsItsHistoryAcrossARateChange(t *testing.T) {
	m, clock := liveModel(t, 100*time.Millisecond)
	var at int64 = 1_000_000_000_000
	var bytes uint64
	feedTraffic(t, m, clock, 20, 1_000_000, &at, &bytes)
	before := len(m.winRing.at)
	pressKey(m, '+')
	if len(m.winRing.at) != before {
		t.Fatal("changing the poll period must preserve the readings")
	}
	// A lost provider keeps the readings, so the gap is drawn as a gap rather
	// than the graph restarting flat.
	m.lost(clock.Now(), errors.New("gone"))
	if len(m.winRing.at) != before {
		t.Fatal("losing the provider threw away the window")
	}
	// A reading on a stalled provider clock adds nothing.
	gen, _, _ := m.wantTraffic(clock.Now().Add(time.Second))
	m.applyTraffic(gen, &LiveTraffic{AtUnixNano: at, BillableBytes: bytes + 5, TotalBytes: bytes + 5}, nil)
	if got := len(m.winRing.at); got != before {
		t.Fatalf("a reading on a stalled clock added %d readings", got-before)
	}
}

func TestTopGraphWindowIsPerProvider(t *testing.T) {
	m, clock := liveModel(t, 100*time.Millisecond)
	var at int64 = 1_000_000_000_000
	var bytes uint64
	feedTraffic(t, m, clock, 20, 1_000_000, &at, &bytes)
	showOnSim(t, m, 120, 40) // feeds the axis
	m.providers = topProviders(2)
	m.selectProvider(1)
	if len(m.winRing.at) != 0 || m.winScaleB[topGraphWindowDefault].top != 0 {
		t.Fatal("the window and its axis belong to one provider")
	}
}

func TestTopGraphWindowStaysOnTheProvidersHistoryWithoutTraffic(t *testing.T) {
	m, clock := liveModel(t, 100*time.Millisecond)
	gen, _, _ := m.wantTraffic(clock.Now())
	m.applyTraffic(gen, nil, errTrafficUnsupported)
	if sr := m.series(); sr.window {
		t.Fatal("without the traffic counters the graphs stay on the provider's own history")
	}
}

// --- runtime internals -----------------------------------------------------

func fakeInternals(sec int64, goroutines, cycles, alloc uint64) *NodeInternals {
	const mib = 1 << 20
	return &NodeInternals{
		AtUnixNano: sec * int64(time.Second), Goroutines: goroutines,
		HeapObjectsBytes: 1800 * mib, HeapStacksBytes: 196 * mib, HeapGoalBytes: 2100 * mib, GOGC: 100,
		GCCycles: cycles, AllocBytes: alloc,
		IntervalSeconds: 1, GCPauseP99Ms: 1.2, SchedLatP99Ms: 0.4, GCCPUFraction: 0.031,
	}
}

func TestTopInternalsPollCadence(t *testing.T) {
	m, clock := liveModel(t, 100*time.Millisecond)
	gen, _, ok := m.wantInternals(clock.Now())
	if !ok {
		t.Fatal("first read not requested")
	}
	if _, _, ok := m.wantInternals(clock.Now()); ok {
		t.Fatal("a read is in flight: no second one")
	}
	m.applyInternals(gen, fakeInternals(1, 100, 1, 1), nil)
	clock.Advance(50 * time.Millisecond)
	if _, _, ok := m.wantInternals(clock.Now()); ok {
		t.Fatal("asked again before the interval passed")
	}
	// At the poll rate, not at the snapshot's once a second: at 100ms the runtime
	// figures move ten times a second.
	for i := 0; i < 10; i++ {
		clock.Advance(100 * time.Millisecond)
		g, _, ok := m.wantInternals(clock.Now())
		if !ok {
			t.Fatalf("read %d not requested at a 100ms interval", i)
		}
		m.applyInternals(g, fakeInternals(int64(2+i), 100, 1, 1), nil)
	}

	// A slower setting slows the reads with it.
	m2, clock2 := liveModel(t, 2*time.Second)
	g, _, _ := m2.wantInternals(clock2.Now())
	m2.applyInternals(g, fakeInternals(1, 100, 1, 1), nil)
	clock2.Advance(time.Second)
	if _, _, ok := m2.wantInternals(clock2.Now()); ok {
		t.Fatal("a 2s interval must not read every second")
	}
	clock2.Advance(1100 * time.Millisecond)
	if _, _, ok := m2.wantInternals(clock2.Now()); !ok {
		t.Fatal("not read after the 2s interval")
	}
}

func TestTopInternalsNotAskedWhileDisconnected(t *testing.T) {
	m, clock := liveModel(t, time.Second)
	m.lost(clock.Now(), errors.New("gone"))
	if _, _, ok := m.wantInternals(clock.Now().Add(time.Hour)); ok {
		t.Fatal("no runtime read against a provider that is not answering")
	}
}

func TestTopLostClearsInternalsReadingButKeepsState(t *testing.T) {
	clock := &fakeClock{t: topBase}
	m := internalsModel(t, clock)
	gen, _, _ := m.wantGroups(clock.Now())
	m.applyGroups(gen, &GoroutineGroups{Total: 1168, Groups: []GoroutineGroup{
		{"github.com/urnetwork/connect.(*Client).run", 640},
	}}, nil)
	m.rt.showing = true
	okBefore, gOKBefore, busyBefore, gBusyBefore := m.rt.ok, m.rt.gOK, m.rt.busy, m.rt.gBusy
	if !m.hasInternals() {
		t.Fatal("reading not applied before the outage")
	}
	m.lost(clock.Now(), errors.New("gone"))
	if m.hasInternals() {
		t.Fatal("a reading from before the outage must not keep the panel up")
	}
	if m.rt.recent != nil || m.rt.cur != nil || m.rt.gor != nil || m.rt.groups != nil {
		t.Fatalf("data fields must clear, got cur=%v recent=%v gor=%v groups=%v", m.rt.cur, m.rt.recent, m.rt.gor, m.rt.groups)
	}
	if !m.rt.showing {
		t.Fatal("the user's view choice must survive a disconnect")
	}
	if m.rt.ok != okBefore || m.rt.gOK != gOKBefore {
		t.Fatal("a disconnect must not change whether the provider knows the commands")
	}
	if m.rt.busy != busyBefore || m.rt.gBusy != gBusyBefore {
		t.Fatal("a disconnect must not clear the in-flight fetch guards")
	}
}

func TestTopLostKeepsProviderUnsupportedFlag(t *testing.T) {
	m, clock := liveModel(t, time.Second)
	gen, _, _ := m.wantInternals(clock.Now())
	m.applyInternals(gen, nil, errRuntimeViewUnsupported)
	if m.rt.ok {
		t.Fatal("precondition: provider refused the runtime commands")
	}
	m.lost(clock.Now(), errors.New("gone"))
	if m.rt.ok {
		t.Fatal("a disconnect must not re-enable a provider that cannot answer")
	}
	clock.Advance(time.Hour)
	if _, _, ok := m.wantInternals(clock.Now()); ok {
		t.Fatal("must not re-ask a provider that refused the command")
	}
}

func TestTopInternalsUnsupportedProviderDropsThePanel(t *testing.T) {
	m, clock := liveModel(t, time.Second)
	gen, _, _ := m.wantInternals(clock.Now())
	m.applyInternals(gen, fakeInternals(1, 100, 1, 1), nil)
	if !m.hasInternals() {
		t.Fatal("reading not applied")
	}
	pressKey(m, 'g')
	clock.Advance(2 * time.Second)
	gen, _, _ = m.wantInternals(clock.Now())
	m.applyInternals(gen, nil, errRuntimeViewUnsupported)
	if m.hasInternals() || m.rt.showing {
		t.Fatal("a provider that does not know the commands must lose the panel and the list")
	}
	clock.Advance(time.Hour)
	if _, _, ok := m.wantInternals(clock.Now()); ok {
		t.Fatal("never ask again once the provider said unknown command")
	}
	pressKey(m, 'g')
	if m.rt.showing {
		t.Fatal("g must do nothing where the provider cannot answer")
	}
}

func TestTopInternalsTransientErrorClearsTheLastReading(t *testing.T) {
	m, clock := liveModel(t, time.Second)
	gen, _, _ := m.wantInternals(clock.Now())
	m.applyInternals(gen, fakeInternals(1, 100, 1, 1), nil)
	clock.Advance(2 * time.Second)
	gen, _, _ = m.wantInternals(clock.Now())
	m.applyInternals(gen, nil, errors.New("timeout"))
	if m.hasInternals() || m.rt.busy {
		t.Fatal("one missed read must not retain the stale reading or wedge the poll")
	}
}

func TestTopInternalsStaleGenerationIgnored(t *testing.T) {
	m, clock := liveModel(t, time.Second)
	m.providers = topProviders(2)
	gen, _, _ := m.wantInternals(clock.Now())
	m.selectProvider(1)
	m.applyInternals(gen, fakeInternals(1, 100, 1, 1), nil)
	if m.rt.cur != nil {
		t.Fatal("a reading for the previous provider was applied")
	}
}

func TestTopInternalsHistoryIsBounded(t *testing.T) {
	m, _ := liveModel(t, time.Second)
	for i := 0; i < topRuntimeHistory+50; i++ {
		m.applyInternals(m.gen, fakeInternals(int64(i), uint64(1000+i), 1, 1), nil)
	}
	if n := len(m.rt.gor); n != topRuntimeHistory {
		t.Fatalf("goroutine trend holds %d readings, want %d", n, topRuntimeHistory)
	}
	if last := m.rt.gor[len(m.rt.gor)-1]; last != float64(1000+topRuntimeHistory+49) {
		t.Fatalf("newest reading = %v", last)
	}
}

func TestTopInternalsRatesFromCounters(t *testing.T) {
	m, _ := liveModel(t, time.Second)
	const mib = 1 << 20
	m.applyInternals(m.gen, fakeInternals(10, 100, 5, 100*mib), nil)
	if _, ok := m.rt.internalsRate(func(n *NodeInternals) uint64 { return n.AllocBytes }); ok {
		t.Fatal("one reading has no rate")
	}
	m.applyInternals(m.gen, fakeInternals(12, 100, 9, 700*mib), nil)
	alloc, ok := m.rt.internalsRate(func(n *NodeInternals) uint64 { return n.AllocBytes })
	if !ok || alloc != 300*mib {
		t.Fatalf("alloc rate = %v %v, want 300 MiB/s", alloc, ok)
	}
	gc, _ := m.rt.internalsRate(func(n *NodeInternals) uint64 { return n.GCCycles })
	if gc != 2 {
		t.Fatalf("gc rate = %v/s, want 2", gc)
	}
	// A counter that went backwards (the provider restarted between reads) is
	// no rate, not a wrapped-around huge one.
	m.applyInternals(m.gen, fakeInternals(13, 100, 1, 1), nil)
	if _, ok := m.rt.internalsRate(func(n *NodeInternals) uint64 { return n.AllocBytes }); ok {
		t.Fatal("a backwards counter must give no rate")
	}
}

// --- goroutine list --------------------------------------------------------

func TestTopGroupsOnlyFetchedWhileShownAndRateLimited(t *testing.T) {
	m, clock := liveModel(t, 100*time.Millisecond)
	m.applyInternals(m.gen, fakeInternals(1, 100, 1, 1), nil)
	if _, _, ok := m.wantGroups(clock.Now()); ok {
		t.Fatal("the profile must not be taken while the list is hidden")
	}
	pressKey(m, 'g')
	gen, _, ok := m.wantGroups(clock.Now())
	if !ok {
		t.Fatal("list shown: fetch it at once")
	}
	if _, _, ok := m.wantGroups(clock.Now()); ok {
		t.Fatal("one in flight")
	}
	m.applyGroups(gen, &GoroutineGroups{Total: 10, Groups: []GoroutineGroup{{"a.b", 10}}}, nil)
	clock.Advance(topGroupsEvery - time.Second)
	if _, _, ok := m.wantGroups(clock.Now()); ok {
		t.Fatal("re-asked inside the period")
	}
	clock.Advance(2 * time.Second)
	if _, _, ok := m.wantGroups(clock.Now()); !ok {
		t.Fatal("not re-asked after the period")
	}
	pressKey(m, 'g') // hide
	clock.Advance(time.Minute)
	m.rt.gBusy = false
	if _, _, ok := m.wantGroups(clock.Now()); ok {
		t.Fatal("hidden again: stop taking the profile")
	}
}

func TestTopGroupsSurviveProviderSwitchChoiceButNotData(t *testing.T) {
	m, _ := liveModel(t, time.Second)
	m.providers = topProviders(2)
	m.applyInternals(m.gen, fakeInternals(1, 100, 1, 1), nil)
	pressKey(m, 'g')
	m.applyGroups(m.gen, &GoroutineGroups{Total: 1, Groups: []GoroutineGroup{{"x.y", 1}}}, nil)
	m.selectProvider(1)
	if !m.rt.showing {
		t.Fatal("the view choice is the user's and stays")
	}
	if m.rt.groups != nil || m.rt.cur != nil {
		t.Fatal("the other provider's goroutines must not stay on screen")
	}
}

func TestTopInternalsPreWindowP99ShowsPlaceholder(t *testing.T) {
	// A reading that has not yet completed a full quantile window reports
	// IntervalSeconds 0 and 0.0 p99 figures, which would misread as a real
	// zero. The p99 cells must show a placeholder until a window completes.
	m, _ := liveModel(t, time.Second)
	in := fakeInternals(100, 1150, 40, 1000<<20)
	in.IntervalSeconds = 0 // the first window has not completed
	in.GCPauseP99Ms = 0
	in.SchedLatP99Ms = 0
	m.applyInternals(0, in, nil)
	got, _ := showOnSim(t, m, 120, 40)
	if !strings.Contains(got, "p99 --") {
		t.Fatalf("pre-window internals must show a placeholder, got:\n%s", panelText(got))
	}
	if strings.Contains(got, "p99 0.0ms") {
		t.Fatalf("pre-window p99 must not read as a real zero:\n%s", panelText(got))
	}
}

// panelText returns the internals panel slice of a full screen render, for a
// readable failure message.
func panelText(screen string) string {
	lines := strings.Split(screen, "\n")
	from, to := 0, len(lines)
	for i, ln := range lines {
		if strings.Contains(ln, "+ Internals") {
			from = i
		}
		if from > 0 && strings.Contains(ln, "+ Proxies") {
			to = i
			break
		}
	}
	if from >= to {
		return screen
	}
	return strings.Join(lines[from:to], "\n")
}

func TestShortFunc(t *testing.T) {
	cases := map[string]string{
		"github.com/urnetwork/connect.(*Client).run": "Client.run",
		"net/http.(*persistConn).readLoop":           "http.persistConn.readLoop",
		"main.main":                                  "main.main",
		"runtime.gopark":                             "runtime.gopark",
	}
	for in, want := range cases {
		if got := shortFunc(in); got != want {
			t.Errorf("shortFunc(%q) = %q, want %q", in, got, want)
		}
	}
}

// --- screens ---------------------------------------------------------------

func internalsModel(t *testing.T, clock *fakeClock) *topModel {
	m := newTestModel(tui.DefaultTheme(), topProviders(1), clock)
	m.apply(0, topFlowing(t), nil)
	const mib = 1 << 20
	m.applyInternals(0, fakeInternals(100, 1150, 40, 1000*mib), nil)
	m.applyInternals(0, fakeInternals(101, 1168, 41, 1312*mib), nil)
	for i := 0; i < 30; i++ { // a rising trend for the sparkline
		m.rt.gor = append(m.rt.gor, float64(1000+i*6))
	}
	return m
}

func TestTopInternalsGoldenScreens(t *testing.T) {
	clock := &fakeClock{t: topBase}
	cases := []struct {
		name string
		w, h int
		set  func(m *topModel)
	}{
		{"top_internals_120x40", 120, 40, func(m *topModel) {}},
		{"top_goroutines_120x40", 120, 40, func(m *topModel) {
			m.withInternals = true // a drawn frame found room for the panel
			pressKey(m, 'g')
			m.applyGroups(0, &GoroutineGroups{Total: 1168, Groups: []GoroutineGroup{
				{"github.com/urnetwork/connect.(*Client).run", 640},
				{"github.com/urnetwork/connect.(*Transfer).loop", 290},
				{"github.com/urnetwork/connect.(*ProxyConn).read", 140},
				{"net/http.(*persistConn).readLoop", 98},
			}}, nil)
		}},
		{"top_goroutines_collecting_120x40", 120, 40, func(m *topModel) { m.withInternals = true; pressKey(m, 'g') }},
		// H3 up beside H1 and carrying a fifth of the outbound payload: the
		// panel gains the transport rows.
		{"top_transport_120x40", 120, 40, func(m *topModel) {
			m.rt.cur.Transport = &NodeTransportStats{
				H1FramesTx: 8000, H1FramesRx: 7500, H1BytesTx: 45 << 20, H1BytesRx: 40 << 20,
				H3FramesTx: 2000, H3FramesRx: 1900, H3BytesTx: 12 << 20, H3BytesRx: 11 << 20,
				H3Attempts: 3, H3Connects: 2, H3ConnectFailures: 1, H3Drops: 1, H3Up: 1,
				H3TxSharePercent: 20,
			}
		}},
		// H3 attempted, nothing up, nothing sent: the share reads as a
		// placeholder rather than as 0%.
		{"top_transport_down_120x40", 120, 40, func(m *topModel) {
			m.rt.cur.Transport = &NodeTransportStats{
				H1FramesTx: 8000, H1FramesRx: 7500, H1BytesTx: 45 << 20, H1BytesRx: 40 << 20,
				H3Attempts: 2, H3ConnectFailures: 2, H3TxSharePercent: -1,
			}
		}},
		// Too short for the third panel: Resources keeps the column, as before.
		{"top_internals_short_100x30", 100, 30, func(m *topModel) {}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clock.t = topBase
			m := internalsModel(t, clock)
			c.set(m)
			got, _ := showOnSim(t, m, c.w, c.h)
			assertGolden(t, c.name, got)
			for i, line := range strings.Split(strings.TrimRight(got, "\n"), "\n") {
				if w := tui.StringWidth(line); w > c.w {
					t.Fatalf("row %d is %d cells in a %d wide screen", i, w, c.w)
				}
			}
		})
	}
}

// The panel keeps its runtime figures when the box cannot hold the transport
// split too: the split must never be the reason the whole panel disappears.
func TestTopInternalsDegradesWithoutTheTransportRows(t *testing.T) {
	clock := &fakeClock{t: topBase}
	withTransport := func(h int) string {
		t.Helper()
		clock.t = topBase
		m := internalsModel(t, clock)
		m.rt.cur.Transport = &NodeTransportStats{
			H1FramesTx: 8000, H1FramesRx: 7500, H1BytesTx: 45 << 20, H1BytesRx: 40 << 20,
			H3FramesTx: 2000, H3FramesRx: 1900, H3BytesTx: 12 << 20, H3BytesRx: 11 << 20,
			H3Attempts: 3, H3Connects: 2, H3ConnectFailures: 1, H3Drops: 1, H3Up: 1,
			H3TxSharePercent: 20,
		}
		txt, _ := showOnSim(t, m, 120, h)
		return txt
	}
	tall := withTransport(40)
	if !strings.Contains(tall, "h3      up 1") || !strings.Contains(tall, "h3/all") {
		t.Fatalf("a tall box must draw the transport rows:\n%s", tall)
	}
	// 34 rows leaves the panel exactly topInternalsRows after the strip, Now
	// and Resources.
	short := withTransport(34)
	if !strings.Contains(short, "Internals") || !strings.Contains(short, "gor") {
		t.Fatalf("the panel and its runtime figures must survive a box too short for the split:\n%s", short)
	}
	if strings.Contains(short, "h3/all") {
		t.Fatalf("the transport rows were drawn into a box that cannot hold them:\n%s", short)
	}
}

func TestTopBytePairScalesToTheFigure(t *testing.T) {
	const maxValueCells = 20 // kvAt writes into width-col, the panel is 30 wide with col 8
	cases := []struct {
		one, all uint64
		want     string
	}{
		{12 << 20, 57 << 20, "12.0/57.0 MiB"},
		{1 << 19, 3 << 20, "0.5/3.0 MiB"},
		{0, 0, "0.0/0.0 B"},
		{50 << 30, 250 << 30, "50.0/250.0 GiB"},
		{1 << 40, 2 << 40, "1.0/2.0 TiB"},
		{1 << 39, (1 << 40) - 1, "512.0/1024.0 GiB"},
	}
	for _, c := range cases {
		got := topBytePair(c.one, c.all)
		if got != c.want {
			t.Errorf("topBytePair(%d, %d) = %q, want %q", c.one, c.all, got, c.want)
		}
		if len(got) > maxValueCells {
			t.Errorf("topBytePair(%d, %d) = %q is %d cells, wider than the %d the panel has", c.one, c.all, got, len(got), maxValueCells)
		}
	}
}

func TestTopGraphWindowGoldenScreen(t *testing.T) {
	m, clock := liveModel(t, 100*time.Millisecond)
	var at int64 = 1_000_000_000_000
	var bytes uint64
	// A ramp with a burst, so the window graph has a shape.
	for i := 0; i < 150; i++ {
		step := uint64(2_000_000 + i*20_000)
		if i > 90 && i < 110 {
			step *= 4
		}
		feedTraffic(t, m, clock, 1, step, &at, &bytes)
	}
	// Three steps from the default one minute reach the quarter hour.
	pressKey(m, 'w')
	pressKey(m, 'w')
	pressKey(m, 'w')
	got, _ := showOnSim(t, m, 120, 40)
	assertGolden(t, "top_graph_window_120x40", got)
}

// The Internals panel is one more section on the screen; it must not make the
// screen disagree with itself when the terminal changes shape.
func TestTopInternalsNeverOverflowsAnySize(t *testing.T) {
	clock := &fakeClock{t: topBase}
	for _, w := range []int{72, 80, 100, 140} {
		for h := 20; h <= 50; h += 3 {
			t.Run(fmt.Sprintf("%dx%d", w, h), func(t *testing.T) {
				m := internalsModel(t, clock)
				pressKey(m, 'g')
				m.applyGroups(0, &GoroutineGroups{Total: 50, Groups: []GoroutineGroup{
					{"github.com/urnetwork/connect.(*AVeryLongTypeNameIndeedForAGoroutineOwner).someLongMethodName", 50},
				}}, nil)
				got, _ := showOnSim(t, m, w, h)
				lines := strings.Split(strings.TrimRight(got, "\n"), "\n")
				if len(lines) > h {
					t.Fatalf("%d rows on a %d tall screen", len(lines), h)
				}
				for i, line := range lines {
					if lw := tui.StringWidth(line); lw > w {
						t.Fatalf("row %d is %d cells wide on a %d wide screen", i, lw, w)
					}
				}
			})
		}
	}
}

// At a 100ms poll the goroutine trend keeps each accepted reading.
func TestTopInternalsTrendFollowsFastPollRate(t *testing.T) {
	m, _ := liveModel(t, 100*time.Millisecond)
	for i := 0; i < 100; i++ { // ten seconds of 100ms readings
		m.applyInternals(m.gen, &NodeInternals{AtUnixNano: int64(i) * int64(100*time.Millisecond), Goroutines: uint64(1000 + i)}, nil)
	}
	if n := len(m.rt.gor); n != 100 {
		t.Fatalf("ten seconds of readings gave %d trend points, want 100", n)
	}
}

// Rates are over about a second, so a counter that ticks a few times a second
// reads steady instead of flickering between zero and a spike.
func TestTopInternalsRatesAreOverASecondNotBetweenAdjacentReadings(t *testing.T) {
	m, _ := liveModel(t, 100*time.Millisecond)
	const mib = 1 << 20
	var cycles uint64
	for i := 0; i < 30; i++ {
		if i%5 == 4 {
			cycles++ // a GC cycle every 500ms: 2 per second
		}
		m.applyInternals(m.gen, &NodeInternals{
			AtUnixNano: int64(i) * int64(100*time.Millisecond), GCCycles: cycles, AllocBytes: uint64(i) * mib,
		}, nil)
		if i < 12 { // under a second of readings the rate uses the span it has
			continue
		}
		gc, ok := m.rt.internalsRate(func(n *NodeInternals) uint64 { return n.GCCycles })
		if !ok || gc < 1.5 || gc > 2.5 {
			t.Fatalf("reading %d: gc rate %v %v, want steady ~2/s, not a flicker", i, gc, ok)
		}
		alloc, _ := m.rt.internalsRate(func(n *NodeInternals) uint64 { return n.AllocBytes })
		if alloc < 9*mib || alloc > 11*mib {
			t.Fatalf("reading %d: alloc rate %v, want ~10 MiB/s", i, alloc)
		}
	}
	if len(m.rt.recent) > 25 {
		t.Fatalf("holding %d readings; the rate window needs about a second's worth", len(m.rt.recent))
	}
}
