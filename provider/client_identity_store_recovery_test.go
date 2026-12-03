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

func TestClientIdentityDeletedStoreAdoptsGeneration(t *testing.T) {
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
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := b.Snapshot(now.Add(time.Second)); got.Lifetime != 0 || !got.Since.Equal(now.Add(time.Second)) {
		t.Fatalf("stale clients restored: %+v", got)
	}
	b.Observe(connect.Id{2}, now.Add(2*time.Second))
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot(now.Add(2 * time.Second)).Lifetime; got != 1 {
		t.Fatalf("lifetime = %d", got)
	}
}

func TestClientIdentityRuntimeCorruptionRecovers(t *testing.T) {
	now := time.Unix(1000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "identities.json")
	tr, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	tr.Observe(connect.Id{1}, now)
	if err := tr.Reset(now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	tr.Observe(connect.Id{2}, now.Add(2*time.Second))
	if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.MaybeFlush(now.Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path + ".corrupt"); err != nil || string(b) != "broken" {
		t.Fatalf("quarantine: %q %v", b, err)
	}
	reloaded, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot(now.Add(3 * time.Second)).Lifetime; got != 1 {
		t.Fatalf("lifetime = %d", got)
	}
}

func TestClientIdentityMissingStoreWithoutGenerationRejected(t *testing.T) {
	now := time.Unix(1000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "identities.json")
	tr, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := tr.Flush(); err == nil {
		t.Fatal("missing store accepted without generation")
	}
}

func TestClientIdentityLegacyWithoutSidecarLoads(t *testing.T) {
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
	if _, err := os.Stat(path + ".generation"); !os.IsNotExist(err) {
		t.Fatalf("sidecar: %v", err)
	}
	reloaded, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot(now).Lifetime; got != 1 {
		t.Fatalf("lifetime = %d", got)
	}
}

func TestClientIdentityInterruptedResetUsesSidecar(t *testing.T) {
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
	resetAt := now.Add(time.Second)
	if err := writeClientIdentityGeneration(path, clientIdentityGeneration{ResetVersion: 1, Since: resetAt}); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.MaybeFlush(resetAt); err != nil {
		t.Fatal(err)
	}
	if got := tr.Snapshot(resetAt); got.Lifetime != 0 || !got.Since.Equal(resetAt) {
		t.Fatalf("interrupted reset: %+v", got)
	}
	reloaded, err := loadClientIdentityTracker(path, resetAt)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot(resetAt).Lifetime; got != 0 {
		t.Fatalf("restored clients: %d", got)
	}
}

func TestClientIdentityUnreadableGenerationRejectsRebuild(t *testing.T) {
	now := time.Unix(1000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "identities.json")
	tr, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".generation", []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := tr.Flush(); err == nil {
		t.Fatal("accepted invalid generation")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("store recreated: %v", err)
	}
}
