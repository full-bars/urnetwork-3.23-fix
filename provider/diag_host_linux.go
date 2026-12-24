//go:build linux

package main

import (
	"os"
	"strconv"
	"strings"
)

// diagHostFacts reads load average and memory figures from /proc.
// Fields the box cannot supply stay zero and print as not available.
func diagHostFacts() (load1, load5, load15 float64, memTotal, memAvailable, swapTotal, swapUsed uint64) {
	// negative says the load could not be read, which is not an idle host
	load1, load5, load15 = -1, -1, -1
	if data, err := os.ReadFile("/proc/loadavg"); err == nil {
		f := strings.Fields(string(data))
		if len(f) >= 3 {
			load1, _ = strconv.ParseFloat(f[0], 64)
			load5, _ = strconv.ParseFloat(f[1], 64)
			load15, _ = strconv.ParseFloat(f[2], 64)
		}
	}
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			f := strings.Fields(line)
			if len(f) < 2 {
				continue
			}
			kb, err := strconv.ParseUint(f[1], 10, 64)
			if err != nil {
				continue
			}
			switch f[0] {
			case "MemTotal:":
				memTotal = kb << 10
			case "MemAvailable:":
				memAvailable = kb << 10
			case "SwapTotal:":
				swapTotal = kb << 10
			case "SwapFree:":
				if swapTotal >= kb<<10 {
					swapUsed = swapTotal - kb<<10
				}
			}
		}
		if swapUsed == 0 && swapTotal > 0 {
			// SwapFree may appear without a usable delta on odd kernels;
			// leave used at zero rather than invent a figure.
		}
	}
	return load1, load5, load15, memTotal, memAvailable, swapTotal, swapUsed
}
