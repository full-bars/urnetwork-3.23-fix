package main

import (
	"strings"
	"testing"
)

// Every option of the help text starts its own line.
func TestUsageOptionsStartTheirOwnLine(t *testing.T) {
	for _, line := range strings.Split(mainUsage(), "\n") {
		if strings.Contains(strings.TrimLeft(line, " "), "    --") {
			t.Errorf("an option runs on from another description: %q", line)
		}
	}
}
