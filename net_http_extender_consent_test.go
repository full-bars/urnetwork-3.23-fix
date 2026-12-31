package connect

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// newTestConsentStrategy refuses or hangs direct dials and counts the dials to
// the directory's one extender address.
func newTestConsentStrategy(t *testing.T, relay func(ctx context.Context) error) (*ClientStrategy, *ExtenderFallback, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	directory := newTestFallbackDirectory(t)
	opened := &atomic.Int32{}
	relayDials := &atomic.Int32{}
	fallback := NewExtenderFallback(func() *ExtenderDirectory {
		opened.Add(1)
		return directory
	})
	settings := DefaultClientStrategySettings()
	settings.DisableIpv6 = true
	settings.RequestTimeout = 400 * time.Millisecond
	settings.ReconnectTimeout = 5 * time.Millisecond
	settings.HelloRetryTimeout = 5 * time.Millisecond
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			if host, _, _ := net.SplitHostPort(address); host == "192.0.2.10" {
				relayDials.Add(1)
				return nil, relay(ctx)
			}
			return nil, errTestRefused
		},
		PacketConnFactory: func(context.Context) (net.PacketConn, error) {
			relayDials.Add(1)
			return nil, errTestRefused
		},
	}
	settings.SetExtenderFallback(fallback)
	settings.ExtenderFallbackRequestTimeout = 0
	strategy := NewClientStrategy(t.Context(), settings)
	t.Cleanup(strategy.Close)
	return strategy, fallback, opened, relayDials
}

func testConsentGet(strategy *ClientStrategy) error {
	request, _ := http.NewRequest("GET", "https://192.0.2.1/hello", nil)
	_, err := strategy.HttpParallel(request)
	return err
}

func testConsentPost(strategy *ClientStrategy) error {
	_, err := HttpPostWithStrategyRaw(context.Background(), strategy, "https://192.0.2.1/x", []byte("{}"), "")
	return err
}

// Without the permission no extender is dialed and the directory is not opened,
// whatever the region is.
func TestNoRelayWithoutConsent(t *testing.T) {
	for _, region := range []string{"", "ir"} {
		setTestIngressCountry(t, region)
		strategy, fallback, opened, relayDials := newTestConsentStrategy(t, func(context.Context) error { return errTestRefused })
		if testConsentGet(strategy) == nil || testConsentPost(strategy) == nil {
			t.Fatal("a request worked with every dial refused")
		}
		if opened.Load() != 0 || relayDials.Load() != 0 {
			t.Fatalf("region %q: directory opened %d times, %d relay dials", region, opened.Load(), relayDials.Load())
		}
		if strategy.requestTimeout() != strategy.settings.RequestTimeout {
			t.Fatal("the request budget changed")
		}

		fallback.SetEnabled(true)
		testConsentGet(strategy)
		if relayDials.Load() == 0 {
			t.Fatal("no extender was tried with the permission")
		}
		if attempts, successes := fallback.Counts(); attempts == 0 || successes != 0 {
			t.Fatalf("attempts=%d successes=%d", attempts, successes)
		}

		// off again: the dialers are gone and nothing new is dialed
		fallback.SetEnabled(false)
		for dialer := range strategy.dialerWeights() {
			if dialer.fromDirectory {
				t.Fatal("an extender dialer is left")
			}
		}
		before := relayDials.Load()
		testConsentGet(strategy)
		testConsentPost(strategy)
		if relayDials.Load() != before {
			t.Fatal("an extender was dialed after the permission ended")
		}
	}
}

// Turning the permission off ends a relay dial that is running.
func TestConsentWithdrawalEndsARunningRelayDial(t *testing.T) {
	started := make(chan struct{}, 16)
	ended := make(chan struct{}, 16)
	strategy, fallback, _, _ := newTestConsentStrategy(t, func(ctx context.Context) error {
		started <- struct{}{}
		<-ctx.Done()
		ended <- struct{}{}
		return ctx.Err()
	})
	strategy.settings.RequestTimeout = 30 * time.Second
	fallback.SetEnabled(true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		request, _ := http.NewRequestWithContext(ctx, "GET", "https://192.0.2.1/hello", nil)
		strategy.HttpParallel(request)
	}()
	<-started
	fallback.SetEnabled(false)
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the relay dial is still running")
	}
	cancel()
	<-done
}

