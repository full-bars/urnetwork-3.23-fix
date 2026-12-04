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
	tmp := filepath.Join(dir, ".client-identities-active")
	if err := os.WriteFile(tmp, []byte("active"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := removeClientIdentityStore(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("active temp removed: %v", err)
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

}
