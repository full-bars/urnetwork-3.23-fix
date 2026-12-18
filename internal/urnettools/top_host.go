package urnettools

import "time"

type topHostHistory struct {
	busy, total   uint64
	cpu, used     []float64
	cpuAt, usedAt []time.Time
	memAt         string
}

func (h *topHostHistory) observe(host *SnapshotHostResources, snapshotAt string, at time.Time) {
	if host == nil {
		*h = topHostHistory{}
		return
	}
	if host.CPUBusyJiffies != nil && host.CPUTotalJiffies != nil {
		busy, total := *host.CPUBusyJiffies, *host.CPUTotalJiffies
		switch {
		case busy > total || total == 0:
			h.cpu, h.cpuAt = nil, nil
			h.busy, h.total = 0, 0
		case busy < h.busy || total < h.total || busy-h.busy > total-h.total:
			*h = topHostHistory{busy: busy, total: total}
		case total != h.total:
			if h.total != 0 {
				h.cpu = appendSystemSample(h.cpu, float64(busy-h.busy)/float64(total-h.total))
				h.cpuAt = appendSystemTime(h.cpuAt, at)
			}
			h.busy, h.total = busy, total
		}
	} else {
		h.busy, h.total, h.cpu, h.cpuAt = 0, 0, nil, nil
	}

	// The snapshot timestamp stays fixed across cached replies. Memory can
	// change independently of CPU, and equal readings still belong in the trend.
	if used := hostMemoryUsed(host); used != nil && (snapshotAt == "" || snapshotAt != h.memAt) {
		h.used = appendSystemSample(h.used, float64(*used))
		h.usedAt = appendSystemTime(h.usedAt, at)
		h.memAt = snapshotAt
	}
}

func appendSystemSample(hist []float64, value float64) []float64 {
	hist = append(hist, value)
	return hist[max(0, len(hist)-topCPUHistory):]
}

func appendSystemTime(hist []time.Time, at time.Time) []time.Time {
	hist = append(hist, at)
	return hist[max(0, len(hist)-topCPUHistory):]
}

func hostMemoryUsed(host *SnapshotHostResources) *uint64 {
	if host.MemTotalBytes == nil || host.MemAvailableBytes == nil {
		return nil
	}
	// Used is the RAM that is not available for new work, as in btop.
	total := *host.MemTotalBytes
	return new(total - min(total, *host.MemAvailableBytes))
}
