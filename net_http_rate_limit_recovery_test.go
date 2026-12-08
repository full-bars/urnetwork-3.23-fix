package connect

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"
)

func TestRateLimitSpacingHonorsLongRetryAfter(t *testing.T) {
	clock := newRateLimitTestClock()
	settings := DefaultHttpRateLimitSettings()
	settings.Now, settings.After = clock.Now, clock.After
	settings.MaxBackoff = 60 * time.Second
	settings.MaxWait = 89 * time.Second
	limits := newHttpRateLimits()
	u, err := url.Parse("https://example.test/path")
	if err != nil {
		t.Fatal(err)
	}
	initial, err := limits.admit(context.Background(), settings, "test", "POST", u)
	if err != nil {
		t.Fatal(err)
	}
	limits.record(initial, settings, &HttpStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: 90 * time.Second})
	clock.Advance(90 * time.Second)
	probe, err := limits.admit(context.Background(), settings, "test", "POST", u)
	if err != nil || !probe.limited {
		t.Fatalf("first probe = %+v, %v", probe, err)
	}
	// The probe stays in flight, so a successful response cannot release the limit.
	_, err = limits.admit(context.Background(), settings, "test", "POST", u)
	refusal, ok := err.(*HttpRateLimitedError)
	if !ok || refusal.RetryAfter != 90*time.Second {
		t.Fatalf("second probe error = %v, want 90s unsent refusal", err)
	}
	clock.Advance(90 * time.Second)
	second, err := limits.admit(context.Background(), settings, "test", "POST", u)
	if err != nil || !second.limited {
		t.Fatalf("second probe after wait = %+v, %v", second, err)
	}
}

func TestRateLimitRecoveryWakesWaiterAndPreservesNewLimit(t *testing.T) {
	clock := newRateLimitTestClock()
	settings := DefaultHttpRateLimitSettings()
	settings.Now, settings.After = clock.Now, clock.After
	limits := newHttpRateLimits()
	u, _ := url.Parse("https://example.test/path")
	initial, err := limits.admit(context.Background(), settings, "test", "POST", u)
	if err != nil {
		t.Fatal(err)
	}
	limits.record(initial, settings, &HttpStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Second})
	results := make(chan httpRateLimitTicket, 1)
	go func() {
		ticket, err := limits.admit(context.Background(), settings, "test", "POST", u)
		if err != nil {
			t.Error(err)
		}
		results <- ticket
	}()
	rateLimitTestAwaitWait(t, clock)
	clock.Advance(time.Second)
	probe := <-results
	if !probe.limited {
		t.Fatal("probe was not limited")
	}
	go func() {
		ticket, err := limits.admit(context.Background(), settings, "test", "POST", u)
		if err != nil {
			t.Error(err)
		}
		results <- ticket
	}()
	rateLimitTestAwaitWait(t, clock)
	limits.record(probe, settings, nil)
	select {
	case ticket := <-results:
		if ticket.limited {
			t.Fatal("recovered waiter remained limited")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter did not wake on recovery")
	}
	limits.record(initial, settings, &HttpStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Second})
	limits.record(probe, settings, nil)
	limits.stateLock.Lock()
	defer limits.stateLock.Unlock()
	if limits.keyLimits[initial.key()] == nil {
		t.Fatal("stale success removed new limit")
	}
}

func TestRateLimitCanceledWaiterLeavesNoCount(t *testing.T) {
	clock := newRateLimitTestClock()
	settings := DefaultHttpRateLimitSettings()
	settings.Now, settings.After = clock.Now, clock.After
	limits := newHttpRateLimits()
	u, _ := url.Parse("https://example.test/path")
	ticket, _ := limits.admit(context.Background(), settings, "test", "POST", u)
	limits.record(ticket, settings, &HttpStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := limits.admit(ctx, settings, "test", "POST", u); done <- err }()
	rateLimitTestAwaitWait(t, clock)
	cancel()
	if err := rateLimitTestAwaitErr(t, done); err != context.Canceled {
		t.Fatalf("got %v", err)
	}
	limits.stateLock.Lock()
	defer limits.stateLock.Unlock()
	if got := limits.keyLimits[ticket.key()].waitCount; got != 0 {
		t.Fatalf("waitCount = %d", got)
	}
}

