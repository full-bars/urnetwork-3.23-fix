package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// queueTestHome points HOME at a fresh directory and returns it with the
// provider's state directory (~/.urnetwork) created, which is where the queue,
// its claimed files and provider_state.json live.
func queueTestHome(t *testing.T) (home, dir string) {
	t.Helper()
	home = withTempHome(t)
	dir = filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}
	return home, dir
}

// writeQueueFile writes the fresh queue body into dir and returns its path.
func writeQueueFile(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, controlQueueFile)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}
	return path
}

// onlyClaimPath returns the one claimed batch left in dir. It fails when there
// is none or more than one, which is itself the invariant under test: a merge
// never leaves two live claims behind.
func onlyClaimPath(t *testing.T, dir string) string {
	t.Helper()
	claims, err := listControlClaims(dir)
	if err != nil {
		t.Fatalf("list claims: %v", err)
	}
	if len(claims) != 1 {
		t.Fatalf("claimed files = %d, want 1", len(claims))
	}
	return claims[0].Path
}

// readRejectedArchive reads pending_overrides.rejected.json back as the entries
// it holds.
func readRejectedArchive(t *testing.T, dir string) []rejectedPendingOverride {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, pendingOverridesRejectedFile))
	if err != nil {
		t.Fatalf("read rejected archive: %v", err)
	}
	var recorded []rejectedPendingOverride
	if err := json.Unmarshal(data, &recorded); err != nil {
		t.Fatalf("parse rejected archive: %v", err)
	}
	return recorded
}
