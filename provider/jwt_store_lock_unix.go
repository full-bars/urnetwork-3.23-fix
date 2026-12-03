//go:build !windows

package main

import (
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// acquireJWTStoreLock obtains an exclusive inter-process lock on the JWT store
// file so that two live processes (parent + candidate) cannot interleave
// flushLocked writes that would cause stale-map overwrites (F-9).
// Returns a release function that must be called when done.
func acquireJWTStoreLock(path string) (func(), error) {
	f, err := os.OpenFile(path+jwtLockSuffix, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open jwt lock file: %w", err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("flock jwt store: %w", err)
	}
	return func() {
		unix.Flock(int(f.Fd()), unix.LOCK_UN)
		f.Close()
	}, nil
}

func acquireJWTStoreLockTimeout(path string, timeout time.Duration) (func(), error) {
	f, err := os.OpenFile(path+jwtLockSuffix, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open jwt lock file: %w", err)
	}
	deadline := time.Now().Add(timeout)
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() {
				_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if err != unix.EWOULDBLOCK && err != unix.EAGAIN {
			_ = f.Close()
			return nil, fmt.Errorf("flock jwt store: %w", err)
		}
		if time.Until(deadline) <= 0 {
			_ = f.Close()
			return nil, fmt.Errorf("timed out waiting for jwt store lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

const jwtLockSuffix = ".lock"
