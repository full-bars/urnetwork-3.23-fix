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
	tr, err := loadClientIdentityTracker("", base)
	if err != nil {
		t.Fatal(err)
	}
	active, onlyBeforeStep := connect.Id{7}, connect.Id{8}
	tr.Observe(active, base)
	tr.Observe(onlyBeforeStep, base)

	// The wall clock steps back six hours while the client stays active.
	back := base.Add(-6 * time.Hour)
	tr.Observe(active, back)

	got := tr.Snapshot(back)
	if got.Hour != 1 || got.Day != 1 {
		t.Fatalf("after a six-hour step back: %+v, want the active client in 1h and 24h", got)
	}

	// The client that was only seen before the step back still carries a stamp
	// six hours in the future. A reset must clear it, not keep it.
	if err := tr.Reset(back); err != nil {
		t.Fatal(err)
	}
	if got := tr.Snapshot(back); got.Lifetime != 0 || got.Hour != 0 || got.Day != 0 {
		t.Fatalf("reset kept a future stamp: %+v", got)
	}
}
