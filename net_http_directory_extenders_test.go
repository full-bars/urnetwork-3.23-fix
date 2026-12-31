package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestFallbackDirectory(t *testing.T) *ExtenderDirectory {
	t.Helper()
	directory := NewExtenderDirectory(t.Context(), DefaultExtenderDirectorySettings())
	t.Cleanup(directory.Close)
	// manual is the one unsigned address the directory offers
	directory.AddManual(netip.MustParseAddr("192.0.2.10"))
	return directory
}

func testFallbackSettings(directory *ExtenderDirectory) *ClientStrategySettings {
	settings := DefaultClientStrategySettings()
	settings.DisableIpv6 = true
	settings.SetExtenderFallback(testEnabledFallback(directory))
	// the tests set their own budget
	settings.ExtenderFallbackRequestTimeout = 0
	return settings
}

func testEnabledFallback(directory *ExtenderDirectory) *ExtenderFallback {
	fallback := NewExtenderFallback(func() *ExtenderDirectory { return directory })
	fallback.SetEnabled(true)
	return fallback
}

// A proxied strategy and the direct-only strategies get no directory dialers.
func TestExtenderDirectoryFallbackKeepsProxyAndDirectPaths(t *testing.T) {
	directory := newTestFallbackDirectory(t)

	proxied := DefaultClientStrategySettings()
	proxied.ProxySettings = &ProxySettings{Address: "127.0.0.1:1", Network: "tcp"}
	proxied.SetExtenderFallback(testEnabledFallback(directory))
	if proxied.ExtenderDirectory != nil || proxied.ExtenderFallback != nil || proxied.ExtenderFallbackRequestTimeout != 0 {
		t.Fatal("proxied settings changed")
	}

	nilDirectory := NewClientStrategy(t.Context(), testFallbackSettings(nil))
	defer nilDirectory.Close()
	if nilDirectory.usesExtenderDirectory() || nilDirectory.requestTimeout() != DefaultClientStrategySettings().RequestTimeout {
		t.Fatal("the fallback is in use with no directory")
	}

	direct := NewDirectClientStrategy(t.Context(), testFallbackSettings(directory), 0)
	defer direct.Close()
	if dialers, _ := direct.expandExtenderDialers(); len(dialers) != 0 {
		t.Fatalf("a direct strategy drew %d extender dialers", len(dialers))
	}
}

// Directory dialers are added once per address and carrier, and dropped after
// ExtenderDropTimeout even when they work, so direct is tried again.
func TestExtenderDirectoryDialersExpandAndExpire(t *testing.T) {
	directory := newTestFallbackDirectory(t)
	strategy := NewClientStrategy(context.Background(), testFallbackSettings(directory))
	defer strategy.Close()

	dialers, _ := strategy.expandExtenderDialers()
	if len(dialers) == 0 {
		t.Fatal("no extender dialers")
	}
	for _, dialer := range dialers {
		if !dialer.IsExtender() || !dialer.fromDirectory {
			t.Fatal("not a directory extender dialer")
		}
	}
	if again, _ := strategy.expandExtenderDialers(); len(again) != 0 {
		t.Fatalf("expanded %d dialers again", len(again))
	}

	// a working dialer survives a collapse before its time
	dialers[0].Update(context.Background(), nil, time.Millisecond)
	strategy.collapseExtenderDialers()
	kept := strategy.dialerWeights()
	for _, dialer := range dialers {
		if _, ok := kept[dialer]; !ok {
			t.Fatal("a fresh dialer was dropped")
		}
	}
	strategy.collapseDirectoryExtenderDialers(time.Now().Add(strategy.settings.ExtenderDropTimeout))
	for dialer := range strategy.dialerWeights() {
		if dialer.IsExtender() {
			t.Fatal("an expired extender dialer was kept")
		}
	}
}

