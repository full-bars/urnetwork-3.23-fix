package urnettools

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSessionUsageCardRejectsLegacyTotals(t *testing.T) {
	tr := &SnapshotTraffic{BillableBytes: 400, TotalBytes: 1600}
	if _, ok := sessionUsageCard(tr, false); ok {
		t.Fatal("legacy counters used for session")
	}
	tr.BillableBytes, tr.TotalBytes = 3, 7
	tr.DirectSession = &SessionBytes{Billable: 1, Total: 2}
	for _, direct := range []bool{true, false} {
		got, ok := sessionUsageCard(tr, direct)
		if !ok || direct && (got.Total() != 2 || got.Billable() != 1) || !direct && (got.Total() != 7 || got.Billable() != 3) {
			t.Fatal(got)
		}
	}
}

func TestStatusTrafficCoversIndependentPeriods(t *testing.T) {
	earlier := time.Date(2026, 10, 1, 12, 0, 0, 0, time.Local)
	later := time.Date(2026, 12, 28, 12, 0, 0, 0, time.Local)
	tr := &SnapshotTraffic{DirectSession: &SessionBytes{}, BillableBytes: 3, TotalBytes: 7, LifetimeBillableBytes: u64ptr(449 << 30), LifetimeTotalBytes: u64ptr(352 << 30), LifetimeTrafficSince: &earlier, LifetimeMovedSince: &later, LifetimeMovedSinceApprox: true}
	got := renderLiveBlock(&NodeSnapshot{Traffic: tr}, liveOpts{Width: 80}, "")
	for _, want := range []string{"total (this run)", "billable lifetime (since Oct 1)", "total lifetime (since before Dec 28)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
	if got := trafficStartLine(tr); got != "billed Oct 1  moved <Dec 28" {
		t.Fatal(got)
	}
}

func TestUsageBeforeFirstHourlyRow(t *testing.T) {
	dir := t.TempDir()
	oldFetch, oldProcesses, oldStopped := fetchSnapshotFn, discoverProcessesFn, discoverStoppedFn
	t.Cleanup(func() { fetchSnapshotFn, discoverProcessesFn, discoverStoppedFn = oldFetch, oldProcesses, oldStopped })
	discoverProcessesFn = func() []Provider { return []Provider{{StateDir: dir, Running: true}} }
	discoverStoppedFn = func([]Provider) []Provider { return nil }
	fetchSnapshotFn = func(Provider) (*NodeSnapshot, json.RawMessage, error) {
		return &NodeSnapshot{Traffic: &SnapshotTraffic{BillableBytes: 19, TotalBytes: 41, DirectSession: &SessionBytes{Billable: 7, Total: 12}}}, nil, nil
	}
	for _, tc := range []struct {
		direct bool
		want   string
	}{{true, "12 B"}, {false, "41 B"}} {
		out := captureStdout(t, func() {
			if err := cmdUsageCardsMode(nil, tc.direct); err != nil {
				t.Fatal(err)
			}
		})
		if !strings.Contains(out, "SINCE START") || !strings.Contains(out, tc.want) {
			t.Fatal(out)
		}
	}
}
