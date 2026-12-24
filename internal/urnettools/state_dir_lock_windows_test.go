//go:build windows

package urnettools

import (
	"path/filepath"
	"testing"
	"time"
)

func TestExclusiveLockTimesOutWhileHeld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.lock")
	release, err := acquireExclusiveLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := acquireExclusiveLockTimeout(path, 100*time.Millisecond); err == nil {
		second()
		t.Fatal("a held lock was taken a second time")
	}
	release()
	again, err := acquireExclusiveLockTimeout(path, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("a released lock was not taken: %v", err)
	}
	again()
}
