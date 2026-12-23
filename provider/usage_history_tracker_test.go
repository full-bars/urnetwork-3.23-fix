package main

import (
	"fmt"
	"testing"
)

func TestUsageHistoryTrackerRetainsRemovedEntries(t *testing.T) {
	var tracker usageHistoryTracker
	direct := func(key string) bool { return key == "direct" }
	stored := map[string]struct{}{"direct": {}, "proxy": {}, "new": {}}
	tracker.observe(map[string]usageHistoryCounters{"direct": {10, 20, 5, 10}, "proxy": {100, 200, 50, 100}}, nil, direct, stored)
	tracker.observe(map[string]usageHistoryCounters{"direct": {15, 25, 8, 12}}, nil, direct, stored)
	if tracker.total != (usageHistoryCounters{115, 225, 58, 112}) || tracker.direct != (usageHistoryCounters{15, 25, 8, 12}) {
		t.Fatalf("after removal: %+v", tracker)
	}
	tracker.observe(map[string]usageHistoryCounters{"direct": {2, 3, 1, 1}, "new": {7, 8, 4, 5}}, nil, direct, stored)
	if tracker.total != (usageHistoryCounters{124, 236, 63, 118}) || tracker.direct != (usageHistoryCounters{17, 28, 9, 13}) {
		t.Fatalf("after replacement: %+v", tracker)
	}
}

func TestUsageHistoryTrackerReappearingCounter(t *testing.T) {
	var tracker usageHistoryTracker
	direct := func(string) bool { return false }
	stored := map[string]struct{}{"proxy": {}}
	tracker.observe(map[string]usageHistoryCounters{"proxy": {100, 0, 80, 0}}, nil, direct, stored)
	tracker.observe(map[string]usageHistoryCounters{}, nil, direct, stored)
	tracker.observe(map[string]usageHistoryCounters{"proxy": {110, 0, 90, 0}}, nil, direct, stored)
	if tracker.total != (usageHistoryCounters{110, 0, 90, 0}) {
		t.Fatalf("reappearing counter counted twice: %+v", tracker.total)
	}
}

func TestUsageHistoryTrackerReturnAfterStoredTotalExpires(t *testing.T) {
	var tracker usageHistoryTracker
	direct := func(string) bool { return false }
	stored := map[string]struct{}{"proxy": {}}
	tracker.observe(map[string]usageHistoryCounters{"proxy": {100, 0, 80, 0}}, nil, direct, stored)
	tracker.observe(map[string]usageHistoryCounters{}, nil, direct, stored)

	// The stored total ages out, so the returning proxy is not seeded and its
	// counters start from zero again. Its new bytes can exceed the old baseline.
	delete(stored, "proxy")
	tracker.observe(map[string]usageHistoryCounters{"proxy": {120, 0, 90, 0}}, nil, direct, stored)
	if tracker.total != (usageHistoryCounters{220, 0, 170, 0}) {
		t.Fatalf("return after stored total expired: total %+v, want {220 0 170 0}", tracker.total)
	}
	if len(tracker.previous) != 1 {
		t.Fatalf("previous has %d entries after return, want 1", len(tracker.previous))
	}
}

func TestUsageHistoryTrackerDropsBaselinesWithPrunedStoredTotals(t *testing.T) {
	var tracker usageHistoryTracker
	direct := func(string) bool { return false }
	const total = 2100
	const cap = 2048
	entries := make(map[string]usageHistoryCounters, total)
	stored := make(map[string]struct{}, total)
	for i := 0; i < total; i++ {
		key := fmt.Sprintf("10.0.%d.%d:1080", i/256, i%256)
		entries[key] = usageHistoryCounters{1, 0, 0, 0}
		stored[key] = struct{}{}
	}
	tracker.observe(entries, nil, direct, stored)
	if len(tracker.previous) != total || tracker.total != (usageHistoryCounters{total, 0, 0, 0}) {
		t.Fatalf("after first observation: %d entries, total %+v", len(tracker.previous), tracker.total)
	}

	// The stored totals are pruned by the retention cap; the baselines for the
	// evicted identities must go with them.
	for i := cap; i < total; i++ {
		delete(stored, fmt.Sprintf("10.0.%d.%d:1080", i/256, i%256))
	}
	tracker.observe(map[string]usageHistoryCounters{}, nil, direct, stored)
	if len(tracker.previous) != cap {
		t.Fatalf("previous has %d entries after stored-total prune, want %d", len(tracker.previous), cap)
	}
	if tracker.total != (usageHistoryCounters{total, 0, 0, 0}) {
		t.Fatalf("pruning baselines changed totals: %+v", tracker.total)
	}
}

func TestUsageHistoryTrackerKeepsLiveProxyBeforeFirstStoredTotal(t *testing.T) {
	var tracker usageHistoryTracker
	direct := func(string) bool { return false }
	stored := map[string]struct{}{}
	tracker.observe(map[string]usageHistoryCounters{"proxy": {100, 0, 0, 0}}, nil, direct, stored)
	tracker.observe(map[string]usageHistoryCounters{"proxy": {150, 0, 0, 0}}, nil, direct, stored)
	if tracker.total != (usageHistoryCounters{150, 0, 0, 0}) {
		t.Fatalf("live proxy without a stored total counted twice: %+v", tracker.total)
	}
	tracker.observe(map[string]usageHistoryCounters{}, nil, direct, stored)
	if len(tracker.previous) != 0 {
		t.Fatalf("absent proxy without a stored total left %d baseline(s)", len(tracker.previous))
	}
	tracker.observe(map[string]usageHistoryCounters{"proxy": {200, 0, 0, 0}}, nil, direct, stored)
	if tracker.total != (usageHistoryCounters{350, 0, 0, 0}) {
		t.Fatalf("new proxy after unseeded return: %+v", tracker.total)
	}
}

func TestUsageHistoryTrackerFollowsStoredIdentity(t *testing.T) {
	var tracker usageHistoryTracker
	direct := func(string) bool { return false }
	display := "proxy[3] (1.2.3.4:1080)"
	identity := "1.2.3.4:1080\x1fuser"
	stored := map[string]struct{}{display: {}}
	tracker.observe(map[string]usageHistoryCounters{display: {100, 0, 0, 0}}, map[string]string{display: identity}, direct, stored)
	tracker.observe(map[string]usageHistoryCounters{}, map[string]string{display: identity}, direct, stored)
	// The display key is not the stored-total identity, so it must not keep
	// the baseline alive after the identity's stored total is gone.
	tracker.observe(map[string]usageHistoryCounters{display: {120, 0, 0, 0}}, map[string]string{display: identity}, direct, stored)
	if tracker.total != (usageHistoryCounters{220, 0, 0, 0}) {
		t.Fatalf("identity mismatch kept stale baseline: %+v", tracker.total)
	}

	var tracker2 usageHistoryTracker
	storedIdentity := map[string]struct{}{identity: {}}
	tracker2.observe(map[string]usageHistoryCounters{display: {100, 0, 0, 0}}, map[string]string{display: identity}, direct, storedIdentity)
	tracker2.observe(map[string]usageHistoryCounters{}, map[string]string{display: identity}, direct, storedIdentity)
	tracker2.observe(map[string]usageHistoryCounters{display: {110, 0, 0, 0}}, map[string]string{display: identity}, direct, storedIdentity)
	if tracker2.total != (usageHistoryCounters{110, 0, 0, 0}) {
		t.Fatalf("identity stored total did not retain baseline: %+v", tracker2.total)
	}
}
