package main

import (
	"math"
	"os"
	"strconv"
	"strings"
)

func readHostResources() *SnapshotHostResources {
	var host SnapshotHostResources
	stat, _ := os.ReadFile("/proc/stat")
	meminfo, _ := os.ReadFile("/proc/meminfo")
	parseHostCPU(string(stat), &host)
	parseHostMeminfo(string(meminfo), &host)
	if host == (SnapshotHostResources{}) {
		return nil
	}
	return &host
}

func parseHostCPU(stat string, host *SnapshotHostResources) {
	var cores uint64
	for line := range strings.SplitSeq(stat, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		name := fields[0]
		if name == "cpu" && len(fields) >= 5 {
			host.CPUBusyJiffies, host.CPUTotalJiffies = hostCPUJiffies(fields[1:])
		} else if suffix, ok := strings.CutPrefix(name, "cpu"); ok {
			if _, err := strconv.ParseUint(suffix, 10, 64); err == nil {
				cores++
			}
		}
	}
	if cores > 0 {
		host.CPUCores = &cores
	}
}

func hostCPUJiffies(fields []string) (busy, total *uint64) {
	var all, idle uint64
	// The first eight counters include idle and iowait. Guest time is already
	// included in user and nice, so the later guest counters are skipped.
	for i, field := range fields[:min(len(fields), 8)] {
		v, err := strconv.ParseUint(field, 10, 64)
		if err != nil || v > math.MaxUint64-all {
			return nil, nil
		}
		all += v
		if i == 3 || i == 4 {
			idle += v
		}
	}
	if all == 0 {
		return nil, nil
	}
	return new(all - idle), &all
}

func parseHostMeminfo(meminfo string, host *SnapshotHostResources) {
	fields := map[string]**uint64{
		"MemTotal:":     &host.MemTotalBytes,     // Total usable RAM.
		"MemFree:":      &host.MemFreeBytes,      // RAM currently unused.
		"MemAvailable:": &host.MemAvailableBytes, // RAM available without swapping.
		"Buffers:":      &host.BuffersBytes,      // Kernel block buffers.
		"Cached:":       &host.CachedBytes,       // Page cache excluding SwapCached.
		"SwapTotal:":    &host.SwapTotalBytes,    // Configured swap space.
		"SwapFree:":     &host.SwapFreeBytes,     // Unused swap space.
	}
	for line := range strings.SplitSeq(meminfo, "\n") {
		parts := strings.Fields(line)
		if len(parts) != 3 || parts[2] != "kB" {
			continue
		}
		if dst := fields[parts[0]]; dst != nil {
			v, err := strconv.ParseUint(parts[1], 10, 64)
			if err == nil && v <= math.MaxUint64/1024 {
				*dst = new(v * 1024)
			}
		}
	}
}
