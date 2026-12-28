//go:build windows

package main

import "golang.org/x/sys/windows"

// On Windows LockFileEx excludes other processes; the per-path process gate
// orders handles within this one. Two gates, not one: the fleet pin lock must
// not share its process mutex with the fleet store lock (or any other path),
// because the pin lock's callback takes the store lock. Keying both by path
// keeps unrelated lock files independent.
var (
	clientIdentityLockGate   fleetLockGate = newPathLockGate()
	providerFleetPinLockGate fleetLockGate = newPathLockGate()
)

func tryWindowsFileLock(lockPath string) (func(), bool, error) {
	ptr, err := windows.UTF16PtrFromString(lockPath)
	if err != nil {
		return nil, false, err
	}
	h, err := windows.CreateFile(ptr, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, false, err
	}
	var overlapped windows.Overlapped
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &overlapped); err != nil {
		windows.CloseHandle(h)
		if err == windows.ERROR_LOCK_VIOLATION {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		var o windows.Overlapped
		_ = windows.UnlockFileEx(h, 0, 1, 0, &o)
		_ = windows.CloseHandle(h)
	}, true, nil
}

func tryClientIdentityCleanupLock(path string) (func(), error) {
	return tryFileLockWithGate(clientIdentityLockGate, path+".lock", tryWindowsFileLock)
}

// tryProviderFleetPinLock takes the fleet pin lock on lockPath with
// synchronization independent of tryClientIdentityCleanupLock.
func tryProviderFleetPinLock(lockPath string) (func(), error) {
	return tryFileLockWithGate(providerFleetPinLockGate, lockPath, tryWindowsFileLock)
}
