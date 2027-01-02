package urnettools

import (
	"os/exec"
	"path/filepath"
	"strings"
)

// toolSbinDirs holds the system tool directories that a normal user's PATH may
// leave out (Debian's does). ufw, getcap and others can live there.
var toolSbinDirs = []string{"/usr/sbin", "/sbin"}

// lookPathSbin is exec.LookPath that also searches toolSbinDirs.
func lookPathSbin(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err == nil || strings.Contains(name, "/") {
		return path, err
	}
	for _, dir := range toolSbinDirs {
		if found, dirErr := exec.LookPath(filepath.Join(dir, name)); dirErr == nil {
			return found, nil
		}
	}
	return "", err
}

// toolPath is the program to run for name. An unresolved name is returned
// unchanged, so that running it reports the error.
func toolPath(name string) string {
	if path, err := lookPathSbin(name); err == nil {
		return path
	}
	return name
}
