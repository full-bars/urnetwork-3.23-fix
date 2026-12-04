//go:build windows

package main

import "golang.org/x/sys/windows"

func tryClientIdentityCleanupLock(path string) (func(), error) {
	if !pendingOverridesLockMu.TryLock() {
		return nil, nil
	}
	ptr, err := windows.UTF16PtrFromString(path + ".lock")
	if err != nil {
		pendingOverridesLockMu.Unlock()
		return nil, err
	}
	h, err := windows.CreateFile(ptr, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		pendingOverridesLockMu.Unlock()
		return nil, err
	}
	var overlapped windows.Overlapped
	err = windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &overlapped)
	if err != nil {
		windows.CloseHandle(h)
		pendingOverridesLockMu.Unlock()
		if err == windows.ERROR_LOCK_VIOLATION {
			return nil, nil
		}
		return nil, err
	}
	return func() {
		var o windows.Overlapped
		_ = windows.UnlockFileEx(h, 0, 1, 0, &o)
		_ = windows.CloseHandle(h)
		pendingOverridesLockMu.Unlock()
	}, nil
}
