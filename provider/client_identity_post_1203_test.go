//go:build !windows

package main

import (
	"errors"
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
	// Fail the data-file write before its rename. Injecting the error keeps
	// the test independent of directory permissions, which a privileged user
	// bypasses (CAP_DAC_OVERRIDE), so a 0500 directory would not fail it.
	original := clientIdentityResetWrite
	clientIdentityResetWrite = func(string, parsedClientIdentityData) ([32]byte, error) {
		return [32]byte{}, errors.New("injected data write failure")
	}
	t.Cleanup(func() { clientIdentityResetWrite = original })
	err = tr.Reset(now.Add(time.Hour))
	clientIdentityResetWrite = original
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
