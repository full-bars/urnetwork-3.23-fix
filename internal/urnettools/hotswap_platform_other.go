//go:build !darwin

package urnettools

import "runtime"

// platformHotSwapDecline declines the handoff on the platforms whose service
// manager restarts the unit when the parent exits. On FreeBSD the rc script
// runs the provider under daemon(8), which owns the pidfile and the log
// redirection, so a handoff leaves the successor outside it.
func platformHotSwapDecline(_ Provider) error {
	if runtime.GOOS == "freebsd" {
		return ErrHotSwapFreeBSD
	}
	return nil
}
