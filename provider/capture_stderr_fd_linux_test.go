//go:build linux

package main

import "syscall"

func duplicateFD(oldfd, newfd int) error {
	return syscall.Dup3(oldfd, newfd, 0)
}

func saveFD(fd int) (int, error) {
	return syscall.Dup(fd)
}

func closeFD(fd int) {
	_ = syscall.Close(fd)
}

const stderrFDRedirectSupported = true