// A manual extender replaces the directory.
func TestExtenderDirectoryFallbackYieldsToManualExtenders(t *testing.T) {
	strategy := NewClientStrategy(context.Background(), testFallbackSettings(newTestFallbackDirectory(t)))
	defer strategy.Close()
	strategy.SetCustomExtenders(map[netip.Addr]string{netip.MustParseAddr("192.0.2.20"): "secret"})
	if strategy.usesExtenderDirectory() {
		t.Fatal("the directory is used beside a manual extender")
	}
}

// A carrier cut by the count of one expansion is added by the next, and the
// total stays under the cap when expansions overlap.
func TestExtenderDirectoryExpansionFillsCarriersUnderTheCap(t *testing.T) {
	settings := testFallbackSettings(newTestFallbackDirectory(t))
	settings.ExpandExtenderProfileCount = 1
	settings.MaxExtenderCount = 2
	strategy := NewClientStrategy(t.Context(), settings)
	defer strategy.Close()

	first, _ := strategy.expandExtenderDialers()
	second, _ := strategy.expandExtenderDialers()
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("expanded %d then %d", len(first), len(second))
	}
	if first[0].extenderConfig.Profile.ConnectMode == second[0].extenderConfig.Profile.ConnectMode {
		t.Fatal("the same carrier twice")
	}

	concurrent := NewClientStrategy(t.Context(), settings)
	defer concurrent.Close()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			concurrent.expandExtenderDialers()
		}()
	}
	wg.Wait()
	count := 0
	for dialer := range concurrent.dialerWeights() {
		if dialer.IsExtender() {
			count += 1
		}
	}
	if count > settings.MaxExtenderCount {
		t.Fatalf("%d extender dialers, cap %d", count, settings.MaxExtenderCount)
	}
}

func newTestStage0Strategy(t *testing.T, directory *ExtenderDirectory, expandCount, maxCount int, requestTimeout time.Duration) *ClientStrategy {
	t.Helper()
	settings := testFallbackSettings(directory)
	settings.ExpandExtenderProfileCount = expandCount
	settings.MaxExtenderCount = maxCount
	settings.RequestTimeout = requestTimeout
	settings.ReconnectTimeout = 5 * time.Millisecond
	settings.HelloRetryTimeout = 5 * time.Millisecond
	strategy := NewClientStrategy(t.Context(), settings)
	t.Cleanup(strategy.Close)
	return strategy
}

