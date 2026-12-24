package main

import (
	"bytes"
	"sync/atomic"
)

// clientLimitLogCounter counts transport close log lines without retaining a
// per-proxy line on disk. The summary is per process, not per client identity.
// flushClientLimitLog writes the closes counted since the last minute tick.
// It does nothing until the log is set up.
var flushClientLimitLog = func() {}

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
