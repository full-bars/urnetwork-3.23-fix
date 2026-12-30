package main

import (
	"testing"
	"time"
)

// A table written before this run, direct, and a cut off row are not current
// proxies with clients.
func TestActiveProxiesFromTable(t *testing.T) {
	table := " Updated: 2026-12-30T10:00:00Z\n" +
		"| proxy[0] | direct | 4 | 5m | 1 B / 1 B | 2 B / 2 B |\n" +
		"| proxy[1] | 192.0.2.1:1080 | 2 | 5m | 1 B / 1 B | 2 B / 2 B |\n" +
		"| proxy[2] | 192.0.2.2:1080 | 3 | 5m | 1 B / 1 B"
	written := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	active, at, current := activeProxiesFromTable(table, written.Add(-time.Hour))
	if !current || !at.Equal(written) || len(active) != 1 || active[0].id != "proxy[1]" {
		t.Fatalf("active %+v at %s current %t, want proxy[1] only", active, at, current)
	}
	if active, _, current := activeProxiesFromTable(table, written.Add(time.Minute)); current || len(active) != 0 {
		t.Fatalf("a table from the previous run reads as current: %+v", active)
	}
}
