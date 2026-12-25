//go:build darwin

package urnettools

import "testing"

// Under launchd the plist's KeepAlive restarts the service when the parent
// exits, so a hotswap would kill its own successor after reporting success.
func TestPlatformHotSwapDeclineRefusesOnDarwin(t *testing.T) {
	if err := platformHotSwapDecline(Provider{}); err != ErrHotSwapLaunchd {
		t.Fatalf("platformHotSwapDecline = %v, want ErrHotSwapLaunchd", err)
	}
	if err := hotSwapPreflight(Provider{}); err != ErrHotSwapLaunchd {
		t.Fatalf("hotSwapPreflight = %v, want ErrHotSwapLaunchd", err)
	}
	if got := hotswapDeclineReason(ErrHotSwapLaunchd); got != "launchd" {
		t.Fatalf("hotswapDeclineReason(ErrHotSwapLaunchd) = %q, want launchd", got)
	}
}
