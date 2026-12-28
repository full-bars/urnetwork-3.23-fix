//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// openFleetPayoutWalletFile opens payout-wallet.json beneath stateDir without
// following links or reparse points. Windows has no openat, so the path is
// checked with Lstat and the opened handle is verified as the same regular file.
func openFleetPayoutWalletFile(stateDir string) (*os.File, error) {
	dir := filepath.Join(stateDir, providerFleetStateDirName)
	full := filepath.Join(dir, providerFleetPayoutWalletFile)
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &os.PathError{Op: "open", Path: dir, Err: os.ErrNotExist}
		}
		return nil, err
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return nil, fmt.Errorf("refusing payout wallet check %s: parent is not a plain directory", full)
	}
	before, err := os.Lstat(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &os.PathError{Op: "open", Path: full, Err: os.ErrNotExist}
		}
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing payout wallet check %s: not a regular file", full)
	}
	file, err := os.Open(full)
	if err != nil {
		return nil, err
	}
	after, err := file.Stat()
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(before, after) {
		file.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("refusing payout wallet check %s: target changed while opening", full)
	}
	if after.Mode().Perm()&0077 != 0 {
		_ = file.Chmod(0600)
	}
	return file, nil
}
