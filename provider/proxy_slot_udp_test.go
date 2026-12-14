package main

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// testProxySlotUdpSettings is a slot's pacing with no jitter and short waits, so
// a test never sleeps on the production schedule.
func testProxySlotUdpSettings() *proxySlotUdpSettings {
	return &proxySlotUdpSettings{
		ReprobeTimeout:                10 * time.Millisecond,
		ReprobeMaxTimeout:             40 * time.Millisecond,
		NotSupportedReprobeTimeout:    10 * time.Millisecond,
		NotSupportedReprobeMaxTimeout: 40 * time.Millisecond,
		FirstProbeJitter:              0,
		OptimisticFlowCap:             proxySlotUdpOptimisticFlowCap,
		OptimisticSetupTimeout:        proxySlotUdpOptimisticSetupTimeout,
		RecheckTimeout:                proxySlotUdpRecheckTimeout,
		StableTimeout:                 proxySlotUdpStableTimeout,
	}
}

// udpTestTimer is one wait the run loop asked for. The test fires it by hand, so
// the loop advances only when the test says so.
type udpTestTimer struct {
	d       time.Duration
	fire    chan time.Time
	release chan struct{}
}

// udpTestClock is a slot run loop's clock, driven by the test: every wait parks
// until the test fires it, and the test reads what the loop asked for. No test
// sleeps on a real timer, and a re-probe or a backoff step happens only when the
// test lets it.
type udpTestClock struct {
	mu       sync.Mutex
	now      time.Time
	timers   chan *udpTestTimer
	stop     chan struct{}
	stopOnce sync.Once
}

func newUdpTestClock(t *testing.T) *udpTestClock {
	t.Helper()
	clock := &udpTestClock{
		now:    time.Date(2026, time.December, 9, 0, 0, 0, 0, time.UTC),
		timers: make(chan *udpTestTimer, 64),
		stop:   make(chan struct{}),
	}
	t.Cleanup(clock.close)
	return clock
}

// close releases every wait still parked, so a slot that ends leaves no
// goroutine behind.
func (self *udpTestClock) close() {
	self.stopOnce.Do(func() { close(self.stop) })
}

// After is the run loop's timer. It hands the timer to the test and waits for
// the test to fire it.
func (self *udpTestClock) After(d time.Duration) <-chan time.Time {
	timer := &udpTestTimer{d: d, fire: make(chan time.Time, 1), release: make(chan struct{})}
	select {
	case self.timers <- timer:
	case <-self.stop:
		return timer.fire
	}
	go func() {
		select {
		case <-timer.release:
		case <-self.stop:
			return
		}
		self.mu.Lock()
		self.now = self.now.Add(timer.d)
		now := self.now
		self.mu.Unlock()
		timer.fire <- now
	}()
	return timer.fire
}

// Now is the injected clock the run loop reads.
func (self *udpTestClock) Now() time.Time {
	self.mu.Lock()
	defer self.mu.Unlock()
	return self.now
}

// advance moves the injected clock without firing a wait, for a stretch the run
// loop measures but does not sleep through.
func (self *udpTestClock) advance(d time.Duration) {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.now = self.now.Add(d)
}

// nextWait is the next wait the run loop registered.
func (self *udpTestClock) nextWait(t *testing.T) *udpTestTimer {
	t.Helper()
	select {
	case timer := <-self.timers:
		return timer
	case <-time.After(5 * time.Second):
		t.Fatalf("the run loop registered no wait")
		return nil
	}
}

// nextWaitOf is the next wait of duration want. A wait the loop left behind,
// because an association failure interrupted it, is skipped: the loop is not
// selecting on it any more, and firing it would wake nothing.
func (self *udpTestClock) nextWaitOf(t *testing.T, want time.Duration) *udpTestTimer {
	t.Helper()
	for i := 0; i < 16; i += 1 {
		if timer := self.nextWait(t); timer.d == want {
			return timer
		}
	}
	t.Fatalf("the run loop registered no wait of %s", want)
	return nil
}

