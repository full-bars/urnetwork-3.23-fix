package connect

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
)

func identityJitter(d time.Duration) time.Duration { return d }

func newTestFlapGuard(stableAfter time.Duration, base time.Duration) *flapGuard {
	g := newFlapGuard(stableAfter, base, 0, false)
	g.jitter = identityJitter
	return g
}

// The governor keeps its counts as a 60-second sliding window, so a
// before/after diff of connectGov.snapshot() measures "what this test added
// minus what earlier tests recorded up to a minute ago and then aged out". In
// a wider -run set that subtraction shows up and can even go negative, which
// is what made TestRunH1_FeedsTheGovernor flaky. A test that diffs the window
// clears it first, so the diff is exactly what the test recorded. The ring is
// written by packet loops under the same mutex, so the clear is race-clean.
func resetGovernorWindow(t *testing.T) {
	t.Helper()
	connectGov.mu.Lock()
	defer connectGov.mu.Unlock()
	for i := range connectGov.ring {
		connectGov.ring[i] = govBucket{}
	}
}

func TestFlapGuard_StableSessionNeedsNoExtraWait(t *testing.T) {
	g := newTestFlapGuard(60*time.Second, 5*time.Second)
	if got := g.sessionEnded(2 * time.Hour); got != 0 {
		t.Fatalf("a session that lived 2h must reconnect without extra wait, got %s", got)
	}
}

func TestFlapGuard_YoungSessionsEscalate(t *testing.T) {
	g := newTestFlapGuard(60*time.Second, 5*time.Second)
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, w := range want {
		if got := g.sessionEnded(3 * time.Second); got != w {
			t.Fatalf("young session %d: wait %s, want %s", i, got, w)
		}
	}
}

func TestFlapGuard_StableSessionClearsStreak(t *testing.T) {
	g := newTestFlapGuard(60*time.Second, 5*time.Second)
	g.sessionEnded(time.Second)
	g.sessionEnded(time.Second)
	if got := g.sessionEnded(61 * time.Second); got != 0 {
		t.Fatalf("stable session must not wait, got %s", got)
	}
	if got := g.sessionEnded(time.Second); got != 5*time.Second {
		t.Fatalf("after a stable session the streak starts over at the base, got %s", got)
	}
}

func TestFlapGuard_SessionJustUnderThresholdCounts(t *testing.T) {
	g := newTestFlapGuard(60*time.Second, 5*time.Second)
	if got := g.sessionEnded(60*time.Second - time.Nanosecond); got == 0 {
		t.Fatal("a session shorter than the stable threshold is a flap")
	}
	if got := g.sessionEnded(60 * time.Second); got != 0 {
		t.Fatalf("a session exactly at the threshold is stable, got %s", got)
	}
}

func TestFlapGuard_UnsetBaseFallsBackToOneSecond(t *testing.T) {
	g := newTestFlapGuard(60*time.Second, 0)
	if got := g.sessionEnded(time.Second); got != time.Second {
		t.Fatalf("unset base must not make a tight loop, got %s", got)
	}
}

func TestFlapGuard_NegativeStableAfterDisables(t *testing.T) {
	g := newTestFlapGuard(-1, 5*time.Second)
	for i := 0; i < 5; i++ {
		if got := g.sessionEnded(time.Millisecond); got != 0 {
			t.Fatalf("disabled guard must never wait, got %s", got)
		}
	}
}

func TestFlapGuard_JitterStaysWithinBand(t *testing.T) {
	g := newFlapGuard(60*time.Second, 10*time.Second, 0, false)
	for i := 0; i < 200; i++ {
		g2 := newFlapGuard(60*time.Second, 10*time.Second, 0, false)
		got := g2.sessionEnded(time.Second)
		if got < 8*time.Second || got > 12*time.Second {
			t.Fatalf("first wait %s outside the +-20%% band around 10s", got)
		}
	}
	_ = g
}

func TestFlapGuard_CountsEngagedBackoffs(t *testing.T) {
	before := TransportFlapBackoffs()
	g := newTestFlapGuard(60*time.Second, time.Second)
	g.sessionEnded(time.Hour)
	g.sessionEnded(time.Second)
	g.sessionEnded(time.Second)
	if got := TransportFlapBackoffs() - before; got != 2 {
		t.Fatalf("expected 2 engaged backoffs counted, got %d", got)
	}
}

