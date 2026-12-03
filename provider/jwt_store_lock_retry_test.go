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