// fire lets one wait end, so the loop runs on.
func (self *udpTestClock) fire(timer *udpTestTimer) {
	close(timer.release)
}

// clockSlotUdpSettings wires a test clock into a slot's pacing: the waits fire
// only when the test does, and the jitter is the identity so a wait is exactly
// the ladder's value.
func clockSlotUdpSettings(clock *udpTestClock, settings *proxySlotUdpSettings) *proxySlotUdpSettings {
	settings.After = clock.After
	settings.Now = clock.Now
	settings.Jitter = func(d time.Duration) time.Duration { return d }
	return settings
}

// testSlotUdp is a slot udp manager for a test, with its verdict settled before
// it is returned: the check starts at slot start, so the helper waits for the
// optimistic window to end.
func testSlotUdp(t *testing.T, proxySettings *connect.ProxySettings, store *proxyUDPCheckStore) *proxySlotUdp {
	t.Helper()
	slotUdp := newTestSlotUdp(t, proxySettings, store)
	if slotUdp != nil {
		waitSlotUdpChecked(t, slotUdp)
	}
	return slotUdp
}

// newTestSlotUdp is a slot udp manager whose first check has not answered yet.
func newTestSlotUdp(t *testing.T, proxySettings *connect.ProxySettings, store *proxyUDPCheckStore) *proxySlotUdp {
	t.Helper()
	return newTestSlotUdpWithSettings(t, proxySettings, store, testProxySlotUdpSettings(), nil)
}

// newTestSlotUdpWithSettings is a slot udp manager with its own pacing and its
// own report sink.
func newTestSlotUdpWithSettings(
	t *testing.T,
	proxySettings *connect.ProxySettings,
	store *proxyUDPCheckStore,
	settings *proxySlotUdpSettings,
	report func(proxySlotUdpMode, error, time.Duration),
) *proxySlotUdp {
	t.Helper()
	if proxySettings == nil {
		return nil
	}
	slotUdp := newProxySlotUdp(context.Background(), proxySettings, settings, store, report)
	t.Cleanup(slotUdp.close)
	return slotUdp
}

// waitSlotUdpChecked waits for the slot's first check to end.
func waitSlotUdpChecked(t *testing.T, slotUdp *proxySlotUdp) (proxySlotUdpMode, proxyUDPStatus) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mode, verdict := slotUdp.currentMode()
		if mode != proxySlotUdpOptimistic {
			return mode, verdict
		}
		if time.Now().After(deadline) {
			t.Fatalf("the slot's udp check never finished")
		}
		time.Sleep(time.Millisecond)
	}
}

// slotUdpReport is one change of what a slot carries, as the operator sees it.
type slotUdpReport struct {
	mode  proxySlotUdpMode
	cause error
	retry time.Duration
}

// recordingReport collects a slot's reports, so a test asserts on them without
// a log capture.
func recordingReport() (func(proxySlotUdpMode, error, time.Duration), <-chan slotUdpReport) {
	reports := make(chan slotUdpReport, 64)
	return func(mode proxySlotUdpMode, cause error, retry time.Duration) {
		reports <- slotUdpReport{mode: mode, cause: cause, retry: retry}
	}, reports
}

// nextReport is the next report the slot made.
func nextSlotUdpReport(t *testing.T, reports <-chan slotUdpReport) slotUdpReport {
	t.Helper()
	select {
	case report := <-reports:
		return report
	case <-time.After(5 * time.Second):
		t.Fatalf("the slot made no report")
		return slotUdpReport{}
	}
}