// flapServer upgrades every websocket and holds it for hold before closing, so
// a client sees a connect that succeeds and then dies.
func flapServer(hold time.Duration, accepts *atomic.Int64, stamps *flapStamps) *httptest.Server {
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accepts.Add(1)
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		stamps.add(time.Now())
		if 0 < hold {
			time.Sleep(hold)
		}
		ws.Close()
	}))
}

type flapStamps struct {
	mu sync.Mutex
	at []time.Time
}

func (s *flapStamps) add(t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.at = append(s.at, t)
}

func (s *flapStamps) snapshot() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Time(nil), s.at...)
}

func newFlapTestTransport(t *testing.T, ctx context.Context, serverUrl string, settings *PlatformTransportSettings) *PlatformTransport {
	t.Helper()
	// the default strategy spaces every connect 100-1000ms apart, which would
	// mask the loop's own behavior; these tests are about the loop, not that pacing
	strategySettings := DefaultClientStrategySettings()
	strategySettings.MinNextConnectDelay = 0
	strategySettings.MaxNextConnectDelay = 0
	// a failed dial otherwise holds its attempt open for the full 15s request
	// timeout; a local server answers in microseconds
	strategySettings.RequestTimeout = 500 * time.Millisecond
	strategy := NewClientStrategy(ctx, strategySettings)
	routeManager := NewRouteManager(ctx, "test-flap")
	auth := &ClientAuth{
		ByJwt:         "jwt",
		InstanceId:    NewId(),
		AppVersion:    "1.0.0",
		ProvideIntent: true,
	}
	return NewPlatformTransportWithTargetMode(ctx, strategy, routeManager, "ws"+strings.TrimPrefix(serverUrl, "http"), auth, TransportModeH1, settings)
}

// The incident shape: the backend accepts the websocket and the session dies
// seconds later. Before the guard each death reconnected as fast as the
// ReconnectTimeout jitter allowed, forever.
func TestRunH1_FlappingSessionBacksOff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var accepts atomic.Int64
	var stamps flapStamps
	server := flapServer(0, &accepts, &stamps)
	defer server.Close()

	settings := DefaultPlatformTransportSettings()
	settings.ReconnectTimeout = 20 * time.Millisecond
	settings.FlapStableAfter = 10 * time.Second

	transport := newFlapTestTransport(t, ctx, server.URL, settings)
	defer transport.Close()

	time.Sleep(2 * time.Second)

	// waits of ~20, 40, 80, 160, 320, 640, 1280 ms: at most 8 connects in 2s.
	// an unguarded loop reconnects every few ms and lands in the hundreds.
	if n := accepts.Load(); n > 12 {
		t.Fatalf("flapping sessions were not backed off: %d connects in 2s", n)
	}
	if n := accepts.Load(); n < 3 {
		t.Fatalf("guard over-throttled, only %d connects in 2s", n)
	}
}

// A healthy session ends rarely and long after it began. The guard must not add
// any wait there: this is the path every hot restart and platform deploy takes.
func TestRunH1_StableSessionReconnectsPromptly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var accepts atomic.Int64
	var stamps flapStamps
	server := flapServer(300*time.Millisecond, &accepts, &stamps)
	defer server.Close()

	logger := &lockedCaptureLogger{}
	settings := DefaultPlatformTransportSettings()
	settings.Log = logger
	settings.ReconnectTimeout = 20 * time.Millisecond
	// every session below lives 300ms, which is stable by this threshold
	settings.FlapStableAfter = 100 * time.Millisecond

	transport := newFlapTestTransport(t, ctx, server.URL, settings)
	defer transport.Close()

	deadline := time.After(10 * time.Second)
	for len(stamps.snapshot()) < 4 {
		select {
		case <-deadline:
			t.Fatalf("only %d connects, stable sessions are being delayed", len(stamps.snapshot()))
		case <-time.After(10 * time.Millisecond):
		}
	}
	at := stamps.snapshot()
	for i := 1; i < 4; i++ {
		// 300ms hold plus the reconnect fast path, which draws an independent
		// jitter in [0, 250ms) (NextReconnectTime), plus scheduling slack
		gap := at[i].Sub(at[i-1])
		if gap > 300*time.Millisecond+reconnectFastPathMaxDelay+100*time.Millisecond {
			t.Fatalf("gap %d between connects was %s, stable sessions must reconnect promptly", i, gap)
		}
	}
	// the jitter masks a guard delay of tens of milliseconds, so the guard itself
	// is checked directly: a stable session must never log a held reconnect
	for _, line := range logger.snapshot() {
		if strings.Contains(line, "holding reconnect") {
			t.Fatalf("the flap guard held a stable session: %s", line)
		}
	}
}

