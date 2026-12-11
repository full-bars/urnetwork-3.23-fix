package main

import (
	"context"
	"errors"
	"net"
	"syscall"
)

// dialFailureClass names a dial failure without echoing the address the dialer
// was given. The underlying net error carries that address verbatim (userinfo
// and token path included) and this message reaches operator logs.
func dialFailureClass(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timed out"
	}
	return "dial error"
}
