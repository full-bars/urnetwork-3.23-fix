//go:build !linux && !darwin && !freebsd

package main

import "errors"

func duplicateFD(oldfd, newfd int) error {
	return errors.New("file descriptor redirect is not supported here")
}

func saveFD(fd int) (int, error) {
	return -1, errors.New("file descriptor redirect is not supported here")
}

func closeFD(fd int) {}

const stderrFDRedirectSupported = false
