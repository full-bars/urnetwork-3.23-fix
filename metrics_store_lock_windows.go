//go:build windows

package connect

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// metrics_store_lock_windows.go is the Windows arm of the counter store's
// inter-process lock (see metrics_store_lock_unix.go). Windows has no flock;
// LockFileEx on a sidecar file gives the same non-blocking exclusive contract,
// and the lock is released when the holder exits.

// metricsStoreLockSuffix is appended to the store path to name the lock file.
const metricsStoreLockSuffix = ".lock"

// tryMetricsStoreLock takes an exclusive lock on the store's sidecar file and
// fails immediately when another process holds it.
func tryMetricsStoreLock(path string) (func(), error) {
	f, err := os.OpenFile(path+metricsStoreLockSuffix, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open metrics store lock: %w", err)
	}
	overlapped := new(windows.Overlapped)
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, overlapped); err != nil {
		_ = f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, fmt.Errorf("%w: %w", errMetricsCountersBusy, err)
		}
		return nil, fmt.Errorf("lock metrics store: %w", err)
	}
	return func() {
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, overlapped)
		_ = f.Close()
	}, nil
}
