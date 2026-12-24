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
}

type usageHistoryTracker struct {
	previous      map[string]usageHistoryBaseline
	total, direct usageHistoryCounters
}

// observe folds the current entries into the cumulative totals. A baseline is
// kept while the entry is present, or while the stored total it could be seeded
// from still exists; a returning identity under a new display key therefore
// keeps the baseline it already had. Once the entry is absent and its stored
// total is gone the baseline is dropped, so a later return (whose counters
// restart from zero) counts its new bytes in full.
func (t *usageHistoryTracker) observe(entries map[string]usageHistoryCounters, identities map[string]string, isDirect func(string) bool, stored map[string]struct{}) {
	if t.previous == nil {
		t.previous = make(map[string]usageHistoryBaseline)
	}
	for key, baseline := range t.previous {
		_, isPresent := entries[key]
		_, hasStored := stored[baseline.identity]
		if !hasStored && !(isPresent && baseline.present) {
			delete(t.previous, key)
			continue
		}
		if !isPresent {
			baseline.present = false
			t.previous[key] = baseline
		}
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
		baseline.counters = current
		baseline.identity = identity
		baseline.present = true
		t.previous[key] = baseline
	}
}