// lockedCaptureLogger records Infof lines for a test whose transport logs from
// several goroutines.
type lockedCaptureLogger struct {
	mu    sync.Mutex
	lines []string
}

func (l *lockedCaptureLogger) Info(_ ...any) {}
func (l *lockedCaptureLogger) Infof(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}
func (l *lockedCaptureLogger) Warningf(format string, args ...any) {}
func (l *lockedCaptureLogger) Errorf(format string, args ...any)   {}
func (l *lockedCaptureLogger) V(_ int32) Verbose                   { return nopVerbose{} }
func (l *lockedCaptureLogger) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// The loop feeds the process-wide governor: every attempt is classified, and a
// connect whose session dies young is recorded as an early death.
func TestRunH1_FeedsTheGovernor(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var accepts atomic.Int64
	var stamps flapStamps
	server := flapServer(0, &accepts, &stamps)
	defer server.Close()

	resetGovernorWindow(t)
	before := connectGov.snapshot()

	settings := DefaultPlatformTransportSettings()
	settings.ReconnectTimeout = 20 * time.Millisecond
	settings.FlapStableAfter = 10 * time.Second

	transport := newFlapTestTransport(t, ctx, server.URL, settings)
	defer transport.Close()

	time.Sleep(1500 * time.Millisecond)

	after := connectGov.snapshot()
	connects := accepts.Load()
	if connects < 3 {
		t.Fatalf("only %d connects, test setup is not exercising the loop", connects)
	}
	if got := after.OK - before.OK; got < connects-1 {
		t.Fatalf("governor saw %d connected attempts for %d server accepts", got, connects)
	}
	if got := after.Early - before.Early; got < connects-2 {
		t.Fatalf("governor saw %d early deaths for %d young sessions", got, connects)
	}
}

// An attempt that fails is classified, not silently dropped.
func TestRunH1_FailedAttemptsReachTheGovernor(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var accepts atomic.Int64
	var stamps flapStamps
	server := flapServer(0, &accepts, &stamps)
	url := server.URL
	server.Close() // nothing listens any more: every dial is refused

	resetGovernorWindow(t)
	before := connectGov.snapshot()

	settings := DefaultPlatformTransportSettings()
	settings.ReconnectTimeout = 20 * time.Millisecond

	transport := newFlapTestTransport(t, ctx, url, settings)
	defer transport.Close()

	deadline := time.After(10 * time.Second)
	for {
		after := connectGov.snapshot()
		if 2 <= after.Attempts-before.Attempts {
			if after.OK != before.OK {
				t.Fatal("refused dials must not count as connected")
			}
			return
		}
		select {
		case <-deadline:
			t.Fatalf("governor saw %d attempts from a refusing server", after.Attempts-before.Attempts)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// A session cut short by our own teardown (a reload, the reaper, shutdown) says
// nothing about the backend and must not count as one that died young.
func TestRunH1_LocalTeardownIsNotAnEarlyDeath(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var accepts atomic.Int64
	var stamps flapStamps
	server := flapServer(time.Hour, &accepts, &stamps) // holds the session open
	defer server.Close()

	settings := DefaultPlatformTransportSettings()
	settings.ReconnectTimeout = 20 * time.Millisecond
	settings.FlapStableAfter = time.Hour // any session counts as young

	resetGovernorWindow(t)
	before := connectGov.snapshot()
	transport := newFlapTestTransport(t, ctx, server.URL, settings)

	deadline := time.After(10 * time.Second)
	for accepts.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("the transport never connected")
		case <-time.After(10 * time.Millisecond):
		}
	}
	time.Sleep(100 * time.Millisecond)
	transport.Close() // local teardown of a live session
	time.Sleep(500 * time.Millisecond)

	if got := connectGov.snapshot().Early - before.Early; got != 0 {
		t.Fatalf("a locally cancelled session was counted as dying young (%d)", got)
	}
}

// A session the platform closes for the client limit is the platform enforcing a
// rule, not the backend dropping connections; it must not count as dying young.
func TestRunH1_ClientLimitCloseIsNotAnEarlyDeath(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var accepts atomic.Int64
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accepts.Add(1)
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		time.Sleep(100 * time.Millisecond)
		_ = ws.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(ClientLimitCloseCode, "client limit"), time.Now().Add(time.Second))
		time.Sleep(200 * time.Millisecond)
	}))
	defer server.Close()

	settings := DefaultPlatformTransportSettings()
	settings.ReconnectTimeout = 20 * time.Millisecond
	settings.FlapStableAfter = time.Hour // every session is young

	resetGovernorWindow(t)
	before := connectGov.snapshot()
	transport := newFlapTestTransport(t, ctx, server.URL, settings)
	defer transport.Close()

	deadline := time.After(10 * time.Second)
	for accepts.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("the transport never connected")
		case <-time.After(10 * time.Millisecond):
		}
	}
	time.Sleep(700 * time.Millisecond)
	if got := connectGov.snapshot().Early - before.Early; got != 0 {
		t.Fatalf("a client-limit close was counted as dying young (%d)", got)
	}
}

