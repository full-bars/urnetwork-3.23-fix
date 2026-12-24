//go:build windows

package urnettools

import (
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/windows"
)

// acquirePendingOverridesLock obtains a blocking, exclusive inter-process
// lock on stateDir's pending_overrides.json so two concurrent `urnet-tools`
// invocations can't each read the same queue, append their own op, and let
// the last os.Rename in queuePendingOverride silently discard the other's
// update. Mirrors pending_overrides_lock_unix.go's unix.Flock(LOCK_EX)
// using LockFileEx, since Windows has no flock(2).
func acquirePendingOverridesLock(queueFile string) (func(), error) {
	release, err := acquireExclusiveLock(queueFile + ".lock")
	if err != nil {
		return nil, fmt.Errorf("pending-overrides: %w", err)
	}
	return release, nil
}

// acquireExclusiveLock obtains a blocking, exclusive inter-process lock on
// lockPath and returns a release function. Mirrors the unix build's
// unix.Flock(LOCK_EX) using LockFileEx, since Windows has no flock(2).
// Windows releases the lock when the handle closes, including on process
// death, so a crash cannot leave a stale lock behind.
func acquireExclusiveLock(lockPath string) (func(), error) {
	return acquireExclusiveLockTimeout(lockPath, 0)
}

// acquireExclusiveLockTimeout is acquireExclusiveLock that gives up after
// timeout while another holder keeps the lock. A timeout <= 0 blocks.
func acquireExclusiveLockTimeout(lockPath string, timeout time.Duration) (func(), error) {
	pathPtr, err := windows.UTF16PtrFromString(lockPath)
	if err != nil {
		return nil, fmt.Errorf("lock path %s: %w", lockPath, err)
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
		return nil, fmt.Errorf("open lock file %s: %w", lockPath, err)
	}

	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK)
	if timeout > 0 {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}
	deadline := time.Now().Add(timeout)
	for {
		var overlapped windows.Overlapped
		err := windows.LockFileEx(handle, flags, 0, 1, 0, &overlapped)
		if err == nil {
			break
		}
		if timeout <= 0 || !errors.Is(err, windows.ERROR_LOCK_VIOLATION) || time.Now().After(deadline) {
			windows.CloseHandle(handle)
			return nil, fmt.Errorf("lock %s: %w", lockPath, err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	return func() {
		var unlockOverlapped windows.Overlapped
		_ = windows.UnlockFileEx(handle, 0, 1, 0, &unlockOverlapped)
		windows.CloseHandle(handle)
	}, nil
}
