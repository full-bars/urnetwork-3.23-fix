package main

import (
	"bytes"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// flushClientLimitLog writes the closes counted since the last minute tick.
// It does nothing until the log is set up.
var flushClientLimitLog = func() {}

// flushClientLimitLogOnExit is flushClientLimitLog for a path that must go on:
// it waits at most timeout, so a stalled state disk cannot hold an exit or a
// hotswap. The line can then be lost.
func flushClientLimitLogOnExit(timeout time.Duration) {
	done := make(chan struct{})
	flush := flushClientLimitLog
	go func() {
		defer close(done)
		flush()
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// clientLimitLogCounter counts transport close log lines without retaining a
// per-proxy line on disk. The summary is per process, not per client identity.
type clientLimitLogCounter struct {
	closes atomic.Uint64
}

func (c *clientLimitLogCounter) observe(line []byte) {
	if bytes.Contains(line, []byte("connection closed by the platform: client limit exceeded")) {
		c.closes.Add(1)
	}
}

func (c *clientLimitLogCounter) drain() uint64 {
	return c.closes.Swap(0)
}

// clientLimitSummary writes the counted closes to the important log and to
// events.log.
type clientLimitSummary struct {
	clientLimitLogCounter
	// flushMu is held for a whole flush, so a flush at exit waits for a minute
	// flush that is still writing its line.
	flushMu sync.Mutex
	total   uint64 // guarded by flushMu
}

// flush writes the closes counted since the last call. important returns the
// important log, nil when there is none, and is called with importantMu held.
// The reader of the log pipe takes importantMu too, so the synced events.log
// write runs without it: a slow disk must not stall the reader.
func (s *clientLimitSummary) flush(now time.Time, importantMu *sync.Mutex, important func() io.Writer) {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	count := s.drain()
	if count == 0 {
		return
	}
	s.total += count
	importantMu.Lock()
	if w := important(); w != nil {
		fmt.Fprintf(w, "%s [client-limit] platform closes: last_minute=%d process_total=%d\n", now.UTC().Format(time.RFC3339), count, s.total)
	}
	importantMu.Unlock()
	// and in events.log, which outlives the RAM log
	critLog("[client-limit] platform closes: last_minute=%d process_total=%d\n", count, s.total)
}
