//go:build !darwin

package urnettools

import "testing"

// Away from macOS there is no launchd to restart the service when the parent
// exits, so the check must not decline anything.
func TestPlatformHotSwapDeclineIsNoOpAwayFromDarwinAndFreeBSD(t *testing.T) {
	if err := platformHotSwapDecline(Provider{}); err != nil {
		t.Fatalf("platformHotSwapDecline = %v, want nil", err)
	}
}

func TestHotswapDeclineReasonNamesLaunchd(t *testing.T) {
	if got := hotswapDeclineReason(ErrHotSwapLaunchd); got != "launchd" {
		t.Fatalf("hotswapDeclineReason(ErrHotSwapLaunchd) = %q, want launchd", got)
	}
	if got := hotswapDeclineReason(ErrHotSwapFreeBSD); got != "freebsd" {
		t.Fatalf("hotswapDeclineReason(ErrHotSwapFreeBSD) = %q, want freebsd", got)
	}
}
