//go:build windows

package main

import (
	"fmt"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

// On Windows there is no flock(2), so acquireJWTStoreLock uses LockFileEx
// (blocking, exclusive) on a dedicated lock file for the real inter-process
// mutex, mirroring jwt_store_lock_unix.go's unix.Flock(LOCK_EX). jwtLockMu
// stays held for the caller's entire critical section (until release()
// runs), matching that same contract on Unix — it only orders goroutines
// within this process; LockFileEx is what excludes a concurrent process
// (e.g. a HotSwap parent/candidate pair, each with its own clientJWTStore).
var jwtLockMu sync.Mutex

const jwtLockSuffix = ".lock"

func acquireJWTStoreLock(path string) (func(), error) {
	jwtLockMu.Lock()

	lockPath := path + jwtLockSuffix
	pathPtr, err := windows.UTF16PtrFromString(lockPath)
	if err != nil {
		jwtLockMu.Unlock()
		return nil, fmt.Errorf("jwt lock path: %w", err)
	}

	handle, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil,
		windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		jwtLockMu.Unlock()
		return nil, fmt.Errorf("open jwt lock file: %w", err)
	}

	// Block (no LOCKFILE_FAIL_IMMEDIATELY) until the exclusive byte-range
	// lock is available, same blocking contract as unix.Flock(LOCK_EX).
	var overlapped windows.Overlapped
	if err := windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &overlapped); err != nil {
		windows.CloseHandle(handle)
		jwtLockMu.Unlock()
		return nil, fmt.Errorf("lock jwt store: %w", err)
	}

	return func() {
		var unlockOverlapped windows.Overlapped
		_ = windows.UnlockFileEx(handle, 0, 1, 0, &unlockOverlapped)
		windows.CloseHandle(handle)
		// Do NOT os.Remove(lockPath): no other lock in the codebase removes
		// its lock file (unix jwt lock, both pending-overrides locks keep it),
		// and removing a lock file that another process has open in LockFileEx
		// can break that waiter's lock on a deleted file. The lock file's
		// presence on disk is harmless.
		jwtLockMu.Unlock()
	}, nil
}

func acquireJWTStoreLockTimeout(path string, timeout time.Duration) (func(), error) {
	deadline := time.Now().Add(timeout)
	// The first TryLock is unconditional; every retry must start inside the
	// deadline and its wait is capped to the time remaining.
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			wait, retry := jwtLockRetryWait(deadline, time.Now(), jwtLockRetryInterval)
			if wait > 0 {
				time.Sleep(wait)
			}
			if !retry {
				return nil, fmt.Errorf("timed out waiting for jwt store lock")
			}
			// The sleep can overrun: a delayed wake must not start this
			// attempt past the deadline.
			if !jwtLockRetryDue(deadline, time.Now()) {
				return nil, fmt.Errorf("timed out waiting for jwt store lock")
			}
		}
		if jwtLockMu.TryLock() {
			break
		}
	}
	// The mutex stage can consume the whole budget: do not start the
	// file-lock stage without time left for its own attempts.
	if time.Until(deadline) <= 0 {
		jwtLockMu.Unlock()
		return nil, fmt.Errorf("timed out waiting for jwt store lock")
	}
	lockPath := path + jwtLockSuffix
	pathPtr, err := windows.UTF16PtrFromString(lockPath)
	if err != nil {
		jwtLockMu.Unlock()
		return nil, fmt.Errorf("jwt lock path: %w", err)
	}
	handle, err := windows.CreateFile(pathPtr, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		jwtLockMu.Unlock()
		return nil, fmt.Errorf("open jwt lock file: %w", err)
	}
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			wait, retry := jwtLockRetryWait(deadline, time.Now(), jwtLockRetryInterval)
			if wait > 0 {
				time.Sleep(wait)
			}
			if !retry {
				_ = windows.CloseHandle(handle)
				jwtLockMu.Unlock()
				return nil, fmt.Errorf("timed out waiting for jwt store lock")
			}
			// The sleep can overrun: a delayed wake must not start this
			// attempt past the deadline.
			if !jwtLockRetryDue(deadline, time.Now()) {
				_ = windows.CloseHandle(handle)
				jwtLockMu.Unlock()
				return nil, fmt.Errorf("timed out waiting for jwt store lock")
			}
		}
		var overlapped windows.Overlapped
		err = windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &overlapped)
		if err == nil {
			return func() {
				var unlock windows.Overlapped
				_ = windows.UnlockFileEx(handle, 0, 1, 0, &unlock)
				_ = windows.CloseHandle(handle)
				jwtLockMu.Unlock()
			}, nil
		}
		if err != windows.ERROR_LOCK_VIOLATION {
			_ = windows.CloseHandle(handle)
			jwtLockMu.Unlock()
			return nil, fmt.Errorf("lock jwt store: %w", err)
		}
	}
}
