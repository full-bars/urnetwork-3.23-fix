package main

import (
	"testing"
	"time"
)

// The state disk can stall while the provider exits or hands over.
func TestClientLimitFlushOnExitIsBounded(t *testing.T) {
	orig := flushClientLimitLog
	t.Cleanup(func() { flushClientLimitLog = orig })

	flushed := false
	flushClientLimitLog = func() { flushed = true }
	flushClientLimitLogOnExit(time.Minute)
	if !flushed {
		t.Error("the exit did not wait for the flush")
	}

	release := make(chan struct{})
	stalled := make(chan struct{})
	flushClientLimitLog = func() {
		defer close(stalled)
		<-release
	}
	// returns only because of the bound: the flush cannot end before release
	flushClientLimitLogOnExit(time.Millisecond)
	close(release)
	<-stalled
}
