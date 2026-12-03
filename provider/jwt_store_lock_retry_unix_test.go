//go:build !windows

package main

import (
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func openAndLockJWTStoreForTest(path string) (*os.File, error) {
	f, err := os.OpenFile(path+jwtLockSuffix, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func releaseAndCloseJWTStoreForTest(f *os.File) {
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	_ = f.Close()
}

// The timed acquire must give up at the shared deadline while another open
// file description holds the flock. The first attempt is unconditional and
// no later attempt may start after the deadline, so the call reports a
// timeout rather than waiting for the peer.
func TestJWTLockTimeoutHonorsTheDeadline(t *testing.T) {
	path := t.TempDir() + "/jwt_store.json"
	f, err := openAndLockJWTStoreForTest(path)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseAndCloseJWTStoreForTest(f)

	start := time.Now()
	release, err := acquireJWTStoreLockTimeout(path, 80*time.Millisecond)
	elapsed := time.Since(start)
	if err == nil {
		release()
		t.Fatal("timed flock succeeded while the lock was held")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("error = %v, want a timeout", err)
	}
	if elapsed < 60*time.Millisecond {
		t.Fatalf("gave up after %v, before the 80ms budget", elapsed)
	}
	if elapsed > time.Second {
		t.Fatalf("held for %v, far past the 80ms budget", elapsed)
	}
}

// Once the peer releases the lock inside the budget, the retry takes it.
func TestJWTLockTimeoutAcquiresWhenThePeerReleases(t *testing.T) {
	path := t.TempDir() + "/jwt_store.json"
	f, err := openAndLockJWTStoreForTest(path)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		releaseAndCloseJWTStoreForTest(f)
	}()
	release, err := acquireJWTStoreLockTimeout(path, 2*time.Second)
	if err != nil {
		t.Fatalf("acquire after the peer released: %v", err)
	}
	release()
}
