//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// openFleetPayoutWalletFile opens payout-wallet.json beneath stateDir without
// following links in the fleet-binding directory or the file itself. The open
// descriptor is checked to be a regular file before its permissions are fixed,
// so a symlink or FIFO is never read, chmod'ed or otherwise touched.
func openFleetPayoutWalletFile(stateDir string) (*os.File, error) {
	full := filepath.Join(stateDir, providerFleetStateDirName, providerFleetPayoutWalletFile)
	root, err := unix.Open(stateDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, &os.PathError{Op: "open", Path: filepath.Join(stateDir, providerFleetStateDirName), Err: os.ErrNotExist}
		}
		return nil, &os.PathError{Op: "open", Path: stateDir, Err: err}
	}
	defer unix.Close(root)
	bindingDir, err := unix.Openat(root, providerFleetStateDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, &os.PathError{Op: "open", Path: filepath.Join(stateDir, providerFleetStateDirName), Err: os.ErrNotExist}
		}
		return nil, fmt.Errorf("open %s: %w", filepath.Join(stateDir, providerFleetStateDirName), err)
	}
	defer unix.Close(bindingDir)
	fd, err := unix.Openat(bindingDir, providerFleetPayoutWalletFile, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, &os.PathError{Op: "open", Path: full, Err: os.ErrNotExist}
		}
		return nil, &os.PathError{Op: "open", Path: full, Err: err}
	}
	file := os.NewFile(uintptr(fd), full)
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("refusing payout wallet check %s: not a regular file", full)
	}
	if info.Mode().Perm()&0077 != 0 {
		_ = file.Chmod(0600)
	}
	return file, nil
}
