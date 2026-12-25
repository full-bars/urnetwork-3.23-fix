//go:build darwin

package urnettools

// launchdHotSwapDecline declines every hotswap on macOS. The installer's plist
// sets KeepAlive without AbandonProcessGroup, so when the retiring parent
// exits launchd kills the whole process group — the successor included — and
// starts a fresh provider. The update would already have reported success.
func launchdHotSwapDecline(_ Provider) error { return ErrHotSwapLaunchd }
