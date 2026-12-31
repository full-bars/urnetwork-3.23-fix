//go:build unix

package urnettools

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// uninstallSystemBinDir is the system-wide link directory the installer uses.
var uninstallSystemBinDir = "/usr/local/bin"

const (
	pathBlockStart = "# == urnetwork-provider start"
	pathBlockEnd   = "# == urnetwork-provider end"
)

// removeInstallLeftovers removes what the installer put outside the install
// directory: the command links that point into it and the PATH block in the
// shell startup files that names it. Links and blocks of another install stay.
func removeInstallLeftovers(p Provider) {
	if !safeRemoveTarget(p.Binary) {
		return
	}
	binDir := filepath.Dir(filepath.Clean(p.Binary))
	installDir := filepath.Dir(binDir)
	home := p.StateHome
	if home == "" {
		home = homeForUser(p.User)
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}

	ours := func(target string) bool {
		return filepath.Dir(filepath.Clean(target)) == binDir
	}
	if err := removeRootTool(binDir); err != nil {
		fmt.Fprintf(os.Stderr, "uninstall: warning: could not remove root's copy of urnet-tools: %v (remove it with sudo)\n", err)
	}
	for _, l := range toolLinks {
		dst := filepath.Join(uninstallSystemBinDir, l.name)
		if target, err := os.Readlink(dst); err == nil && ours(target) {
			if err := os.Remove(dst); err != nil {
				fmt.Fprintf(os.Stderr, "uninstall: warning: could not remove the link %s: %v (remove it with sudo)\n", dst, err)
			}
		}
	}

	if home == "" {
		return
	}
	// the home belongs to the provider account, so nothing here may leave it
	root, err := os.OpenRoot(home)
	if err != nil {
		return
	}
	defer root.Close()
	for _, l := range toolLinks {
		rel := filepath.Join(".local", "bin", l.name)
		if target, err := root.Readlink(rel); err == nil && ours(target) {
			if err := root.Remove(rel); err != nil {
				fmt.Fprintf(os.Stderr, "uninstall: warning: could not remove the link %s: %v\n", filepath.Join(home, rel), err)
			}
		}
	}
	for _, rc := range []string{".bashrc", ".profile", ".zshrc"} {
		if err := removePathBlock(root, rc, installDir); err != nil {
			fmt.Fprintf(os.Stderr, "uninstall: warning: could not edit %s: %v\n", filepath.Join(home, rc), err)
		}
	}
}

// removePathBlock cuts each installer block that names installDir. A block with
// no end line is left alone, so nothing after it is lost. The file is rewritten
// in place, which keeps its owner and mode.
func removePathBlock(root *os.Root, name string, installDir string) error {
	f, err := root.Open(name)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || 1<<20 < info.Size() {
		f.Close()
		return err
	}
	data, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		return err
	}

	lines := strings.SplitAfter(string(data), "\n")
	var kept []string
	changed := false
	for i := 0; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == pathBlockStart {
			end := slices.IndexFunc(lines[i:], func(line string) bool {
				return strings.TrimSpace(line) == pathBlockEnd
			})
			if 0 < end && strings.Contains(strings.Join(lines[i:i+end], ""), `"`+installDir+`"`) {
				i += end
				changed = true
				continue
			}
		}
		kept = append(kept, lines[i])
	}
	if !changed {
		return nil
	}
	return root.WriteFile(name, []byte(strings.Join(kept, "")), info.Mode().Perm())
}