// The group stands the standby down the instant a pin connects, so a young
// session can end because the owner disabled the transport. That is our own
// teardown, not evidence about the platform, and must not feed the governor.
func TestRunH1_DisabledTransportEndIsNotAnEarlyDeath(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var accepts atomic.Int64
	var stamps flapStamps
	server := flapServer(time.Hour, &accepts, &stamps) // holds the session open
	defer server.Close()

	settings := DefaultPlatformTransportSettings()
	settings.ReconnectTimeout = 20 * time.Millisecond
	settings.FlapStableAfter = time.Hour // any session counts as young

	resetGovernorWindow(t)
	before := connectGov.snapshot()
	transport := newFlapTestTransport(t, ctx, server.URL, settings)

	deadline := time.After(10 * time.Second)
	for accepts.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("the transport never connected")
		case <-time.After(10 * time.Millisecond):
		}
	}
	time.Sleep(100 * time.Millisecond)
	transport.SetEnabled(false) // the owner stands it down mid-session
	time.Sleep(500 * time.Millisecond)
	transport.Close()

	if got := connectGov.snapshot().Early - before.Early; got != 0 {
		t.Fatalf("a disabled transport's young session end was counted as dying young (%d)", got)
	}
}

// The end-of-session rules are shared by the H1 and H3 loops through one helper,
// so that the two cannot drift apart.
func TestSessionEnd_YoungSessionIsHeldAndCountedOnce(t *testing.T) {
	flaps := newFlapGuard(time.Minute, time.Second, 0, false)
	flaps.jitter = func(d time.Duration) time.Duration { return d }
	ctx := context.Background()
	resetGovernorWindow(t)
	before := connectGov.snapshot()
	wait := sessionEndWait(ctx, flaps, 3*time.Second, false, "c", loggerOrDefault(nil), true, "url")
	if wait != time.Second {
		t.Fatalf("first young session wait = %v, want the base", wait)
	}
	if got := connectGov.snapshot().Early - before.Early; got != 1 {
		t.Fatalf("early deaths counted = %d, want 1", got)
	}
}

func TestSessionEnd_StableSessionHasNoWaitAndNoEarlyDeath(t *testing.T) {
	flaps := newFlapGuard(time.Minute, time.Second, 0, false)
	resetGovernorWindow(t)
	before := connectGov.snapshot()
	if wait := sessionEndWait(context.Background(), flaps, 5*time.Minute, false, "c", loggerOrDefault(nil), true, "url"); wait != 0 {
		t.Fatalf("stable session wait = %v, want 0", wait)
	}
	if got := connectGov.snapshot().Early - before.Early; got != 0 {
		t.Fatalf("a stable session counted as an early death (%d)", got)
	}
}

func TestSessionEnd_LocalTeardownAndAuxiliaryAreNotEarlyDeaths(t *testing.T) {
	flaps := newFlapGuard(time.Minute, time.Second, 0, false)
	flaps.jitter = func(d time.Duration) time.Duration { return d }
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	resetGovernorWindow(t)
	before := connectGov.snapshot()
	sessionEndWait(cancelled, flaps, time.Second, false, "c", loggerOrDefault(nil), true, "url")
	// an auxiliary H3 beside H1 is never a health signal, but is still held back
	if wait := sessionEndWait(context.Background(), flaps, time.Second, false, "c", loggerOrDefault(nil), false, "url"); wait == 0 {
		t.Fatal("an auxiliary transport still must not redial in a tight loop")
	}
	if got := connectGov.snapshot().Early - before.Early; got != 0 {
		t.Fatalf("teardown or an auxiliary transport counted as an early death (%d)", got)
	}
}

