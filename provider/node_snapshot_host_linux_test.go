package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseHostMeminfo(t *testing.T) {
	const meminfo = `MemTotal:       16384 kB
MemFree:         4096 kB
MemAvailable:    8192 kB
Buffers:           50 kB
Cached:           900 kB
SwapCached:        20 kB
SwapTotal:       1024 kB
SwapFree:           0 kB
HugePages_Total:    0
`
	var host SnapshotHostResources
	parseHostMeminfo(meminfo, &host)
	for _, c := range []struct {
		key  string
		got  *uint64
		want uint64
	}{
		{"MemTotal", host.MemTotalBytes, 16384 * 1024},
		{"MemFree", host.MemFreeBytes, 4096 * 1024},
		{"MemAvailable", host.MemAvailableBytes, 8192 * 1024},
		{"Buffers", host.BuffersBytes, 50 * 1024},
		{"Cached", host.CachedBytes, 900 * 1024},
		{"SwapTotal", host.SwapTotalBytes, 1024 * 1024},
		{"SwapFree", host.SwapFreeBytes, 0},
	} {
		if c.got == nil || *c.got != c.want {
			t.Errorf("%s: got %v, want %d bytes", c.key, c.got, c.want)
		}
	}
	var partial SnapshotHostResources
	parseHostMeminfo("MemFree: 18446744073709551615 kB\nSwapFree: 0 kB\nCached: 1 MB", &partial)
	data, err := json.Marshal(SnapshotResources{Host: &partial})
	if err != nil || !strings.Contains(string(data), `"host":{"swap_free_bytes":0}`) {
		t.Fatalf("partial host JSON: %s, %v", data, err)
	}
	data, err = json.Marshal(SnapshotResources{})
	if err != nil || strings.Contains(string(data), `"host"`) {
		t.Fatalf("unknown host JSON: %s, %v", data, err)
	}
}

func TestParseHostCPU(t *testing.T) {
	var host SnapshotHostResources
	parseHostCPU("cpu 10 20 30 100 25 1 2 3 4 5\ncpu0 1 2\ncpu2 3 4\nctxt 123", &host)
	if host.CPUBusyJiffies == nil || *host.CPUBusyJiffies != 66 ||
		host.CPUTotalJiffies == nil || *host.CPUTotalJiffies != 191 ||
		host.CPUCores == nil || *host.CPUCores != 2 {
		t.Fatalf("unexpected CPU fields: %+v", host)
	}
}
