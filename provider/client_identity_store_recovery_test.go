package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// A corrupt store must not switch tracking off until the next restart: the
// file is kept for diagnosis and a fresh store takes its place.
func TestClientIdentityTrackerMovesCorruptStoreAside(t *testing.T) {
	now := time.Unix(1000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "identities.json")
	if err := os.WriteFile(path, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	tr, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatalf("corrupt store disabled tracking: %v", err)
	}
	kept, err := os.ReadFile(path + ".corrupt")
	if err != nil {
		t.Fatalf("corrupt store was not kept for diagnosis: %v", err)
	}
	if string(kept) != "invalid" {
		t.Fatalf("kept bytes = %q, want the original file", kept)
	}
	tr.Observe(connect.Id{1}, now)
	if err := tr.Flush(); err != nil {
		t.Fatalf("flush of the fresh store: %v", err)
	}
	reloaded, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatalf("reload of the fresh store: %v", err)
	}
	if got := reloaded.Snapshot(now).Lifetime; got != 1 {
		t.Fatalf("fresh store lifetime = %d, want 1", got)
	}
}

// A store deleted while the provider runs must be rebuilt from memory rather
// than failing every flush and reset until the next restart.
func TestClientIdentityTrackerRecoversFromMissingStore(t *testing.T) {
	now := time.Unix(1000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "identities.json")
	tr, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	tr.Observe(connect.Id{1}, now)
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := tr.Flush(); err != nil {
		t.Fatalf("flush after the store was deleted: %v", err)
	}
	reloaded, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatalf("reload after rebuild: %v", err)
	}
	if got := reloaded.Snapshot(now).Lifetime; got != 1 {
		t.Fatalf("rebuilt store lifetime = %d, want 1", got)
	}
	if reloaded.saltHex != tr.saltHex {
		t.Fatal("rebuilt store changed the salt, so digests no longer match")
	}

	// The same recovery must cover a reset, not only a flush.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := tr.Reset(now.Add(time.Minute)); err != nil {
		t.Fatalf("reset after the store was deleted: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("reset did not recreate the store: %v", err)
	}
	afterReset, err := loadClientIdentityTracker(path, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if got := afterReset.Snapshot(now.Add(time.Minute)).Lifetime; got != 0 {
		t.Fatalf("lifetime after reset = %d, want 0", got)
	}
}