func TestSessionEnd_ClientLimitCloseIsNotAnEarlyDeath(t *testing.T) {
	flaps := newFlapGuard(time.Minute, time.Second, 0, false)
	flaps.jitter = func(d time.Duration) time.Duration { return d }
	resetGovernorWindow(t)
	before := connectGov.snapshot()
	sessionEndWait(context.Background(), flaps, time.Second, true, "c", loggerOrDefault(nil), true, "url")
	if got := connectGov.snapshot().Early - before.Early; got != 0 {
		t.Fatalf("a client-limit close counted as an early death (%d)", got)
	}
}

// stubFlapPlatformHealth replaces the existing platform health signals with a
// fixed answer for a test and restores them afterwards.
func stubFlapPlatformHealth(t *testing.T, unhealthy bool) {
	t.Helper()
	prev := backendDegradedNow
	backendDegradedNow = func() bool { return unhealthy }
	resetBackendDegraded()
	t.Cleanup(func() {
		backendDegradedNow = prev
		resetBackendDegraded()
	})
}

// A proxy that keeps dying young and has never held a stable session is not
// worth a connect every minute: its wait grows past 60s to the 15 minute cap.
func TestFlapGuard_NeverStableProxyReachesLongCap(t *testing.T) {
	stubFlapPlatformHealth(t, false)
	g := newFlapGuard(60*time.Second, 5*time.Second, 0, true)
	g.jitter = identityJitter
	want := []time.Duration{
		5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second,
		80 * time.Second, 160 * time.Second, 320 * time.Second, 640 * time.Second,
		15 * time.Minute, 15 * time.Minute,
	}
	for i, w := range want {
		if got := g.sessionEnded(3 * time.Second); got != w {
			t.Fatalf("young session %d: wait %s, want %s", i, got, w)
		}
	}
}

// One stable session proves the proxy; from then on its early deaths keep the
// old 60s ceiling so a short outage on a mobile or filtered network is not
// punished with a long wait.
func TestFlapGuard_StableProxyKeepsCeiling(t *testing.T) {
	stubFlapPlatformHealth(t, false)
	g := newFlapGuard(60*time.Second, 5*time.Second, 0, true)
	g.jitter = identityJitter
	if got := g.sessionEnded(61 * time.Second); got != 0 {
		t.Fatalf("a stable session must not wait, got %s", got)
	}
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, w := range want {
		if got := g.sessionEnded(3 * time.Second); got != w {
			t.Fatalf("young session %d after a stable one: wait %s, want %s", i, got, w)
		}
	}
}

// The direct path (no proxy) has no SOCKS or proxy handshake to save and keeps
// the 60s ceiling.
func TestFlapGuard_DirectPathKeepsCeiling(t *testing.T) {
	g := newFlapGuard(60*time.Second, 5*time.Second, 0, false)
	g.jitter = identityJitter
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, w := range want {
		if got := g.sessionEnded(3 * time.Second); got != w {
			t.Fatalf("direct young session %d: wait %s, want %s", i, got, w)
		}
	}
}

// The shared backend-failure streak (isBackendDegraded) means many proxies are
// failing at once: the guard must not escalate past 60s, and a cleared streak
// lets the escalation resume from the clamped wait rather than a stored >60s.
func TestFlapGuard_BackendFailureStreakCapsAtCeiling(t *testing.T) {
	prev := backendDegradedNow
	backendDegradedNow = func() bool { return false }
	resetBackendDegraded()
	t.Cleanup(func() {
		backendDegradedNow = prev
		resetBackendDegraded()
	})
	noteBackendFailure()
	noteBackendFailure()
	noteBackendFailure()
	if !isBackendDegraded() {
		t.Fatal("setup: three consecutive backend failures must trip the shared streak")
	}

	g := newFlapGuard(60*time.Second, 5*time.Second, 0, true)
	g.jitter = identityJitter
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 60 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, w := range want {
		if got := g.sessionEnded(3 * time.Second); got != w {
			t.Fatalf("young session %d while the backend streak is active: wait %s, want %s", i, got, w)
		}
	}
	// a success clears the streak: escalation resumes from the clamped base
	resetBackendDegraded()
	if got := g.sessionEnded(3 * time.Second); got != 120*time.Second {
		t.Fatalf("after the backend streak cleared the wait was %s, want 120s", got)
	}
}

