package main

// usageHistoryTracker retains traffic from entries that leave a report.
// The caller serializes observations with usageHistoryMu.
type usageHistoryCounters [4]uint64
type usageHistoryTracker struct {
	previous      map[string]usageHistoryCounters
	total, direct usageHistoryCounters
}

func (t *usageHistoryTracker) observe(entries map[string]usageHistoryCounters, isDirect func(string) bool) {
	if t.previous == nil {
		t.previous = make(map[string]usageHistoryCounters)
	}
	for key, current := range entries {
		previous, present := t.previous[key]
		for i, value := range current {
			delta := value
			if present && value >= previous[i] {
				delta = value - previous[i]
			}
			t.total[i] += delta
			if isDirect(key) {
				t.direct[i] += delta
			}
		}
		t.previous[key] = current
	}
}
