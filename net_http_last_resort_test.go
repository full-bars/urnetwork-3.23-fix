package connect

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func newLastResortTestStrategy(t *testing.T, lateStart time.Duration) (*ClientStrategy, *clientDialer, *clientDialer, *atomic.Uint64) {
	t.Helper()
	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
	settings.EnableNormal = false
	settings.EnableResilient = false
	settings.AltWhodisLateStart = lateStart
	settings.RequestTimeout = 15 * time.Second
	strategy := NewClientStrategy(t.Context(), settings)
	t.Cleanup(strategy.Close)

	gen := &atomic.Uint64{}
	primary := &clientDialer{
		log:           NewNoopLogger(),
		description:   "normal",
		minimumWeight: 1.0,
		priority:      25,
	}
	lastResort := &clientDialer{
		log:           NewNoopLogger(),
		description:   "alt-whodis",
		minimumWeight: 0.25,
		priority:      100,
		lastResort:    true,
	}
	strategy.mutex.Lock()
	strategy.networkGeneration = gen
	strategy.dialers = map[*clientDialer]bool{
		primary:    true,
		lastResort: true,
	}
	strategy.mutex.Unlock()
	return strategy, primary, lastResort, gen
}

func TestAltWhodisLateStartDefault(t *testing.T) {
	if got := DefaultClientStrategySettings().AltWhodisLateStart; got != 3*time.Second {
		t.Fatalf("AltWhodisLateStart = %s, want 3s", got)
	}
}

func TestLastResortHeldBackWhenPrimaryWinsQuickly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		strategy, primary, lastResort, _ := newLastResortTestStrategy(t, 3*time.Second)
		var lastResortCalls atomic.Int32
		res, err := strategy.parallelEvalErr(t.Context(), func(ctx context.Context, dialer *clientDialer) *evalResult {
			if dialer == lastResort {
				lastResortCalls.Add(1)
				return &evalResult{dialer: dialer}
			}
			time.Sleep(100 * time.Millisecond)
			return &evalResult{dialer: dialer}
		}, true)
		if err != nil || res == nil || res.dialer != primary {
			t.Fatalf("winner=%v err=%v, want primary", res, err)
		}
		if got := lastResortCalls.Load(); got != 0 {
			t.Fatalf("last-resort launched %d times on healthy network, want 0", got)
		}
	})
}

func TestLastResortLaunchesAtLateStartWhenPrimaryHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const lateStart = 3 * time.Second
		strategy, primary, lastResort, _ := newLastResortTestStrategy(t, lateStart)
		start := time.Now()
		var lastResortAt time.Duration
		var mu sync.Mutex
		res, err := strategy.parallelEvalErr(t.Context(), func(ctx context.Context, dialer *clientDialer) *evalResult {
			if dialer == primary {
				<-ctx.Done()
				return &evalResult{dialer: dialer, err: ctx.Err()}
			}
			mu.Lock()
			lastResortAt = time.Since(start)
			mu.Unlock()
			time.Sleep(50 * time.Millisecond)
			return &evalResult{dialer: dialer}
		}, true)
		if err != nil || res == nil || res.dialer != lastResort {
			t.Fatalf("winner=%v err=%v, want lastResort", res, err)
		}
		if lastResortAt != lateStart {
			t.Fatalf("last-resort launched at %s, want %s", lastResortAt, lateStart)
		}
	})
}

func TestLastResortLaunchesImmediatelyAfterPrimaryFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		strategy, primary, lastResort, _ := newLastResortTestStrategy(t, 3*time.Second)
		start := time.Now()
		res, err := strategy.parallelEvalErr(t.Context(), func(ctx context.Context, dialer *clientDialer) *evalResult {
			if dialer == primary {
				return &evalResult{dialer: dialer, err: errors.New("refused")}
			}
			return &evalResult{dialer: dialer}
		}, true)
		if err != nil || res == nil || res.dialer != lastResort {
			t.Fatalf("winner=%v err=%v, want lastResort", res, err)
		}
		if took := time.Since(start); took != 0 {
			t.Fatalf("last-resort waited %s after primary failed, want 0s", took)
		}
	})
}

