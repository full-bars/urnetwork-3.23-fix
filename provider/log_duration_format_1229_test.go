package main

import (
	"testing"
	"time"
)

// formatDuration must show seconds below a minute so a sub-minute delay never
// prints as "0m" or "0s".
func TestFormatDurationPrintsSecondsUnderAMinute(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{0, "<1s"},
		{400 * time.Millisecond, "<1s"},
		{5 * time.Second, "5s"},
		{45 * time.Second, "45s"},
		{59 * time.Second, "59s"},
		{time.Minute, "1m"},
		{7 * time.Minute, "7m"},
		{3*time.Hour + 20*time.Minute, "3h 20m"},
		{-time.Second, "<1s"},
	}
	for _, tc := range cases {
		if got := formatDuration(tc.d); got != tc.want {
			t.Errorf("formatDuration(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}
