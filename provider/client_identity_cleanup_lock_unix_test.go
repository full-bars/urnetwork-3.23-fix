//go:build !windows

package main

import (
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"testing"
)

func TestReviewCleanupDoesNotUnlinkLiveLock(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "client_identities.json.lock")
	old, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err := unix.Flock(int(old.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer unix.Flock(int(old.Fd()), unix.LOCK_UN)
	store := filepath.Join(dir, "client_identities.json")
	if err := os.WriteFile(store, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dir, ".client-identities-active")
	if err := os.WriteFile(tmp, []byte("active"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := removeClientIdentityStore(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{store, tmp} {
		if _, err := os.Stat(name); err != nil {
			t.Fatalf("active file removed: %v", err)
		}
	}
	newer, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer newer.Close()
	if err := unix.Flock(int(newer.Fd()), unix.LOCK_EX|unix.LOCK_NB); err == nil {
		unix.Flock(int(newer.Fd()), unix.LOCK_UN)
		t.Fatal("two legacy writers acquired distinct locks simultaneously")
	}

	if err := unix.Flock(int(old.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if removed, err := removeClientIdentityStore(dir); err != nil || !removed {
		t.Fatalf("retry: removed=%v err=%v", removed, err)
	}
	for _, name := range []string{store, tmp} {
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Fatalf("legacy file remains: %s: %v", name, err)
		}
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("lock removed: %v", err)
	}
}
