//go:build !darwin

package urnettools

import (
	"errors"
	"os"
	"runtime"
	"strings"
	"testing"
)

// Away from macOS the check declines only FreeBSD, whose daemon(8) rc script
// cannot adopt the successor; elsewhere it is a no-op.
func TestPlatformHotSwapDeclineIsNoOpAwayFromDarwinAndFreeBSD(t *testing.T) {
	var want error
	if runtime.GOOS == "freebsd" {
		want = ErrHotSwapFreeBSD
	}
	if err := platformHotSwapDecline(Provider{}); !errors.Is(err, want) {
		t.Fatalf("platformHotSwapDecline on %s = %v, want %v", runtime.GOOS, err, want)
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
