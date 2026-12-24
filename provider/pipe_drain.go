package main

import (
	"sync/atomic"
	"time"
)

// pipeDrain tracks how far the log pipe reader has got.
type pipeDrain struct {
	read atomic.Uint64 // bytes taken from the pipe
	done atomic.Uint64 // bytes written, counted and mirrored
}

// wait blocks until the reader has handled everything that was in the pipe at
// the call, or until timeout. Lines written after the call are not waited for,
// so a busy log cannot hold up the exit.
func (d *pipeDrain) wait(pending func() int, timeout time.Duration) {
	target := d.read.Load() + uint64(pending())
	deadline := time.Now().Add(timeout)
	for d.done.Load() < target && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
}
