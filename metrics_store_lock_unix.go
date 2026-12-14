//go:build !windows && !wasm

package connect

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// metrics_store_lock_unix.go is the Unix arm of the counter store's
// inter-process lock. During a HotSwap the draining parent and the promoted
// child both write the same store, so every read-merge-write sequence runs
// under this lock. It is a non-blocking flock on a sidecar file: a contended
// writer leaves the save to its next attempt instead of queueing, and the
// final save retries a bounded time (FlushMetricsCounters).
//
// The lock lives beside the store (path+".lock") so the atomic rename that
// replaces the store never invalidates it, and the kernel releases it when the
// holder dies, so there is no stale-lock case to handle.

// metricsStoreLockSuffix is appended to the store path to name the lock file.
const metricsStoreLockSuffix = ".lock"

// tryMetricsStoreLock takes an exclusive lock on the store's sidecar file and
// reports errMetricsCountersBusy-worthy failure when another process holds it.
func tryMetricsStoreLock(path string) (func(), error) {
	f, err := os.OpenFile(path+metricsStoreLockSuffix, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open metrics store lock: %w", err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, fmt.Errorf("%w: %w", errMetricsCountersBusy, err)
		}
		return nil, fmt.Errorf("lock metrics store: %w", err)
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, nil
}
