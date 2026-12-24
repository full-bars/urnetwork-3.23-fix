//go:build !linux

package main

// diagHostFacts has no /proc to read off Linux. The summary prints the
// load and memory fields as zero (not available) there; the process
// resource figures from collectResources still print.
func diagHostFacts() (load1, load5, load15 float64, memTotal, memAvailable, swapTotal, swapUsed uint64) {
	return -1, -1, -1, 0, 0, 0, 0
}