// A dialer made under an ended permission stays dead when it is given again.
func TestConsentSessionIsNotRevived(t *testing.T) {
	strategy, fallback, _, relayDials := newTestConsentStrategy(t, func(context.Context) error { return errTestRefused })
	fallback.SetEnabled(true)
	dialers, _ := strategy.expandExtenderDialers()
	if len(dialers) == 0 {
		t.Fatal("no extender dialer")
	}
	fallback.SetEnabled(false)
	fallback.SetEnabled(true)
	if _, err := dialers[0].dialTlsContext(t.Context(), "tcp", "192.0.2.1:443"); !errors.Is(err, errExtenderFallbackOff) {
		t.Fatalf("dial: %v", err)
	}
	relayCtx, relayDone := strategy.relayContext(t.Context(), dialers[0])
	defer relayDone(errTestRefused)
	if relayCtx.Err() == nil || relayDials.Load() != 0 {
		t.Fatal("an old dialer can be used again")
	}
}

// A platform transport dial never takes a directory extender.
func TestTransportDialNeverTakesADirectoryExtender(t *testing.T) {
	strategy, fallback, _, _ := newTestConsentStrategy(t, func(context.Context) error { return errTestRefused })
	fallback.SetEnabled(true)
	strategy.expandExtenderDialers()
	direct := 0
	strategy.parallelEvalErr(t.Context(), func(_ context.Context, dialer *clientDialer) *evalResult {
		if dialer.fromDirectory {
			t.Error("a directory extender was used")
		}
		direct += 1
		return &evalResult{}
	}, true)
	if direct == 0 {
		t.Fatal("no direct dialer was tried")
	}
}

// With the permission on but no extender known, the direct dialers keep the
// whole request: one that works late still wins.
func TestDirectKeepsTheRequestWithoutExtenders(t *testing.T) {
	directory := NewExtenderDirectory(t.Context(), DefaultExtenderDirectorySettings())
	t.Cleanup(directory.Close)
	strategy := newTestStage0Strategy(t, directory, 1, 2, 4*time.Second)
	// a dial made in the direct share, half of the request, fails after it
	shareOver := make(chan struct{})
	time.AfterFunc(2100*time.Millisecond, func() { close(shareOver) })
	result, err := strategy.parallelEvalErr(t.Context(), func(ctx context.Context, _ *clientDialer) *evalResult {
		select {
		case <-shareOver:
			return &evalResult{}
		default:
		}
		select {
		case <-shareOver:
		case <-ctx.Done():
		}
		return &evalResult{err: errTestRefused}
	}, false)
	if err != nil || result == nil {
		t.Fatalf("the direct dialers stopped after their share: %v", err)
	}
}

// More dialers than one parallel block: each is tried once in a round. A slot
// wait that did not end relaunched one dialer and never reached the rest.
func TestEveryDialerIsTriedPastTheParallelBlock(t *testing.T) {
	settings := DefaultClientStrategySettings()
	settings.ParallelBlockSize = 1
	settings.RequestTimeout = 5 * time.Second
	strategy := NewClientStrategy(t.Context(), settings)
	defer strategy.Close()
	want := 0
	for dialer := range strategy.dialerWeights() {
		dialer.Update(t.Context(), errTestRefused, time.Millisecond)
		if !dialer.lastResort {
			want += 1
		}
	}
	counts := make(chan *clientDialer, 1000)
	strategy.parallelEvalErr(t.Context(), func(_ context.Context, dialer *clientDialer) *evalResult {
		counts <- dialer
		return &evalResult{err: errTestRefused, terminal: len(counts) >= want}
	}, false)
	seen := map[*clientDialer]int{}
	for range min(want, len(counts)) {
		seen[<-counts] += 1
	}
	if len(seen) != want {
		t.Fatalf("%d of %d dialers tried in the first round", len(seen), want)
	}
}