// Each failed check takes one ladder step, and the wait between probes is the
// value the operator was told. Two steps per failure would log 10 s and wait
// 20 s, which the ladder test alone cannot see: it never measures a gap.
func TestProxySlotUdpProbeGapsMatchTheLoggedRetry(t *testing.T) {
	clock := newUdpTestClock(t)
	settings := clockSlotUdpSettings(clock, &proxySlotUdpSettings{
		ReprobeTimeout:                10 * time.Second,
		ReprobeMaxTimeout:             30 * time.Minute,
		NotSupportedReprobeTimeout:    30 * time.Minute,
		NotSupportedReprobeMaxTimeout: 3 * time.Hour,
		FirstProbeJitter:              0,
		OptimisticFlowCap:             proxySlotUdpOptimisticFlowCap,
		OptimisticSetupTimeout:        proxySlotUdpOptimisticSetupTimeout,
	})

	var checks atomic.Int64
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		// ten transient failures, then a proxy that refuses the command
		if checks.Add(1) <= 10 {
			return proxyUDPResult{Status: proxyUDPNoRelay, Err: errors.New("the relay did not answer")}
		}
		return proxyUDPResult{Status: proxyUDPNoRelay, Err: &socks5ReplyError{Reply: 0x07}}
	})
	report, reports := recordingReport()
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:1"}
	slotUdp := newTestSlotUdpWithSettings(t, proxySettings, store, settings, report)

	wantGaps := []time.Duration{
		10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second,
		160 * time.Second, 320 * time.Second, 640 * time.Second, 1280 * time.Second,
		30 * time.Minute, 30 * time.Minute,
		30 * time.Minute, time.Hour, 2 * time.Hour, 3 * time.Hour,
	}
	for i, want := range wantGaps {
		// the failure is reported before the loop waits
		report := nextSlotUdpReport(t, reports)
		if report.mode != proxySlotUdpTcpOnly {
			t.Fatalf("failure %d reported %s, want tcp-only", i, report.mode)
		}
		timer := clock.nextWait(t)
		if timer.d != want {
			t.Fatalf("failure %d waited %s, want %s", i, timer.d, want)
		}
		if report.retry != timer.d {
			t.Fatalf("failure %d logged retry %s but waited %s", i, report.retry, timer.d)
		}
		clock.fire(timer)
	}
	if mode, _ := slotUdp.currentMode(); mode != proxySlotUdpTcpOnly {
		t.Fatalf("mode = %s, want tcp-only", mode)
	}
}

// A proxy that reaps an association and passes the re-check must not retry at
// the short step forever: the ladder only restarts after a stable stretch of
// carrying udp.
func TestProxySlotUdpLadderSurvivesAReapedAssociation(t *testing.T) {
	clock := newUdpTestClock(t)
	settings := clockSlotUdpSettings(clock, &proxySlotUdpSettings{
		ReprobeTimeout:                10 * time.Second,
		ReprobeMaxTimeout:             30 * time.Minute,
		NotSupportedReprobeTimeout:    30 * time.Minute,
		NotSupportedReprobeMaxTimeout: 3 * time.Hour,
		FirstProbeJitter:              0,
		OptimisticFlowCap:             proxySlotUdpOptimisticFlowCap,
		OptimisticSetupTimeout:        proxySlotUdpOptimisticSetupTimeout,
		RecheckTimeout:                proxySlotUdpRecheckTimeout,
		StableTimeout:                 proxySlotUdpStableTimeout,
	})
	// the proxy always carries udp when asked, and reaps its associations
	// between the checks
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		return proxyUDPResult{Status: proxyUDPOK}
	})
	sink, reports := recordingReport()
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:1"}
	slotUdp := newTestSlotUdpWithSettings(t, proxySettings, store, settings, sink)

	if reported := nextSlotUdpReport(t, reports); reported.mode != proxySlotUdpEnabled {
		t.Fatalf("reported %s, want udp", reported.mode)
	}
	// each reaped association opens the circuit, the re-check passes, and the
	// next failure must take the next step of the ladder, not the first again
	for i, want := range []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second} {
		slotUdp.endpointFailed(nil, errors.New("the proxy reaped the association"))
		reported := nextSlotUdpReport(t, reports)
		if reported.mode != proxySlotUdpTcpOnly {
			t.Fatalf("reap %d reported %s, want tcp-only", i, reported.mode)
		}
		if reported.retry != want {
			t.Fatalf("reap %d retries in %s, want %s", i, reported.retry, want)
		}
		timer := clock.nextWaitOf(t, want)
		clock.fire(timer)
		if reported := nextSlotUdpReport(t, reports); reported.mode != proxySlotUdpEnabled {
			t.Fatalf("the re-check after reap %d reported %s, want udp", i, reported.mode)
		}
	}

	// after a stable stretch of carrying udp the ladder starts over
	// The enabled report is emitted before carry starts; wait for its timer so
	// the fake clock cannot advance before carry records its start time.
	clock.nextWaitOf(t, proxySlotUdpRecheckTimeout)
	clock.advance(proxySlotUdpStableTimeout)
	slotUdp.endpointFailed(nil, errors.New("the proxy reaped the association once more"))
	reported := nextSlotUdpReport(t, reports)
	if reported.retry != 10*time.Second {
		t.Fatalf("after a stable stretch the next failure retries in %s, want 10s", reported.retry)
	}
}

