package main

import (
	"testing"
	"time"
)

func TestPipeDrainWaitsForPendingBytes(t *testing.T) {
	var d pipeDrain
	finished := make(chan struct{})
	d.wait(func() int {
		// the reader picks the bytes up after the target is taken
		go func() {
			d.read.Add(10)
			d.done.Add(10)
			close(finished)
		}()
		return 10
	}, time.Minute)
	if got := d.done.Load(); got != 10 {
		t.Fatalf("done = %d, want 10", got)
	}
	<-finished
}
