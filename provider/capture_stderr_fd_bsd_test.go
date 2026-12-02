//go:build darwin || freebsd

package main

import "syscall"

func duplicateFD(oldfd, newfd int) error {
	return syscall.Dup2(oldfd, newfd)
}

func saveFD(fd int) (int, error) {
	return syscall.Dup(fd)
}

func closeFD(fd int) {
	_ = syscall.Close(fd)
}

const stderrFDRedirectSupported = true
