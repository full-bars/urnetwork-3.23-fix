package main

// usageHistoryTracker retains traffic from entries that leave a report.
// The caller serializes observations with usageHistoryMu.
type usageHistoryCounters [4]uint64

type usageHistoryBaseline struct {
	counters usageHistoryCounters
	// identity is the proxy identity key the persisted per-proxy total is
	// stored under; it is the key a returning proxy is seeded from.
	identity string
	// present records whether the entry was in the previous observation.
	present bool
	// stored records whether a stored total for the identity has been seen.
	// A live proxy that has never had a stored total keeps its baseline while
	// it stays in the report, so its cumulative counters are not counted twice.
	stored bool
}

type usageHistoryTracker struct {
	previous      map[string]usageHistoryBaseline
	total, direct usageHistoryCounters
}

// observe folds one report into the cumulative totals. A baseline is kept
// while the stored per-proxy total it could be seeded from still exists, and
// dropped once that total is gone: a returning proxy is only seeded when the
// stored total exists, so keeping a stale baseline past that point would lose
// bytes when the new record grows past it. A continuously present proxy keeps
// its baseline even before its first stored total exists.
func (t *usageHistoryTracker) observe(entries map[string]usageHistoryCounters, identities map[string]string, isDirect func(string) bool, stored map[string]struct{}) {
	if t.previous == nil {
		t.previous = make(map[string]usageHistoryBaseline)
	}
	for key, baseline := range t.previous {
		_, isPresent := entries[key]
		_, hasStored := stored[baseline.identity]
		if hasStored {
			baseline.stored = true
			t.previous[key] = baseline
			continue
		}
		if isPresent && baseline.present && !baseline.stored {
			t.previous[key] = baseline
			continue
		}
		delete(t.previous, key)
	}
	for key, current := range entries {
		baseline, present := t.previous[key]
		for i, value := range current {
			delta := value
			if present && value >= baseline.counters[i] {
				delta = value - baseline.counters[i]
			}
			t.total[i] += delta
			if isDirect(key) {
				t.direct[i] += delta
			}
		}
		identity := identities[key]
		if identity == "" {
			identity = baseline.identity
		}
		if identity == "" {
			identity = key
		}
		_, hasStored := stored[identity]
		baseline.counters = current
		baseline.identity = identity
		baseline.present = true
		baseline.stored = baseline.stored || hasStored
		t.previous[key] = baseline
	}
	for key, baseline := range t.previous {
		if _, ok := entries[key]; !ok {
			baseline.present = false
			t.previous[key] = baseline
		}
	}
}
