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

func TestClientIdentityDeletedStoreRejectsStalePeerRebuild(t *testing.T) {
	now := time.Unix(1000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "identities.json")
	a, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	b, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	b.Observe(connect.Id{1}, now)
	if err := a.Reset(now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := b.Flush(); err == nil {
		t.Fatal("stale peer rebuilt a deleted store")
	}
	if err := b.Reset(now.Add(time.Minute)); err == nil {
		t.Fatal("reset recreated a deleted store")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("store recreated: %v", err)
	}
}
