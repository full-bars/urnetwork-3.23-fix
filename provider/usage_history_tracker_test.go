package main

import "testing"

func TestUsageHistoryTrackerRetainsRemovedEntries(t *testing.T) {
	var tracker usageHistoryTracker
	direct := func(key string) bool { return key == "direct" }
	tracker.observe(map[string]usageHistoryCounters{"direct": {10, 20, 5, 10}, "proxy": {100, 200, 50, 100}}, direct)
	tracker.observe(map[string]usageHistoryCounters{"direct": {15, 25, 8, 12}}, direct)
	if tracker.total != (usageHistoryCounters{115, 225, 58, 112}) || tracker.direct != (usageHistoryCounters{15, 25, 8, 12}) {
		t.Fatalf("after removal: %+v", tracker)
	}
	tracker.observe(map[string]usageHistoryCounters{"direct": {2, 3, 1, 1}, "new": {7, 8, 4, 5}}, direct)
	if tracker.total != (usageHistoryCounters{124, 236, 63, 118}) || tracker.direct != (usageHistoryCounters{17, 28, 9, 13}) {
		t.Fatalf("after replacement: %+v", tracker)
	}
}

func TestUsageHistoryTrackerReappearingCounter(t *testing.T) {
	var tracker usageHistoryTracker
	direct := func(string) bool { return false }
	tracker.observe(map[string]usageHistoryCounters{"proxy": {100, 0, 80, 0}}, direct)
	tracker.observe(map[string]usageHistoryCounters{}, direct)
	tracker.observe(map[string]usageHistoryCounters{"proxy": {110, 0, 90, 0}}, direct)
	if tracker.total != (usageHistoryCounters{110, 0, 90, 0}) {
		t.Fatalf("reappearing counter counted twice: %+v", tracker.total)
	}
}
