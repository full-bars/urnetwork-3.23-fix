//go:build !windows

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// lockWhileWriting marks f as in use until it is closed. A filesystem without
// flock leaves the age check as the only guard.
func lockWhileWriting(f *os.File) {
	_ = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
}

// removeUnlessLocked removes path only when its lock can be taken. Any error
// keeps the file.
func removeUnlessLocked(path string) bool {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return false
	}
	return os.Remove(path) == nil
}
