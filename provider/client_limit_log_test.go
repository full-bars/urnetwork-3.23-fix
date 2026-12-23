package main

import "testing"

func TestClientLimitLogCounter(t *testing.T) {
	var c clientLimitLogCounter
	c.observe([]byte("[t]h1 connection closed by the platform: client limit exceeded; dials hold until 2026-12-05T00:44:06Z"))
	c.observe([]byte("[t]h3 connection closed by the platform: client limit exceeded for a provide intent the client no longer declares"))
	c.observe([]byte("[t]client limit hold: closing connection"))
	if got := c.drain(); got != 2 {
		t.Fatalf("got %d closes, want 2", got)
	}
	if got := c.drain(); got != 0 {
		t.Fatalf("got %d after drain, want 0", got)
	}
}
