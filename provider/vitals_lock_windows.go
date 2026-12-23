//go:build windows

package main

import (
	"sync"

	"golang.org/x/sys/windows"
)

// Per-lock-file in-process mutexes, held for the whole writer tenure like
// jwtLockMu in jwt_store_lock_windows.go: LockFileEx is what excludes
// another process; the mutex only orders handles within this process.
// Keyed by lock path so one directory's holder never blocks another's.
var vitalsLockMus sync.Map // string -> *sync.Mutex

// tryVitalsWriterLock tries to take the exclusive vitals writer lock on
// lockPath without blocking. Windows has no flock, so LockFileEx with
// LOCKFILE_FAIL_IMMEDIATELY on a sidecar file gives the same contract
// (mirroring client_identity_cleanup_lock_windows.go): the kernel drops
// the lock when the holder's handle closes, including on crash.
// acquired=false with err=nil means another process holds it.
func tryVitalsWriterLock(lockPath string) (release func(), acquired bool, err error) {
	muAny, _ := vitalsLockMus.LoadOrStore(lockPath, &sync.Mutex{})
	mu := muAny.(*sync.Mutex)
	if !mu.TryLock() {
		return nil, false, nil
	}
	ptr, err := windows.UTF16PtrFromString(lockPath)
	if err != nil {
		mu.Unlock()
		return nil, false, err
	}
	h, err := windows.CreateFile(ptr, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		mu.Unlock()
		return nil, false, err
	}
	var overlapped windows.Overlapped
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &overlapped); err != nil {
		windows.CloseHandle(h)
		mu.Unlock()
		if err == windows.ERROR_LOCK_VIOLATION {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		var o windows.Overlapped
		_ = windows.UnlockFileEx(h, 0, 1, 0, &o)
		_ = windows.CloseHandle(h)
		mu.Unlock()
	}, true, nil
}
