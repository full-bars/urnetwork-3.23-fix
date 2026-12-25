//go:build !darwin

package urnettools

// launchdHotSwapDecline is a no-op away from macOS: there is no launchd to
// restart the service when the parent exits.
func launchdHotSwapDecline(_ Provider) error { return nil }