func TestRateLimitReleasedWaiterJoinsReplacement(t *testing.T) {
	clock := newRateLimitTestClock()
	settings := DefaultHttpRateLimitSettings()
	settings.Now, settings.After = clock.Now, clock.After
	limits := newHttpRateLimits()
	u, _ := url.Parse("https://example.test/path")
	ticket, _ := limits.admit(context.Background(), settings, "test", "POST", u)
	refusal := &HttpStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Second}
	limits.record(ticket, settings, refusal)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := limits.admit(ctx, settings, "test", "POST", u); done <- err }()
	rateLimitTestAwaitWait(t, clock)
	limits.stateLock.Lock()
	old := limits.keyLimits[ticket.key()]
	limits.generation++
	replacement := &httpRateLimit{generation: limits.generation, refusalCount: 1, notBefore: clock.Now().Add(time.Second), updateTime: clock.Now(), spacing: time.Second, refusal: refusal, released: make(chan struct{})}
	limits.keyLimits[ticket.key()] = replacement
	close(old.released)
	limits.stateLock.Unlock()
	rateLimitTestAwaitWait(t, clock)
	limits.stateLock.Lock()
	if old.waitCount != 0 || replacement.waitCount != 1 {
		t.Errorf("old=%d replacement=%d", old.waitCount, replacement.waitCount)
	}
	limits.stateLock.Unlock()
	cancel()
	if err := rateLimitTestAwaitErr(t, done); err != context.Canceled {
		t.Fatalf("got %v", err)
	}
}

func TestRateLimitWaitBudgetAfterTimerOvershoots(t *testing.T) {
	clock := newRateLimitTestClock()
	settings := DefaultHttpRateLimitSettings()
	settings.Now, settings.After = clock.Now, clock.After
	settings.MaxWait = time.Second
	limits := newHttpRateLimits()
	u, _ := url.Parse("https://example.test/path")
	ticket, _ := limits.admit(context.Background(), settings, "test", "POST", u)
	limits.record(ticket, settings, &HttpStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Second})
	done := make(chan error, 1)
	go func() { _, err := limits.admit(context.Background(), settings, "test", "POST", u); done <- err }()
	rateLimitTestAwaitWait(t, clock)
	clock.Advance(2 * time.Second)
	if _, ok := rateLimitTestAwaitErr(t, done).(*HttpRateLimitedError); !ok {
		t.Fatal("overshot wait budget admitted request")
	}
}

func TestRateLimitReleasedWaiterStillHonorsWaitBudget(t *testing.T) {
	clock := newRateLimitTestClock()
	settings := DefaultHttpRateLimitSettings()
	settings.Now, settings.After = clock.Now, clock.After
	settings.MaxWait = time.Second
	limits := newHttpRateLimits()
	u, _ := url.Parse("https://example.test/path")
	ticket, _ := limits.admit(context.Background(), settings, "test", "POST", u)
	limits.record(ticket, settings, &HttpStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Second})
	done := make(chan error, 1)
	go func() { _, err := limits.admit(context.Background(), settings, "test", "POST", u); done <- err }()
	rateLimitTestAwaitWait(t, clock)
	limits.stateLock.Lock()
	old := limits.keyLimits[ticket.key()]
	delete(limits.keyLimits, ticket.key())
	limits.limitCount.Store(0)
	// a probe advanced the old limit's next turn before it succeeded
	old.notBefore = clock.Now().Add(5 * time.Second)
	close(old.released)
	clock.Advance(2 * time.Second)
	limits.stateLock.Unlock()
	limitedErr, ok := rateLimitTestAwaitErr(t, done).(*HttpRateLimitedError)
	if !ok {
		t.Fatal("released waiter bypassed wait budget")
	}
	// the limit is gone, so a new request can proceed now: no delay is asked
	if limitedErr.RetryAfter != 0 {
		t.Fatalf("RetryAfter = %v from a released limit, want 0", limitedErr.RetryAfter)
	}
}

func TestRateLimitReleasedWaiterHonorsCancellation(t *testing.T) {
	clock := newRateLimitTestClock()
	settings := DefaultHttpRateLimitSettings()
	settings.Now, settings.After = clock.Now, clock.After
	limits := newHttpRateLimits()
	u, _ := url.Parse("https://example.test/path")
	ticket, _ := limits.admit(context.Background(), settings, "test", "POST", u)
	limits.record(ticket, settings, &HttpStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := limits.admit(ctx, settings, "test", "POST", u); done <- err }()
	rateLimitTestAwaitWait(t, clock)
	limits.stateLock.Lock()
	old := limits.keyLimits[ticket.key()]
	delete(limits.keyLimits, ticket.key())
	limits.limitCount.Store(0)
	close(old.released)
	cancel()
	limits.stateLock.Unlock()
	if err := rateLimitTestAwaitErr(t, done); err != context.Canceled {
		t.Fatalf("got %v", err)
	}
}