// Refused direct dials immediately fall back to a directory extender, and a
// stalled direct dial cannot block Round 1 from advancing to Round 2 when the
// first expanded extender fails.
func TestStage0RefusedAndStalledDirectDialsFallbackToExtender(t *testing.T) {
	t.Run("refused_direct", func(t *testing.T) {
		directory := newTestFallbackDirectory(t)
		strategy := newTestStage0Strategy(t, directory, 1, 2, 2*time.Second)

		var directCalls, extenderCalls atomic.Int32
		res, err := strategy.parallelEvalErr(t.Context(), func(ctx context.Context, dialer *clientDialer) *evalResult {
			if !dialer.fromDirectory {
				directCalls.Add(1)
				return &evalResult{err: errors.New("connection refused")}
			}
			extenderCalls.Add(1)
			return &evalResult{}
		}, false)
		if err != nil {
			t.Fatalf("parallelEvalErr: %v", err)
		}
		if res == nil || res.dialer == nil || !res.dialer.fromDirectory {
			t.Fatalf("expected directory extender winner, got %+v", res)
		}
		res.Close()
		if directCalls.Load() == 0 || extenderCalls.Load() != 1 {
			t.Fatalf("direct=%d extender=%d", directCalls.Load(), extenderCalls.Load())
		}
	})

	t.Run("stalled_direct_round1_failed_extender_advances_to_round2", func(t *testing.T) {
		directory := newTestFallbackDirectory(t)
		// 100ms request => ~50ms direct phase; 1 carrier per expansion, 2 total
		strategy := newTestStage0Strategy(t, directory, 1, 2, 300*time.Millisecond)

		var directCalls, extenderCalls atomic.Int32
		var firstModeMu sync.Mutex
		var firstMode ExtenderConnectMode
		res, err := strategy.parallelEvalErr(t.Context(), func(ctx context.Context, dialer *clientDialer) *evalResult {
			if !dialer.fromDirectory {
				directCalls.Add(1)
				<-ctx.Done()
				return &evalResult{err: ctx.Err()}
			}
			n := extenderCalls.Add(1)
			mode := dialer.extenderConfig.Profile.ConnectMode
			firstModeMu.Lock()
			if n == 1 {
				firstMode = mode
				firstModeMu.Unlock()
				return &evalResult{err: errors.New("first extender carrier refused")}
			}
			sameAsFirst := mode == firstMode
			firstModeMu.Unlock()
			if sameAsFirst {
				// First carrier re-tried on round 2: keep failing so the second carrier wins.
				return &evalResult{err: errors.New("first extender carrier still refused")}
			}
			return &evalResult{}
		}, false)
		if err != nil {
			t.Fatalf("parallelEvalErr failed instead of advancing to round 2: %v", err)
		}
		if res == nil || res.dialer == nil || !res.dialer.fromDirectory {
			t.Fatalf("expected second extender carrier winner, got %+v", res)
		}
		res.Close()
		if directCalls.Load() != 1 {
			t.Fatalf("expected direct dial to be skipped after directPhase, got %d direct calls", directCalls.Load())
		}
	})

	t.Run("extender_in_serial_dialers_waits_after_direct_phase", func(t *testing.T) {
		directory := newTestFallbackDirectory(t)
		// 400ms request => ~200ms direct phase; after direct stalls for 200ms,
		// the extender in serialDialers still has 200ms to succeed and must not
		// be skipped by the already-closed directCtx.
		strategy := newTestStage0Strategy(t, directory, 1, 1, 400*time.Millisecond)

		expanded, _ := strategy.expandExtenderDialers()
		if len(expanded) != 1 {
			t.Fatalf("expected 1 expanded extender, got %d", len(expanded))
		}
		// Mark the extender as last-success so it lands in serialDialers.
		expanded[0].Update(t.Context(), nil, time.Millisecond)

		extenderDone := make(chan struct{})
		res, err := strategy.parallelEvalErr(t.Context(), func(ctx context.Context, dialer *clientDialer) *evalResult {
			if !dialer.fromDirectory {
				<-ctx.Done()
				return &evalResult{err: ctx.Err()}
			}
			select {
			case <-time.After(60 * time.Millisecond):
				close(extenderDone)
				return &evalResult{}
			case <-ctx.Done():
				return &evalResult{err: ctx.Err()}
			}
		}, false)
		if err != nil {
			t.Fatalf("parallelEvalErr: %v", err)
		}
		if res == nil || res.dialer == nil || !res.dialer.fromDirectory {
			t.Fatalf("expected extender winner, got %+v", res)
		}
		res.Close()
		<-extenderDone
	})
}

