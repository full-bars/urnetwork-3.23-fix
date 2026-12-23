package main

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A save of extender_directory.json that is killed leaves its temporary file
// behind, tens of megabytes each. The sweep removes only a file that passes two
// checks. No writer holds its lock (this build locks the file while it writes, and
// the kernel drops the lock when the writer dies). It was also last written more
// than extenderDirectoryOrphanAge ago, which covers writers that take no lock
// (older builds still running during a hot swap) and the instants before the lock
// is taken and after the file is closed.
const extenderDirectoryOrphanAge = time.Hour

func sweepExtenderDirectoryOrphans(dir string, now time.Time) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), extenderDirectoryFileName+".")
		if !ok {
			continue
		}
		digits, ok := strings.CutSuffix(suffix, ".tmp")
		if !ok || digits == "" || strings.Trim(digits, "0123456789") != "" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) < extenderDirectoryOrphanAge {
			continue
		}
		if removeUnlessLocked(path) {
			removed++
		}
	}
	return removed
}

// sweepProviderExtenderDirectoryOrphans runs the sweep on the provider state directory.
func sweepProviderExtenderDirectoryOrphans() {
	path, err := providerStatePath(extenderDirectoryFileName)
	if err != nil {
		return
	}
	if n := sweepExtenderDirectoryOrphans(filepath.Dir(path), time.Now()); n > 0 {
		tlog("🌉 [extender] removed %d temporary directory files that an interrupted save left behind\n", n)
	}
}