func TestRateLimitLateRefusalSurvivesProbeSuccess(t *testing.T) {
	clock := newRateLimitTestClock()
	settings := DefaultHttpRateLimitSettings()
	settings.Now, settings.After = clock.Now, clock.After
	limits := newHttpRateLimits()
	u, _ := url.Parse("https://example.test/path")
	initial, _ := limits.admit(context.Background(), settings, "test", "POST", u)
	first := &HttpStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Second}
	limits.record(initial, settings, first)
	clock.Advance(time.Second)
	probe, err := limits.admit(context.Background(), settings, "test", "POST", u)
	if err != nil || !probe.limited {
		t.Fatalf("probe: %+v %v", probe, err)
	}
	late := &HttpStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: 5 * time.Second}
	limits.record(initial, settings, late)
	limits.record(probe, settings, nil)
	limits.stateLock.Lock()
	defer limits.stateLock.Unlock()
	limit := limits.keyLimits[initial.key()]
	if limit == nil || limit.refusal != late || limit.refusalCount != 1 {
		t.Fatalf("late refusal lost or backoff count changed: %+v", limit)
	}
}

func TestRateLimitWaitBudgetUsesCurrentRefusal(t *testing.T) {
	clock := newRateLimitTestClock()
	settings := DefaultHttpRateLimitSettings()
	settings.Now, settings.After, settings.MaxWait = clock.Now, clock.After, time.Second
	limits := newHttpRateLimits()
	u, _ := url.Parse("https://example.test/path")
	ticket, _ := limits.admit(context.Background(), settings, "test", "POST", u)
	first := &HttpStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Second}
	limits.record(ticket, settings, first)
	done := make(chan error, 1)
	go func() { _, err := limits.admit(context.Background(), settings, "test", "POST", u); done <- err }()
	rateLimitTestAwaitWait(t, clock)
	limits.stateLock.Lock()
	old := limits.keyLimits[ticket.key()]
	newer := &HttpStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: 10 * time.Second}
	limits.generation++
	limits.keyLimits[ticket.key()] = &httpRateLimit{generation: limits.generation, refusalCount: 1, notBefore: clock.Now().Add(10 * time.Second), refusal: newer, released: make(chan struct{})}
	close(old.released)
	clock.Advance(2 * time.Second)
	limits.stateLock.Unlock()
	err := rateLimitTestAwaitErr(t, done)
	limited, ok := err.(*HttpRateLimitedError)
	if !ok || limited.Refusal != newer || limited.RetryAfter != 8*time.Second {
		t.Fatalf("got %#v", err)
	}
}

func TestRateLimitTimerCountsDelayBeforeCreation(t *testing.T) {
	clock := newRateLimitTestClock()
	settings := DefaultHttpRateLimitSettings()
	settings.Now, settings.After = clock.Now, clock.After
	limits := newHttpRateLimits()
	u, _ := url.Parse("https://example.test/path")
	ticket, _ := limits.admit(context.Background(), settings, "test", "POST", u)
	limits.record(ticket, settings, &HttpStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Second})
	calls := 0
	settings.Now = func() time.Time {
		calls++
		if calls == 3 {
			clock.Advance(500 * time.Millisecond)
		}
		return clock.Now()
	}
	done := make(chan error, 1)
	go func() { _, err := limits.admit(context.Background(), settings, "test", "POST", u); done <- err }()
	if wait := rateLimitTestAwaitWait(t, clock); wait != 500*time.Millisecond {
		t.Fatalf("timer wait = %s, want 500ms", wait)
	}
	clock.Advance(500 * time.Millisecond)
	if err := rateLimitTestAwaitErr(t, done); err != nil {
		t.Fatal(err)
	}
}

// Receives bounded by a real timeout, so a test that loses an event fails with
// the missing event named instead of blocking until the test binary times out.
func rateLimitTestAwaitWait(t *testing.T, clock *rateLimitTestClock) time.Duration {
	t.Helper()
	select {
	case wait := <-clock.waits:
		return wait
	case <-time.After(10 * time.Second):
		t.Fatal("no waiter scheduled its timer within 10s")
		return 0
	}
}

func rateLimitTestAwaitErr(t *testing.T, done chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the admit call did not return within 10s")
		return nil
	}
}
