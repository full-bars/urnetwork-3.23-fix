//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestIdentityPostResetBeforeRenameRetry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "identity.json")
	now := time.Unix(1000000, 0)
	tr, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	tr.Observe(connect.Id{1}, now)
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}
	original := clientIdentitySyncDir
	clientIdentitySyncDir = func(p string) error {
		if err := original(p); err != nil {
			return err
		}
		return os.Chmod(dir, 0500)
	}
	t.Cleanup(func() { clientIdentitySyncDir = original; _ = os.Chmod(dir, 0700) })
	err = tr.Reset(now.Add(time.Hour))
	clientIdentitySyncDir = original
	if e := os.Chmod(dir, 0700); e != nil {
		t.Fatal(e)
	}
	if err == nil {
		t.Fatal("reset unexpectedly succeeded")
	}
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}
	disk, _, err := readClientIdentityFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(disk.clients) != 0 || disk.resetVersion != 1 {
		t.Fatalf("disk retained %d clients at reset %d", len(disk.clients), disk.resetVersion)
	}
}
