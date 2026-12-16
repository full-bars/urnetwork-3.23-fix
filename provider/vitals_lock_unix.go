//go:build !windows

package main

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// tryVitalsWriterLock tries to take the exclusive vitals writer lock on
// lockPath without blocking, mirroring client_identity_cleanup_lock_unix.go.
// flock locks ride on the open file description, so a second open in the
// same process conflicts too, and the kernel releases the lock when the
// holder dies however it dies (crash included) - no stale lock, and no
// dependence on the holder's pid, which containers do not share anyway.
// acquired=false with err=nil means another process holds it.
func tryVitalsWriterLock(lockPath string) (release func(), acquired bool, err error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, false, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, true, nil
}
