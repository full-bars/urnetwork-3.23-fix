package main

import (
	"testing"
	"time"
)

func TestPaceLine(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		up, total, connecting int
		elapsed               time.Duration
		want                  string
		over                  bool
	}{
		{"slow start", 10, 500, 100, time.Minute, "⚠ warmup: 10/500 up (2%), 100 connecting, 390 down or held", false},
		{"progress", 300, 500, 150, time.Minute, "warmup: 300/500 up (60%), 150 connecting, 50 down or held", false},
		{"one short", 499, 500, 1, time.Minute, "✓ warmup over: 499/500 up (99%), 1 connecting, 0 down or held", true},
		{"time limit", 3, 500, 0, 61 * time.Minute, "⚠ warmup over at the 60m time limit: 3/500 up (0%), 0 connecting, 497 down or held", true},
		{"small pool", 1, 4, 0, time.Minute, "✓ warmup over: a pool under 5 proxies is not waited for, 1 of 4 up", true},
	} {
		line, over := paceLine(tc.up, tc.total, tc.connecting, tc.elapsed)
		if line != tc.want || over != tc.over {
			t.Errorf("%s: got %q over=%v, want %q over=%v", tc.name, line, over, tc.want, tc.over)
		}
	}
}