// The governor's degraded verdict (BackendDegraded) is the platform health
// signal: while it reads degraded the guard stays at the 60s ceiling, and once
// healthy again it grows from what it reached, not from the outage's clamp.
func TestFlapGuard_DegradedPlatformCapsAtCeiling(t *testing.T) {
	prev := backendDegradedNow
	degraded := true
	backendDegradedNow = func() bool { return degraded }
	resetBackendDegraded()
	t.Cleanup(func() {
		backendDegradedNow = prev
		resetBackendDegraded()
	})

	g := newFlapGuard(60*time.Second, 5*time.Second, 0, true)
	g.jitter = identityJitter
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, w := range want {
		if got := g.sessionEnded(3 * time.Second); got != w {
			t.Fatalf("young session %d on a degraded platform: wait %s, want %s", i, got, w)
		}
	}
	degraded = false
	if got := g.sessionEnded(3 * time.Second); got != 120*time.Second {
		t.Fatalf("after the platform recovered the wait was %s, want 120s", got)
	}
}

// The long cap is a setting: a caller's value is honored, a value below the
// 60s ceiling is raised to it, and zero selects the 15 minute default.
func TestFlapGuard_LongCapSettingIsHonoredAndClamped(t *testing.T) {
	stubFlapPlatformHealth(t, false)
	g := newFlapGuard(60*time.Second, time.Minute, 10*time.Minute, true)
	g.jitter = identityJitter
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute}
	for i, w := range want {
		if got := g.sessionEnded(3 * time.Second); got != w {
			t.Fatalf("young session %d: wait %s, want %s", i, got, w)
		}
	}
	if low := newFlapGuard(60*time.Second, time.Second, 30*time.Second, true); low.longCap != flapBackoffCeiling {
		t.Fatalf("a long cap below the 60s ceiling resolved to %s, want %s", low.longCap, flapBackoffCeiling)
	}
	if def := newFlapGuard(60*time.Second, time.Second, 0, true); def.longCap != defaultFlapBackoffMax {
		t.Fatalf("an unset long cap resolved to %s, want %s", def.longCap, defaultFlapBackoffMax)
	}
}

// Jitter still spreads the long wait: +-20% around the 15 minute cap.
func TestFlapGuard_LongWaitJitterStaysWithinBand(t *testing.T) {
	stubFlapPlatformHealth(t, false)
	g := newFlapGuard(60*time.Second, 5*time.Second, 0, true)
	g.jitter = identityJitter
	for i := 0; i < 9; i++ {
		g.sessionEnded(time.Second)
	}
	if g.streak != 15*time.Minute {
		t.Fatalf("streak reached %s, want 15m", g.streak)
	}
	g.jitter = jitterFlapWait
	for i := 0; i < 100; i++ {
		got := g.sessionEnded(time.Second)
		if got < 12*time.Minute || got > 18*time.Minute {
			t.Fatalf("capped wait %s outside the +-20%% band around 15m", got)
		}
	}
}

// A held reconnect, long or short, is still a held reconnect the health line
// reports.
func TestFlapGuard_LongWaitCountsAsHeldReconnect(t *testing.T) {
	stubFlapPlatformHealth(t, false)
	before := TransportFlapBackoffs()
	g := newFlapGuard(60*time.Second, time.Minute, 0, true)
	g.jitter = identityJitter
	var last time.Duration
	for i := 0; i < 5; i++ {
		last = g.sessionEnded(time.Second)
	}
	if last != 15*time.Minute {
		t.Fatalf("last wait %s, want 15m", last)
	}
	if got := TransportFlapBackoffs() - before; got != 5 {
		t.Fatalf("held reconnects counted = %d, want 5", got)
	}
}

// A held reconnect is cancelled by the transport context ending (shutdown or
// reload) and otherwise waits out the hold.
func TestWaitFlapDelay_CancelledAndCompleted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		if !waitFlapDelay(context.Background(), 15*time.Minute) {
			t.Fatal("a live context must wait out the hold and return true")
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan bool, 1)
		go func() { done <- waitFlapDelay(ctx, 15*time.Minute) }()
		time.Sleep(time.Minute)
		select {
		case <-done:
			t.Fatal("a held reconnect returned before its hold ended")
		default:
		}
		cancel()
		if waitFlapDelay(ctx, time.Hour) {
			t.Fatal("a cancelled context must stop the hold and return false")
		}
		if ok := <-done; ok {
			t.Fatal("a cancelled context must stop the hold and return false")
		}
	})
}