// A slot that carried udp until its periodic check came due has had a stable
// stretch, so the old ladder is over: a probe that fails at that check retries
// at the short step.
func TestProxySlotUdpPeriodicCheckEndsTheLadderAfterAStableStretch(t *testing.T) {
	clock := newUdpTestClock(t)
	settings := clockSlotUdpSettings(clock, &proxySlotUdpSettings{
		ReprobeTimeout:                10 * time.Second,
		ReprobeMaxTimeout:             30 * time.Minute,
		NotSupportedReprobeTimeout:    30 * time.Minute,
		NotSupportedReprobeMaxTimeout: 3 * time.Hour,
		FirstProbeJitter:              0,
		OptimisticFlowCap:             proxySlotUdpOptimisticFlowCap,
		OptimisticSetupTimeout:        proxySlotUdpOptimisticSetupTimeout,
		RecheckTimeout:                proxySlotUdpRecheckTimeout,
		StableTimeout:                 proxySlotUdpStableTimeout,
	})
	var failing atomic.Bool
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		if failing.Load() {
			return proxyUDPResult{Status: proxyUDPNoRelay, Err: errors.New("the relay stopped answering")}
		}
		return proxyUDPResult{Status: proxyUDPOK}
	})
	sink, reports := recordingReport()
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:1"}
	slotUdp := newTestSlotUdpWithSettings(t, proxySettings, store, settings, sink)

	if reported := nextSlotUdpReport(t, reports); reported.mode != proxySlotUdpEnabled {
		t.Fatalf("reported %s, want udp", reported.mode)
	}
	// two quick reaps advance the ladder to the 40 second step
	for i, want := range []time.Duration{10 * time.Second, 20 * time.Second} {
		slotUdp.endpointFailed(nil, errors.New("the proxy reaped the association"))
		if reported := nextSlotUdpReport(t, reports); reported.retry != want {
			t.Fatalf("reap %d retries in %s, want %s", i, reported.retry, want)
		}
		clock.fire(clock.nextWaitOf(t, want))
		if reported := nextSlotUdpReport(t, reports); reported.mode != proxySlotUdpEnabled {
			t.Fatalf("the re-check after reap %d reported %s, want udp", i, reported.mode)
		}
	}
	// the slot carries udp until the periodic check, then the relay is dead
	timer := clock.nextWaitOf(t, proxySlotUdpRecheckTimeout)
	failing.Store(true)
	clock.advance(proxySlotUdpRecheckTimeout)
	clock.fire(timer)
	reported := nextSlotUdpReport(t, reports)
	if reported.mode != proxySlotUdpTcpOnly || reported.retry != 10*time.Second {
		t.Fatalf("the failed periodic check reported %s retry %s, want tcp-only at the short step", reported.mode, reported.retry)
	}
}

