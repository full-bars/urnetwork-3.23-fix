package urnettools

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// A package manager that installed a binary (Homebrew, apt, dnf, winget,
// Chocolatey) also updates it, so an update from the release feed must never
// replace a file one manages. The packages install the binary as
// urnetwork-provider and mark it with
// <prefix>/share/urnetwork-provider/managed-by, where <prefix> is the parent
// of the binary's directory (/usr for /usr/bin/urnetwork-provider, the keg for
// Homebrew, the package folder for Chocolatey's tools\ folder). The first
// non-empty line of the file is the update command. It is printed and never
// run. winget's portable installs can carry no such file, so a binary under
// winget's package folder for URnetwork.Provider is winget's. A binary with
// neither is updated as before.

// packageManagerMarkerMaxBytes bounds how much of a marker file is read.
const packageManagerMarkerMaxBytes = 4096

// wingetPackageFolder is the part of a winget portable install's path that
// names the package (%LOCALAPPDATA% or %ProgramFiles%
// \WinGet\Packages\URnetwork.Provider_<source>\), lowercased with forward
// slashes.
const wingetPackageFolder = "/winget/packages/urnetwork.provider_"

// packageManager is the package manager that manages a binary.
type packageManager struct {
	// command updates the binary, e.g. "brew upgrade urnetwork-provider"
	command string
}

// findPackageManager returns the package manager managing binary on goos, or
// nil. Symbolic links are resolved first, so the Homebrew symlink in bin/
// finds the marker in its keg.
func findPackageManager(binary string, goos string) *packageManager {
	if binary == "" {
		return nil
	}
	if resolved, err := filepath.EvalSymlinks(binary); err == nil {
		binary = resolved
	}
	prefix := filepath.Dir(filepath.Dir(binary))
	marker := filepath.Join(prefix, "share", "urnetwork-provider", "managed-by")
	if f, err := os.Open(marker); err == nil {
		data, _ := io.ReadAll(io.LimitReader(f, packageManagerMarkerMaxBytes))
		f.Close()
		for _, line := range strings.Split(string(data), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				return &packageManager{command: line}
			}
		}
	}
	if goos == "windows" && strings.Contains(strings.ToLower(strings.ReplaceAll(binary, `\`, "/")), wingetPackageFolder) {
		return &packageManager{command: "winget upgrade --id URnetwork.Provider"}
	}
	return nil
}

// errPackageManaged is returned for a binary a package manager owns.
func errPackageManaged(binary string, manager *packageManager) error {
	return fmt.Errorf("%s is managed by its package manager and is not replaced here; update it with: %s", binary, manager.command)
}

// managedProvider is a provider whose binary a package manager owns.
type managedProvider struct {
	provider Provider
	manager  *packageManager
}

// splitPackageManaged separates the providers whose binary a package manager
// owns from the rest.
func splitPackageManaged(providers []Provider, goos string) (free []Provider, managed []managedProvider) {
	for _, p := range providers {
		if manager := findPackageManager(p.Binary, goos); manager != nil {
			managed = append(managed, managedProvider{provider: p, manager: manager})
			continue
		}
		free = append(free, p)
	}
	return free, managed
}
