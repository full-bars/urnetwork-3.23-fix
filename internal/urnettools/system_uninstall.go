package urnettools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// systemUninstallRun is a variable for tests.
var systemUninstallRun = execWithTimeout

// removeRootSystemService removes what the installer's --system step left, when
// root uninstalls that provider. Without root the uninstall request does it.
// Only unit files that carry the installer's marker are touched.
func removeRootSystemService(p Provider) {
	if systemServiceEUID() != 0 || !systemServiceOwnedBy(p.Unit, p.User) {
		return
	}
	paths, _ := filepath.Glob(filepath.Join(systemUnitDir, "urnetwork-*.path"))
	var remove, requests []string
	for _, path := range paths {
		name := filepath.Base(path)
		text, ok := markedSystemFile(name)
		if !ok {
			continue
		}
		if out, err := systemUninstallRun(systemRequestTimeout, "systemctl", "disable", "--now", name); err != nil {
			fmt.Fprintf(os.Stderr, "uninstall: warning: could not disable %s: %v (%s)\n", name, err, strings.TrimSpace(string(out)))
		}
		if file := unitValue(text, "PathChanged"); file != "" {
			requests = append(requests, file)
		}
		remove = append(remove, path)
		service := strings.TrimSuffix(name, ".path") + ".service"
		if _, ok := markedSystemFile(service); ok {
			remove = append(remove, filepath.Join(systemUnitDir, service))
		}
	}
	remove = append(remove, filepath.Join(systemUnitDir, systemServiceUnit))
	for _, file := range append(remove, requests...) {
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "uninstall: warning: could not remove %s: %v\n", file, err)
		}
	}
	// only when empty: nothing else in that directory is ours to delete
	for _, file := range requests {
		_ = os.Remove(filepath.Dir(file))
	}
	if _, err := systemUninstallRun(systemRequestTimeout, "systemctl", "daemon-reload"); err != nil {
		fmt.Fprintf(os.Stderr, "uninstall: warning: systemctl daemon-reload failed: %v\n", err)
	}
	// the cleanup of the update timer that may follow still sees a --system install
	systemServiceRemoved = true
}
