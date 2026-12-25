//go:build !darwin

package urnettools

import (
	"errors"
	"os"
	"strings"
	"testing"
)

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
	if strings.Contains(ErrHotSwapLaunchd.Error(), "uses a service restart") {
		t.Fatalf("ErrHotSwapLaunchd falsely promises an automatic service restart: %q", ErrHotSwapLaunchd.Error())
	}
	if got := hotswapDeclineReason(ErrHotSwapFreeBSD); got != "freebsd" {
		t.Fatalf("hotswapDeclineReason(ErrHotSwapFreeBSD) = %q, want freebsd", got)
	}
}

// A direct `urnet-tools hotswap` declined by platformHotSwapDecline must not
// leave a restart reason marker behind for the next ordinary start.
func TestExecuteHotSwapPlatformDeclineLeavesNoRestartMarker(t *testing.T) {
	dir := t.TempDir()
	prev := platformHotSwapDeclineFunc
	platformHotSwapDeclineFunc = func(Provider) error { return ErrHotSwapFreeBSD }
	t.Cleanup(func() { platformHotSwapDeclineFunc = prev })

	p := Provider{Running: true, PID: 12345, StateDir: dir, StateHome: dir}
	err := executeHotSwap(p, true, false)
	if !errors.Is(err, ErrHotSwapFreeBSD) {
		t.Fatalf("executeHotSwap err = %v, want ErrHotSwapFreeBSD", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("declined hotswap wrote state files: %v", entries)
	}
}