// Late results from a stalled Round 1 direct dialer:
// - a late failure during Round 2 must not decrement Round 2's pending count;
// - a late success during Round 2 must still win immediately;
// - a late result after a winner returns must be closed cleanly.
func TestStage0LateResultsFromStalledDirectDial(t *testing.T) {
	t.Run("late_direct_failure_does_not_miscount_round2", func(t *testing.T) {
		directory := newTestFallbackDirectory(t)
		strategy := newTestStage0Strategy(t, directory, 1, 2, 600*time.Millisecond)

		releaseDirect := make(chan struct{})
		round2ExtenderStarted := make(chan struct{})
		var round2Once sync.Once
		var firstModeMu sync.Mutex
		var firstMode ExtenderConnectMode
		var extenderCalls atomic.Int32

		res, err := strategy.parallelEvalErr(t.Context(), func(ctx context.Context, dialer *clientDialer) *evalResult {
			if !dialer.fromDirectory {
				select {
				case <-releaseDirect:
					return &evalResult{err: errors.New("late direct failure")}
				case <-ctx.Done():
					return &evalResult{err: ctx.Err()}
				}
			}
			n := extenderCalls.Add(1)
			mode := dialer.extenderConfig.Profile.ConnectMode
			firstModeMu.Lock()
			if n == 1 {
				firstMode = mode
				firstModeMu.Unlock()
				return &evalResult{err: errors.New("round 1 extender failed")}
			}
			sameAsFirst := mode == firstMode
			firstModeMu.Unlock()
			if sameAsFirst {
				return &evalResult{err: errors.New("first carrier still failed")}
			}
			// Round 2's second carrier: release the stalled Round 1 direct dialer
			// to fail late while this dialer is still in flight, then succeed.
			round2Once.Do(func() {
				close(round2ExtenderStarted)
				close(releaseDirect)
			})
			select {
			case <-time.After(40 * time.Millisecond):
				return &evalResult{}
			case <-ctx.Done():
				return &evalResult{err: ctx.Err()}
			}
		}, false)
		if err != nil {
			t.Fatalf("parallelEvalErr: %v", err)
		}
		if res == nil || res.dialer == nil || !res.dialer.fromDirectory {
			t.Fatalf("expected round 2 extender winner, got %+v", res)
		}
		res.Close()
		<-round2ExtenderStarted
	})

	t.Run("late_direct_success_wins_in_round2", func(t *testing.T) {
		directory := newTestFallbackDirectory(t)
		strategy := newTestStage0Strategy(t, directory, 1, 2, 600*time.Millisecond)

		releaseDirectWin := make(chan struct{})
		var winOnce sync.Once
		var extenderCalls atomic.Int32

		res, err := strategy.parallelEvalErr(t.Context(), func(ctx context.Context, dialer *clientDialer) *evalResult {
			if !dialer.fromDirectory {
				select {
				case <-releaseDirectWin:
					return &evalResult{}
				case <-ctx.Done():
					return &evalResult{err: ctx.Err()}
				}
			}
			if extenderCalls.Add(1) == 1 {
				return &evalResult{err: errors.New("round 1 extender failed")}
			}
			// Round 2 extender stalls while the Round 1 direct dialer succeeds late.
			winOnce.Do(func() { close(releaseDirectWin) })
			<-ctx.Done()
			return &evalResult{err: ctx.Err()}
		}, false)
		if err != nil {
			t.Fatalf("parallelEvalErr: %v", err)
		}
		if res == nil || res.dialer == nil || res.dialer.fromDirectory {
			t.Fatalf("expected late direct winner, got %+v", res)
		}
		res.Close()
	})

	t.Run("late_loser_result_is_closed", func(t *testing.T) {
		directory := newTestFallbackDirectory(t)
		strategy := newTestStage0Strategy(t, directory, 1, 1, 400*time.Millisecond)

		loserDone := make(chan struct{})
		var loserClosed atomic.Bool

		res, err := strategy.parallelEvalErr(t.Context(), func(ctx context.Context, dialer *clientDialer) *evalResult {
			if !dialer.fromDirectory {
				<-ctx.Done()
				// Return a late result after the winner already closed handleCtx;
				// run() must close it instead of leaking it.
				defer close(loserDone)
				return &evalResult{
					h1Conn: &closingTrackH1Conn{onClose: func() { loserClosed.Store(true) }},
				}
			}
			return &evalResult{}
		}, false)
		if err != nil {
			t.Fatalf("parallelEvalErr: %v", err)
		}
		res.Close()
		select {
		case <-loserDone:
		case <-time.After(time.Second):
			t.Fatal("late loser goroutine did not exit")
		}
		// Give run() a moment to execute result.Close() after eval returned.
		deadline := time.Now().Add(time.Second)
		for !loserClosed.Load() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if !loserClosed.Load() {
			t.Fatal("late loser result was not closed")
		}
	})
}

