//go:build windows

package main

import "os"

// Windows refuses to remove a file that a Go writer has open, so no lock is needed.
func lockWhileWriting(*os.File) {}

func removeUnlessLocked(path string) bool {
	return os.Remove(path) == nil
}
