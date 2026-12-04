package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// dropFields rewrites the store the way a build without those fields would.
func dropFields(t *testing.T, path string, names ...string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	record := map[string]any{}
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		delete(record, name)
	}
	if data, err = json.Marshal(record); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

// A store from a build without a reset generation holds no reset, so the first
// write after an upgrade keeps both the saved count and the new clients.
func TestLifetimeClientsUpgradeWithoutGenerationDropsNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		drop []string
		want uint64
	}{
		{"count without generation", []string{"clients_epoch"}, 6},
		{"no client fields", []string{"clients_epoch", "unique_clients", "clients_since"}, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "lifetime.json")
			old := loadLifetimeMetrics(path)
			old.CountClients(2)
			old.Flush()
			dropFields(t, path, tc.drop...)

			lm := loadLifetimeMetrics(path)
			lm.CountClients(4)
			lm.Flush()
			if got := clientTotal(loadLifetimeMetrics(path)); got != tc.want {
				t.Fatalf("clients = %d, want %d", got, tc.want)
			}
		})
	}
}

// A clean process takes the count of an older writer when no reset is known.
func TestLifetimeClientsCleanProcessTakesOlderCount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	lm := loadLifetimeMetrics(path)
	lm.Flush()
	other := loadLifetimeMetrics(path)
	other.CountClients(9)
	other.Flush()
	dropFields(t, path, "clients_epoch")
	lm.syncTrafficEpoch()
	if got := clientTotal(lm); got != 9 {
		t.Fatalf("clients = %d, want 9", got)
	}
}

// A box that never had the old store gets no new files and no error.
func TestCleanupLeavesACleanBoxAlone(t *testing.T) {
	dir := t.TempDir()
	if removed, err := removeClientIdentityStore(dir); removed || err != nil {
		t.Fatalf("empty directory: removed=%v err=%v", removed, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("cleanup created files: %v %v", entries, err)
	}
	if removed, err := removeClientIdentityStore(filepath.Join(dir, "absent")); removed || err != nil {
		t.Fatalf("absent directory: removed=%v err=%v", removed, err)
	}
}

// After a reset, a rewrite without the generation cannot be ordered against it,
// so pending clients are dropped and the saved count stays our own.
func TestLifetimeClientsOlderWriterAfterResetDropsPending(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lifetime.json")
	lm := loadLifetimeMetrics(path)
	if err := lm.ResetClients(func() uint64 { return 0 }); err != nil {
		t.Fatal(err)
	}
	lm.CountClients(5)
	lm.Flush()
	dropFields(t, path, "clients_epoch", "unique_clients", "clients_since")
	lm.CountClients(7)
	lm.Flush()
	if got := clientTotal(loadLifetimeMetrics(path)); got != 5 {
		t.Fatalf("saved clients = %d, want 5", got)
	}
}
