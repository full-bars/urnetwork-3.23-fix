//go:build !windows

package main

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// clientIdentityLockGate is nil on Unix: flock locks ride on the open file
// description, so two opens of one lock file already conflict in this process.
var clientIdentityLockGate fleetLockGate

// providerFleetPinLockGate is nil on Unix for the same reason. It is a
// separate gate from clientIdentityLockGate so the pin lock never nests the
// fleet store lock's process mutex.
var providerFleetPinLockGate fleetLockGate

func tryFlockFileLock(lockPath string) (func(), bool, error) {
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
	return func() { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN); _ = f.Close() }, true, nil
}

func tryClientIdentityCleanupLock(path string) (func(), error) {
	return tryFileLockWithGate(clientIdentityLockGate, path+".lock", tryFlockFileLock)
}

// tryProviderFleetPinLock takes the fleet pin lock on lockPath with
// synchronization independent of tryClientIdentityCleanupLock.
func tryProviderFleetPinLock(lockPath string) (func(), error) {
	return tryFileLockWithGate(providerFleetPinLockGate, lockPath, tryFlockFileLock)
}
