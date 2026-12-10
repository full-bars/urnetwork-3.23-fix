package urnettools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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

func TestUsageDirectCommandOutput(t *testing.T) {
	dir := t.TempDir()
	originalProcesses, originalStopped := discoverProcessesFn, discoverStoppedFn
	discoverProcessesFn = func() []Provider { return []Provider{{StateDir: dir}} }
	discoverStoppedFn = func([]Provider) []Provider { return nil }
	t.Cleanup(func() { discoverProcessesFn, discoverStoppedFn = originalProcesses, originalStopped })
	path := filepath.Join(dir, "usage_history.jsonl")
	old := `{"ts":"2026-01-01T00:00:00Z","rx":500}` + "\n"
	if err := os.WriteFile(path, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() {
		if err := cmdUsage([]string{"direct"}); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "Direct tracking starts with this provider version") {
		t.Fatalf("empty output: %s", out)
	}
	tracked := `{"ts":"2026-01-01T01:00:00Z","direct_rx":0,"direct_tx":0,"direct_billable_rx":0,"direct_billable_tx":0}` + "\n" + `{"ts":"2026-01-01T02:00:00Z","direct_rx":30,"direct_tx":0,"direct_billable_rx":20,"direct_billable_tx":0}` + "\n"
	if err := os.WriteFile(path, []byte(old+tracked), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"direct"}, "Direct usage tracked since 2026-01-01T01:00:00Z"},
		{nil, "Of which direct since 2026-01-01T01:00:00Z: billable 20 B, total 30 B"},
		{[]string{"direct", "graph", "day"}, "Direct usage tracked since 2026-01-01T01:00:00Z"},
	} {
		out := captureStdout(t, func() {
			if err := cmdUsage(tc.args); err != nil {
				t.Fatal(err)
			}
		})
		if !strings.Contains(out, tc.want) {
			t.Errorf("args %v: %s", tc.args, out)
		}
	}
}
