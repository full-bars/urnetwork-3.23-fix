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
	// The first attempt is unconditional; every retry must start inside the
	// deadline and its wait is capped to the time remaining.
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			wait, retry := jwtLockRetryWait(deadline, time.Now(), jwtLockRetryInterval)
			if wait > 0 {
				time.Sleep(wait)
			}
			if !retry {
				_ = f.Close()
				return nil, fmt.Errorf("timed out waiting for jwt store lock")
			}
			// The sleep can overrun: a delayed wake must not start this
			// attempt past the deadline.
			if !jwtLockRetryDue(deadline, time.Now()) {
				_ = f.Close()
				return nil, fmt.Errorf("timed out waiting for jwt store lock")
			}
		}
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
	}
}

const jwtLockSuffix = ".lock"
