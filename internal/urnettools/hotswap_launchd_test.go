//go:build !darwin

package urnettools

import "testing"

// Away from macOS there is no launchd to restart the service when the parent
// exits, so the check must not decline anything.
func TestLaunchdHotSwapDeclineIsNoOpAwayFromDarwin(t *testing.T) {
	if err := launchdHotSwapDecline(Provider{}); err != nil {
		t.Fatalf("launchdHotSwapDecline = %v, want nil", err)
	}
}

func TestHotswapDeclineReasonNamesLaunchd(t *testing.T) {
	if got := hotswapDeclineReason(ErrHotSwapLaunchd); got != "launchd" {
		t.Fatalf("hotswapDeclineReason(ErrHotSwapLaunchd) = %q, want launchd", got)
	}
}
