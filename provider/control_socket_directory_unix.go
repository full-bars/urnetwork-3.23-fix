//go:build !windows

package main

import (
	"os"
	"syscall"
)

// Protect the socket from other users before it is created. Leave a
// directory owned by another user alone, as in shared container setups.
func secureControlSocketDirectory(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if ok && stat.Uid == uint32(os.Geteuid()) {
		return os.Chmod(path, 0700)
	}
	return nil
}
