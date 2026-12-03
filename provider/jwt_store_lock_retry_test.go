package main

import (
	"testing"
	"time"
)

// A retry must never start after the shared deadline: the wait is capped to
// the time left, and a budget too short for another attempt reports the
// timeout instead of sleeping past it.
func TestJWTLockRetryWaitNeverPassesTheDeadline(t *testing.T) {
	now := time.Unix(1000, 0)
	max := 10 * time.Millisecond
	cases := []struct {
		name  string
		left  time.Duration
		wait  time.Duration
		retry bool
	}{
		{"deadline passed", -time.Millisecond, 0, false},
		{"exactly at the deadline", 0, 0, false},
		{"less than one interval left", 5 * time.Millisecond, 5 * time.Millisecond, false},
		{"exactly one interval left", max, max, false},
		{"more than one interval left", 25 * time.Millisecond, max, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wait, retry := jwtLockRetryWait(now.Add(tc.left), now, max)
			if wait != tc.wait || retry != tc.retry {
				t.Fatalf("left=%v: wait=%v retry=%v, want %v %v", tc.left, wait, retry, tc.wait, tc.retry)
			}
			if tc.left > 0 && wait > tc.left {
				t.Fatalf("left=%v: wait %v runs past the deadline", tc.left, wait)
			}
		})
	}
}

// A retry that slept its full wait can still resume late. The attempt after
// the sleep is judged against the clock again, so a 15ms budget with a 10ms
// interval refuses an attempt that would only start 20ms after the wake.
func TestJWTLockRetryDueRechecksAfterALateWake(t *testing.T) {
	start := time.Unix(1000, 0)
	deadline := start.Add(15 * time.Millisecond)
	wait, retry := jwtLockRetryWait(deadline, start, jwtLockRetryInterval)
	if !retry || wait != jwtLockRetryInterval {
		t.Fatalf("15ms left: wait=%v retry=%v, want %v true", wait, retry, jwtLockRetryInterval)
	}
	if !jwtLockRetryDue(deadline, start.Add(wait)) {
		t.Fatal("a wake inside the budget was refused an attempt")
	}
	if jwtLockRetryDue(deadline, start.Add(20*time.Millisecond)) {
		t.Fatal("a late wake was allowed to start an attempt past the deadline")
	}
	for _, tc := range []struct {
		offset time.Duration
		due    bool
	}{
		{-time.Nanosecond, true},
		{0, false},
		{time.Millisecond, false},
	} {
		if got := jwtLockRetryDue(deadline, deadline.Add(tc.offset)); got != tc.due {
			t.Fatalf("%v from the deadline: due=%v, want %v", tc.offset, got, tc.due)
		}
	}
}