type closingTrackH1Conn struct {
	H1MessageConn
	onClose func()
}

func (c *closingTrackH1Conn) Close() error {
	if c.onClose != nil {
		c.onClose()
	}
	return nil
}

// Caller cancellation and strategy Close both cancel in-flight dials promptly.
func TestStage0CancellationStopsFallbackAndCancelsInflight(t *testing.T) {
	t.Run("caller_cancel", func(t *testing.T) {
		directory := newTestFallbackDirectory(t)
		strategy := newTestStage0Strategy(t, directory, 1, 1, 5*time.Second)

		reqCtx, reqCancel := context.WithCancel(t.Context())
		started := make(chan struct{})
		inflightCanceled := make(chan struct{})
		var once sync.Once

		done := make(chan error, 1)
		go func() {
			_, err := strategy.parallelEvalErr(reqCtx, func(ctx context.Context, dialer *clientDialer) *evalResult {
				once.Do(func() { close(started) })
				<-ctx.Done()
				close(inflightCanceled)
				return &evalResult{err: ctx.Err()}
			}, false)
			done <- err
		}()

		<-started
		reqCancel()

		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("parallelEvalErr did not return promptly on caller cancel")
		}
		select {
		case <-inflightCanceled:
		case <-time.After(time.Second):
			t.Fatal("in-flight dialer context was not canceled")
		}
	})

	t.Run("strategy_close", func(t *testing.T) {
		directory := newTestFallbackDirectory(t)
		settings := testFallbackSettings(directory)
		settings.RequestTimeout = 5 * time.Second
		stratCtx, stratCancel := context.WithCancel(t.Context())
		strategy := NewClientStrategy(stratCtx, settings)
		defer strategy.Close()

		started := make(chan struct{})
		var once sync.Once
		done := make(chan error, 1)
		go func() {
			_, err := strategy.parallelEvalErr(t.Context(), func(ctx context.Context, dialer *clientDialer) *evalResult {
				once.Do(func() { close(started) })
				<-ctx.Done()
				return &evalResult{err: ctx.Err()}
			}, false)
			done <- err
		}()

		<-started
		stratCancel()
		strategy.Close()

		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled on strategy close, got %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("parallelEvalErr did not return promptly on strategy close")
		}
	})
}

// Duplicate carriers and concurrent expansion/collapse never produce duplicate
// (ip, connectMode) dialers and never exceed MaxExtenderCount under -race.
func TestStage0DuplicateCarriersAndConcurrentExpansion(t *testing.T) {
	directory := NewExtenderDirectory(t.Context(), DefaultExtenderDirectorySettings())
	t.Cleanup(directory.Close)
	for _, ip := range []string{"192.0.2.10", "192.0.2.11", "192.0.2.12"} {
		// Adding the same manual address twice must not yield duplicate dialers.
		directory.AddManual(netip.MustParseAddr(ip))
		directory.AddManual(netip.MustParseAddr(ip))
	}

	settings := testFallbackSettings(directory)
	settings.ExpandExtenderProfileCount = 2
	settings.MaxExtenderCount = 4
	strategy := NewClientStrategy(t.Context(), settings)
	t.Cleanup(strategy.Close)

	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 4 {
				strategy.expandExtenderDialers()
				_ = strategy.dialerWeights()
			}
		}()
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 4 {
				strategy.collapseDirectoryExtenderDialers(time.Now().Add(settings.ExtenderDropTimeout / 2))
			}
		}()
	}
	wg.Wait()

	type ipMode struct {
		ip   netip.Addr
		mode ExtenderConnectMode
	}
	seen := map[ipMode]int{}
	extCount := 0
	for dialer := range strategy.dialerWeights() {
		if !dialer.IsExtender() {
			continue
		}
		extCount += 1
		key := ipMode{dialer.extenderConfig.Ip, dialer.extenderConfig.Profile.ConnectMode}
		seen[key] += 1
		if seen[key] > 1 {
			t.Fatalf("duplicate dialer for %v: count=%d", key, seen[key])
		}
	}
	if extCount == 0 || extCount > settings.MaxExtenderCount {
		t.Fatalf("extender dialer count=%d, want 1..%d", extCount, settings.MaxExtenderCount)
	}
}

