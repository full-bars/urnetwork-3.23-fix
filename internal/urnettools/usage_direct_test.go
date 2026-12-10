package urnettools

import (
	"encoding/json"
	"testing"
	"time"
)

func TestDirectSnapshotsMixedHistoryAndReset(t *testing.T) {
	var rows []usageSnapshot
	for _, raw := range []string{
		`{"ts":"2026-01-01T00:00:00Z","rx":500}`,
		`{"ts":"2026-01-01T01:00:00Z","direct_rx":100,"direct_tx":0,"direct_billable_rx":80,"direct_billable_tx":0}`,
		`{"ts":"2026-01-01T02:00:00Z","direct_rx":150,"direct_tx":0,"direct_billable_rx":120,"direct_billable_tx":0}`,
		`{"ts":"2026-01-01T03:00:00Z","direct_rx":0,"direct_tx":0,"direct_billable_rx":0,"direct_billable_tx":0}`,
		`{"ts":"2026-01-01T04:00:00Z","direct_rx":20,"direct_tx":0,"direct_billable_rx":10,"direct_billable_tx":0}`,
	} {
		var row usageSnapshot
		if err := json.Unmarshal([]byte(raw), &row); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	d := directSnapshots(rows)
	if len(d) != 4 {
		t.Fatalf("tracked rows: %d", len(d))
	}
	if got := usageLifetime(d); got.TotalRX != 70 || got.BillableRX != 50 {
		t.Fatalf("lifetime: %+v", got)
	}
	now := time.Date(2026, 1, 1, 4, 0, 0, 0, time.UTC)
	if got := usageWindow(d, 3*time.Hour, now); got.TotalRX != 70 || got.BillableRX != 50 {
		t.Fatalf("window: %+v", got)
	}
	if got := directSnapshots(rows[:1]); len(got) != 0 {
		t.Fatalf("untracked: %+v", got)
	}
}
