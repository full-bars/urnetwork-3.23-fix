package main

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// Reset publishes the generation sidecar before it writes the store. When the
// store's rename commits but its directory sync fails, the reset is returned as
// an error with the in-memory half applied, and the durability step that failed
// is never retried: no delta is left to merge, so the next flush finds nothing
// to write and declares the same bytes durable. The retry must be armed here
// exactly as it is after a flush.
func TestClientIdentityResetDirectorySyncFailureIsRetried(t *testing.T) {
	t0 := time.Unix(2000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "clients.json")
	tr, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}

	original := clientIdentitySyncDir
	syncCalls := 0
	clientIdentitySyncDir = func(dir string) error {
		syncCalls++
		if syncCalls == 2 {
			// Call one is the generation sidecar, which must land. Call two is
			// the store write this test fails.
			return errors.New("directory sync failed")
		}
		return original(dir)
	}
	t.Cleanup(func() { clientIdentitySyncDir = original })

	err = tr.Reset(t0.Add(time.Minute))
	var syncErr *clientIdentityDirectorySyncError
	if !errors.As(err, &syncErr) {
		t.Fatalf("reset store write = %v, want a directory sync error", err)
	}
	if syncCalls != 2 {
		t.Fatalf("directory sync calls during the reset = %d, want the sidecar and the failed store write", syncCalls)
	}
	if !tr.syncUncertain {
		t.Fatal("the reset's failed directory sync did not arm the retry")
	}

	// A flush with nothing new to merge must still finish the durability step
	// the reset left undone.
	if err := tr.Flush(); err != nil {
		t.Fatalf("retry flush: %v", err)
	}
	if syncCalls != 3 {
		t.Fatalf("directory sync calls after the retry flush = %d, want the retry", syncCalls)
	}
	if tr.syncUncertain {
		t.Fatal("the retry flush left the store uncertain")
	}
}
