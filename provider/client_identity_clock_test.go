package main

import (
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// A clock step back leaves stamps in the future. They must not keep an active
// client out of the rolling windows, and a reset must not preserve them.
func TestClientIdentityClockStepBackCountsActiveClient(t *testing.T) {
	base := time.Unix(2000000, 0).UTC()
	tr := &clientIdentityTracker{}
	active, onlyBeforeStep := connect.Id{7}, connect.Id{8}
	tr.Observe(active, base)
	tr.Observe(onlyBeforeStep, base)

	// The wall clock steps back six hours while the client stays active.
	back := base.Add(-6 * time.Hour)
	tr.Observe(active, back)

	hour, day := tr.Active(back)
	if hour != 1 || day != 1 {
		t.Fatalf("after a six-hour step back: hour=%d day=%d, want 1 each", hour, day)
	}

	// The client that was only seen before the step back still carries a stamp
	// six hours in the future. A reset must clear it, not keep it.
	tr.Reset()
	if hour, day := tr.Active(back); hour != 0 || day != 0 {
		t.Fatalf("reset kept a future stamp: hour=%d day=%d", hour, day)
	}
	if hour, day := tr.Active(base); hour != 0 || day != 0 {
		t.Fatalf("reset kept a timestamp visible at the original time: hour=%d day=%d", hour, day)
	}
}