// A lost HTTP response after a POST was written to the server must not replay
// the POST on another dialer (even without WithSinglePostAttempt and with
// extender fallback enabled). A dial failure before connecting still retries.
func TestStage0LostResponseCannotDuplicateWrite(t *testing.T) {
	t.Run("post_lost_response_after_write_not_replayed", func(t *testing.T) {
		var postWrites atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
				return
			}
			postWrites.Add(1)
			// Simulate a server that processed the write and dropped the
			// connection before returning an HTTP response.
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("response writer does not support Hijacker")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
		}))
		defer srv.Close()

		directory := newTestFallbackDirectory(t)
		settings := testFallbackSettings(directory)
		settings.TlsConfig = &tls.Config{InsecureSkipVerify: true}
		settings.RequestTimeout = 2 * time.Second
		settings.ConnectTimeout = 500 * time.Millisecond
		settings.TlsTimeout = 500 * time.Millisecond
		settings.DialContextSettings = &DialContextSettings{
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
			},
		}
		strategy := NewClientStrategy(t.Context(), settings)
		defer strategy.Close()

		// Prime direct dialer with GET so it is IsLastSuccess().
		if _, err := HttpGetWithStrategyRaw(t.Context(), strategy, srv.URL+"/hello", ""); err != nil {
			t.Fatalf("priming GET: %v", err)
		}

		// Intentionally omit WithSinglePostAttempt: even without it, a lost
		// response after the POST was flushed to the wire must not replay.
		_, err := HttpPostWithStrategyRaw(t.Context(), strategy, srv.URL+"/write", []byte(`{"op":"create"}`), "")
		if err == nil {
			t.Fatal("expected error on lost response, got nil")
		}
		if got := postWrites.Load(); got != 1 {
			t.Fatalf("server saw %d POST writes after lost response, want exactly 1", got)
		}
	})

	t.Run("post_refused_before_connect_still_retries", func(t *testing.T) {
		var postWrites atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				postWrites.Add(1)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		var dialAttempt atomic.Int32
		settings := DefaultClientStrategySettings()
		settings.DisableIpv6 = true
		settings.TlsConfig = &tls.Config{InsecureSkipVerify: true}
		settings.RequestTimeout = 2 * time.Second
		settings.ConnectTimeout = 500 * time.Millisecond
		settings.TlsTimeout = 500 * time.Millisecond
		settings.ReconnectTimeout = 5 * time.Millisecond
		settings.HelloRetryTimeout = 5 * time.Millisecond
		settings.DialContextSettings = &DialContextSettings{
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				// First dial (priming GET) succeeds; second dial (first POST
				// attempt) is refused before connecting; subsequent dials succeed.
				n := dialAttempt.Add(1)
				if n == 2 {
					return nil, errors.New("connection refused before connect")
				}
				return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
			},
		}
		strategy := NewClientStrategy(t.Context(), settings)
		defer strategy.Close()

		// Prime direct dialer with GET, then close idle connections so the POST
		// must open a fresh TCP connection (attempt 2 -> refused).
		if _, err := HttpGetWithStrategyRaw(t.Context(), strategy, srv.URL+"/hello", ""); err != nil {
			t.Fatalf("priming GET: %v", err)
		}
		strategy.CloseIdleConnections()

		if _, err := HttpPostWithStrategyRaw(t.Context(), strategy, srv.URL+"/write", []byte(`{"op":"create"}`), ""); err != nil {
			t.Fatalf("POST after pre-connect refusal failed: %v", err)
		}
		if got := postWrites.Load(); got != 1 {
			t.Fatalf("server saw %d POST writes, want 1", got)
		}
	})
}