func TestLastResortWinRememberedPerNetworkUntilResetOrChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const lateStart = 3 * time.Second
		strategy, primary, lastResort, gen := newLastResortTestStrategy(t, lateStart)

		// Round 1: primary hangs, last-resort launches at lateStart and wins.
		start := time.Now()
		res, err := strategy.parallelEvalErr(t.Context(), func(ctx context.Context, dialer *clientDialer) *evalResult {
			if dialer == primary {
				<-ctx.Done()
				return &evalResult{dialer: dialer, err: ctx.Err()}
			}
			return &evalResult{dialer: dialer}
		}, true)
		if err != nil || res == nil || res.dialer != lastResort {
			t.Fatalf("round 1 winner=%v err=%v, want lastResort", res, err)
		}
		if took := time.Since(start); took != lateStart {
			t.Fatalf("round 1 took %s, want %s", took, lateStart)
		}

		// Round 2 (same network): last-resort launches immediately at 0s.
		start = time.Now()
		res, err = strategy.parallelEvalErr(t.Context(), func(ctx context.Context, dialer *clientDialer) *evalResult {
			if dialer == primary {
				<-ctx.Done()
				return &evalResult{dialer: dialer, err: ctx.Err()}
			}
			return &evalResult{dialer: dialer}
		}, true)
		if err != nil || res == nil || res.dialer != lastResort {
			t.Fatalf("round 2 winner=%v err=%v, want lastResort", res, err)
		}
		if took := time.Since(start); took != 0 {
			t.Fatalf("round 2 took %s, want 0s", took)
		}

		// Round 3 (new network generation): late-start resumes.
		gen.Add(1)
		start = time.Now()
		res, err = strategy.parallelEvalErr(t.Context(), func(ctx context.Context, dialer *clientDialer) *evalResult {
			if dialer == primary {
				<-ctx.Done()
				return &evalResult{dialer: dialer, err: ctx.Err()}
			}
			return &evalResult{dialer: dialer}
		}, true)
		if err != nil || res == nil || res.dialer != lastResort {
			t.Fatalf("round 3 winner=%v err=%v, want lastResort", res, err)
		}
		if took := time.Since(start); took != lateStart {
			t.Fatalf("round 3 after network change took %s, want %s", took, lateStart)
		}
	})
}

// More parallel dialers than one block: each failing dialer frees one slot
// for the next, so every dialer is evaluated once and none twice, and the
// last-resort dialer launches only once every other one has failed.
func TestParallelDialersAdvanceFromTheFreedSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultClientStrategySettings()
		settings.Log = NewNoopLogger()
		settings.EnableNormal = false
		settings.EnableResilient = false
		settings.AltWhodisLateStart = time.Second
		settings.ParallelBlockSize = 1
		strategy := NewClientStrategy(t.Context(), settings)
		t.Cleanup(strategy.Close)

		prevSingleRoundCheck := singleRoundCheck
		singleRoundCheck = func() bool { return true }
		t.Cleanup(func() { singleRoundCheck = prevSingleRoundCheck })

		newDialer := func(description string, priority int, lastResort bool) *clientDialer {
			dialer := &clientDialer{
				log:           NewNoopLogger(),
				description:   description,
				minimumWeight: 1.0,
				priority:      priority,
				lastResort:    lastResort,
			}
			if !lastResort {
				// failed before: serial blocks try first, the rest launch in parallel blocks
				dialer.lastErrorTime = time.Now()
			}
			return dialer
		}
		dialers := []*clientDialer{
			newDialer("a", 25, false),
			newDialer("b", 50, false),
			newDialer("c", 75, false),
			newDialer("last", 100, true),
		}
		strategy.mutex.Lock()
		strategy.dialers = map[*clientDialer]bool{}
		for _, dialer := range dialers {
			strategy.dialers[dialer] = true
		}
		strategy.mutex.Unlock()

		calls := map[*clientDialer]*atomic.Int32{}
		for _, dialer := range dialers {
			calls[dialer] = &atomic.Int32{}
		}
		res, err := strategy.parallelEvalErr(t.Context(), func(ctx context.Context, dialer *clientDialer) *evalResult {
			calls[dialer].Add(1)
			if dialer.lastResort {
				return &evalResult{dialer: dialer}
			}
			return &evalResult{dialer: dialer, err: errors.New("synthetic dial failure")}
		}, true)
		if err != nil || res == nil || !res.dialer.lastResort {
			t.Fatalf("winner=%v err=%v, want the last-resort dialer", res, err)
		}
		for _, dialer := range dialers {
			if got := calls[dialer].Load(); got != 1 {
				t.Errorf("%s called %d times, want 1", dialer.description, got)
			}
		}
	})
}