// A slot that carries udp checks its proxy again when the passing verdict would
// go stale, so a relay that quietly stops relaying is demoted without a restart.
func TestProxySlotUdpRechecksWhileCarrying(t *testing.T) {
	clock := newUdpTestClock(t)
	var checks atomic.Int64
	store := newProxyUDPCheckStore(func(context.Context, *connect.ProxySettings) proxyUDPResult {
		// the first check passes, then the relay goes silent while the proxy's
		// control connections stay up
		if checks.Add(1) == 1 {
			return proxyUDPResult{Status: proxyUDPOK}
		}
		return proxyUDPResult{Status: proxyUDPNoRelay, Err: errors.New("the relay stopped answering")}
	})
	sink, reports := recordingReport()
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:1"}
	slotUdp := newTestSlotUdpWithSettings(t, proxySettings, store, clockSlotUdpSettings(clock, testProxySlotUdpSettings()), sink)

	if reported := nextSlotUdpReport(t, reports); reported.mode != proxySlotUdpEnabled {
		t.Fatalf("reported %s, want udp", reported.mode)
	}
	// carrying udp: the next check is the store's window away
	timer := clock.nextWait(t)
	if timer.d != proxySlotUdpRecheckTimeout {
		t.Fatalf("re-check waits %s, want %s", timer.d, proxySlotUdpRecheckTimeout)
	}
	clock.fire(timer)

	reported := nextSlotUdpReport(t, reports)
	if reported.mode != proxySlotUdpTcpOnly {
		t.Fatalf("reported %s after the relay went silent, want tcp-only", reported.mode)
	}
	if checks.Load() != 2 {
		t.Fatalf("checks = %d, want the first and the re-check", checks.Load())
	}
	if mode, _ := slotUdp.currentMode(); mode != proxySlotUdpTcpOnly {
		t.Fatalf("mode = %s, want tcp-only", mode)
	}
}

// A failure that lands while the slot is optimistic is answered by the check
// that passes right after it: the slot carries udp, says so, and the stale
// failure must not be reported as a fresh opening or spend a ladder step.
func TestProxySlotUdpPassAfterAnOptimisticFailureIsNotReportedTcpOnly(t *testing.T) {
	clock := newUdpTestClock(t)
	release := make(chan struct{})
	checkStore := newProxyUDPCheckStore(func(ctx context.Context, _ *connect.ProxySettings) proxyUDPResult {
		select {
		case <-release:
		case <-ctx.Done():
			return proxyUDPResult{Status: proxyUDPUnknown, Err: ctx.Err()}
		}
		return proxyUDPResult{Status: proxyUDPOK}
	})
	server := startFakeSocks5(t, "", "", false)
	echo, _ := startEchoUdp(t)
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: server.address()}
	sink, reports := recordingReport()
	slotUdp := newTestSlotUdpWithSettings(t, proxySettings, checkStore, clockSlotUdpSettings(clock, testProxySlotUdpSettings()), sink)
	udpSettings := proxiedUdpSettingsWithSlotUdp(t, proxySettings, slotUdp)

	// optimistic: the flow is carried and its association is up
	conn, err := udpSettings.DialContext(context.Background(), "udp", echo.LocalAddr().String())
	if err != nil {
		t.Fatalf("an optimistic flow was refused: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	// the association fails while the first check is still in flight
	slotUdp.endpointFailed(nil, errors.New("the proxy dropped the association"))
	if mode, _ := slotUdp.currentMode(); mode != proxySlotUdpTcpOnly {
		t.Fatalf("mode = %s after an association failure, want tcp-only", mode)
	}

	// the check passes: the slot carries udp again, and that is the whole of it
	close(release)
	reported := nextSlotUdpReport(t, reports)
	if reported.mode != proxySlotUdpEnabled {
		t.Fatalf("reported %s (%v), want udp", reported.mode, reported.cause)
	}
	select {
	case stale := <-reports:
		t.Fatalf("a failure from the optimistic window was reported after the pass: %s (%v)", stale.mode, stale.cause)
	case <-time.After(250 * time.Millisecond):
	}
	if mode, _ := slotUdp.currentMode(); mode != proxySlotUdpEnabled {
		t.Fatalf("mode = %s, want udp", mode)
	}

	// and no ladder step was spent on it: the next real failure takes the first
	slotUdp.endpointFailed(nil, errors.New("the proxy dropped the association again"))
	reported = nextSlotUdpReport(t, reports)
	if reported.mode != proxySlotUdpTcpOnly {
		t.Fatalf("reported %s, want tcp-only", reported.mode)
	}
	if reported.retry != 10*time.Millisecond {
		t.Fatalf("the next failure waits %s, want the first ladder step 10ms", reported.retry)
	}
}

// An endpoint closed while its association is still being set up must not keep
// that association: nothing would ever close it again, so it would hold the
// proxy's control connection, its socket and its watcher until the proxy
// dropped them.
func TestProxySlotUdpSetupCloseDoesNotLeakTheAssociation(t *testing.T) {
	server := startFakeSocks5(t, "", "", false)
	server.stallAssociate = make(chan struct{})
	proxySettings := &connect.ProxySettings{Network: "tcp", Address: server.address()}
	endpoint := newSlotUdpEndpoint(context.Background(), proxySettings, 5*time.Second, nil, nil)

	writeErr := make(chan error, 1)
	go func() {
		_, err := endpoint.WriteTo([]byte("ping"), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9})
		writeErr <- err
	}()
	// the association is in flight: the proxy has not answered ASSOCIATE yet
	select {
	case <-server.associateStalled:
	case <-time.After(5 * time.Second):
		t.Fatalf("the setup never reached the proxy")
	}
	if err := endpoint.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	close(server.stallAssociate)

	if err := <-writeErr; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("write after close = %v, want net.ErrClosed", err)
	}
	// the association the setup opened must be gone: its control connection is
	// closed, so the proxy sees it end
	select {
	case <-server.associationEnded:
	case <-time.After(5 * time.Second):
		t.Fatalf("the proxy still holds the association after the endpoint closed")
	}
	if associations := server.associations.Load(); associations != 0 {
		t.Fatalf("open associations = %d, want 0", associations)
	}
}

