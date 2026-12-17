package urnettools

import (
	"os"
	"runtime"
	"time"
)

// LatestRelease is the newest stable release of this fork, as the provider's
// own release check reads it. It shares the update command's feed and short
// cache, and it never installs anything.
type LatestRelease struct {
	Tag string
	// PublishedAt is zero when the feed did not say.
	PublishedAt time.Time
}

// LatestStableRelease reads the release feed that update installs from.
func LatestStableRelease() (LatestRelease, error) {
	info, err := latestRelease()
	if err != nil {
		return LatestRelease{}, err
	}
	return LatestRelease{Tag: info.Tag, PublishedAt: info.PublishedAt}, nil
}

// CompareReleaseTags returns +1, -1 or 0 as a is newer than, older than or
// the same release as b.
func CompareReleaseTags(a, b string) int {
	return compareVersionTags(a, b)
}

// RunningPackageManagerCommand is the command that updates this executable
// when a package manager owns it, and "" when none does.
func RunningPackageManagerCommand() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if manager := findPackageManager(exe, runtime.GOOS); manager != nil {
		return manager.command
	}
	return ""
}