// The backoff schedule is pure: transient failures wait 10 s doubling to
// 30 minutes, a refusal that names the command waits 30 minutes doubling to
// three hours, and both ladders reset when the slot carries udp again.
func TestProxySlotUdpBackoffSchedule(t *testing.T) {
	previous := proxySlotUdpJitter
	proxySlotUdpJitter = func(d time.Duration) time.Duration { return d }
	t.Cleanup(func() { proxySlotUdpJitter = previous })

	settings := defaultProxySlotUdpSettings()
	backoff := newProxySlotUdpBackoff(settings)

	var transient []time.Duration
	for i := 0; i < 10; i += 1 {
		transient = append(transient, backoff.next(false))
	}
	wantTransient := []time.Duration{
		10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second,
		160 * time.Second, 320 * time.Second, 640 * time.Second, 1280 * time.Second,
		30 * time.Minute, 30 * time.Minute,
	}
	for i := range wantTransient {
		if transient[i] != wantTransient[i] {
			t.Fatalf("transient step %d = %s, want %s", i, transient[i], wantTransient[i])
		}
	}

	var notSupported []time.Duration
	for i := 0; i < 5; i += 1 {
		notSupported = append(notSupported, backoff.next(true))
	}
	wantNotSupported := []time.Duration{
		30 * time.Minute, time.Hour, 2 * time.Hour, 3 * time.Hour, 3 * time.Hour,
	}
	for i := range wantNotSupported {
		if notSupported[i] != wantNotSupported[i] {
			t.Fatalf("not-supported step %d = %s, want %s", i, notSupported[i], wantNotSupported[i])
		}
	}

	backoff.reset()
	if got := backoff.next(false); got != 10*time.Second {
		t.Fatalf("after a reset the transient wait = %s, want 10s", got)
	}
	if got := backoff.next(true); got != 30*time.Minute {
		t.Fatalf("after a reset the not-supported wait = %s, want 30m", got)
	}
}

// The jitter keeps a wait within a tenth of its value.
func TestProxySlotUdpJitterIsBounded(t *testing.T) {
	for i := 0; i < 200; i += 1 {
		base := 30 * time.Minute
		got := proxySlotUdpJitter(base)
		if got < base-base/10 || base+base/10 < got {
			t.Fatalf("jitter(%s) = %s, want within a tenth", base, got)
		}
	}
	if got := proxySlotUdpJitter(0); got != 0 {
		t.Fatalf("jitter(0) = %s, want 0", got)
	}
}
