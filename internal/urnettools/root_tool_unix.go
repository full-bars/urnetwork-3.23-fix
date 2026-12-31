//go:build unix

package urnettools

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// Root and the provider's account both type `urnet-tools`. A link from
// /usr/local/bin into the account's home would make root run a file the account
// can change. So /usr/local/bin holds small launchers that root owns: root runs
// its own copy of the tool and the account runs the copy it can update itself.

// rootToolDir holds root's own copy of urnet-tools. OpenRC hosts use the same
// directory for the copy their cron entry runs.
var rootToolDir = "/usr/local/libexec/urnetwork"

const rootLauncherMark = "# urnet-tools launcher, written by the installer"

// rootLauncherNames are the names that start urnet-tools.
var rootLauncherNames = []string{"urnet-tools", "urtop", "urlogs"}

func shellQuoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func rootLauncher(srcDir, tool string) string {
	return `#!/bin/sh
` + rootLauncherMark + `
# Root runs its own copy. The account that owns the install runs the copy it updates.
bin=` + shellQuoteLiteral(srcDir) + `
tool=` + shellQuoteLiteral(tool) + `
if [ "$(id -u)" != 0 ] && [ -x "$bin/urnet-tools" ]; then
    if [ -w "$bin" ] || [ ! -x "$tool" ]; then tool="$bin/urnet-tools"; fi
fi
if [ ! -x "$tool" ]; then
    echo "$tool is missing. Run the provider installer again." >&2
    exit 127
fi
case "${0##*/}" in
    urtop) set -- top "$@" ;;
    urlogs) set -- logs "$@" ;;
esac
exec "$tool" "$@"
`
}

// launcherSource returns the install directory a launcher names, or "" when
// path is not one of our launchers.
func launcherSource(path string) string {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || 8192 < fi.Size() {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) < 4 || lines[1] != rootLauncherMark {
		return ""
	}
	quoted, ok := strings.CutPrefix(lines[3], "bin='")
	if !ok || !strings.HasSuffix(quoted, "'") {
		return ""
	}
	return strings.ReplaceAll(strings.TrimSuffix(quoted, "'"), `'\''`, "'")
}

// installRootTool gives root its own copy of the tool in image and writes the
// launchers. It changes nothing unless only root can change both directories.
func installRootTool(srcDir string, image *os.File) error {
	if strings.Contains(srcDir, "\n") {
		return fmt.Errorf("the install path %q has a line break", srcDir)
	}
	account := accountForDir(srcDir, "")
	for _, dir := range []string{filepath.Dir(rootToolDir), rootToolDir, uninstallSystemBinDir} {
		// The parent is checked before anything is created below it.
		if parent := filepath.Dir(dir); !rootControlsDir(parent, account) {
			return fmt.Errorf("accounts other than root can change %s", parent)
		}
		if err := os.Mkdir(dir, 0o755); err != nil && !os.IsExist(err) {
			return err
		}
		if !rootControlsDir(dir, account) {
			return fmt.Errorf("accounts other than root can change %s", dir)
		}
	}
	tool := filepath.Join(rootToolDir, "urnet-tools")
	if err := installToolCopy(image, tool); err != nil {
		return err
	}
	for _, name := range rootLauncherNames {
		dst := filepath.Join(uninstallSystemBinDir, name)
		if fi, err := os.Lstat(dst); err == nil && fi.Mode()&os.ModeSymlink == 0 && launcherSource(dst) == "" {
			continue // a real file, not ours
		}
		if err := installOpenBinary(strings.NewReader(rootLauncher(srcDir, tool)), dst); err != nil {
			return err
		}
	}
	return nil
}

// installToolCopy copies image to dst unless dst already holds the same bytes.
func installToolCopy(image *os.File, dst string) error {
	want, err := readerSHA256(image)
	if err != nil {
		return err
	}
	if cur, err := fileSHA256(dst); err == nil && cur == want {
		return nil
	}
	if _, err := image.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return installOpenBinary(image, dst)
}

// newRootToolCmd is the internal command the installer and the updater run as
// root to set up root's copy.
func newRootToolCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "__root-tool",
		Short:  "internal: give root its own copy of urnet-tools",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if os.Geteuid() != 0 {
				return fmt.Errorf("__root-tool must run as root")
			}
			if openrcServiceInstalled() {
				return fmt.Errorf("on OpenRC the installer sets up root's copy")
			}
			exe, err := toolExecutable()
			if err != nil {
				return err
			}
			srcDir := filepath.Dir(exe)
			if srcDir == rootToolDir {
				return nil
			}
			if rootControlsDir(srcDir, nil) {
				_, err := linkToolsIntoDir(uninstallSystemBinDir, srcDir)
				return err
			}
			return installRootToolFromSelf(exe)
		},
	}
}

func toolExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	return exe, nil
}

// installRootToolFromSelf copies the running program. On Linux that is the
// loaded image, whatever the path leads to by now.
func installRootToolFromSelf(exe string) error {
	image := exe
	if runtime.GOOS == "linux" {
		image = "/proc/self/exe"
	}
	f, err := os.Open(image)
	if err != nil {
		return err
	}
	defer f.Close()
	return installRootTool(filepath.Dir(exe), f)
}

// setUpRootTool replaces the /usr/local/bin links into the install of exe with
// the launchers, and keeps root's copy and the account's copy at one version.
// Hosts installed before the launchers existed get them from `update`.
func setUpRootTool(exe string) {
	if openrcServiceInstalled() {
		return
	}
	srcDir := filepath.Dir(exe)
	system := filepath.Join(uninstallSystemBinDir, "urnet-tools")
	source := launcherSource(system)
	isRoot := os.Geteuid() == 0
	if srcDir == rootToolDir {
		if isRoot && source != "" {
			refreshAccountTool(source, exe)
		}
		return
	}
	if source == "" {
		target, err := os.Readlink(system)
		if err == nil && filepath.Dir(target) == srcDir {
			source = srcDir
		} else if os.IsNotExist(err) && runtime.GOOS == "darwin" {
			source = srcDir // Linux leaves the first setup to the installer
		}
	} else if want, err := fileSHA256(exe); err == nil && source == srcDir {
		if have, err := fileSHA256(filepath.Join(rootToolDir, "urnet-tools")); err == nil && have == want {
			return
		}
	}
	if source != srcDir || rootControlsDir(srcDir, nil) {
		return
	}
	if isRoot {
		if err := installRootToolFromSelf(exe); err != nil {
			fmt.Fprintf(os.Stderr, "note: could not give root its own copy of urnet-tools: %v\n", err)
		}
		return
	}
	// Without passwordless sudo nothing changes. The next update by root does it.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, "sudo", "-n", exe, "__root-tool").Run()
}

// refreshAccountTool gives the account the tool version root just updated to.
// Both used one file before root had its own copy.
func refreshAccountTool(srcDir, tool string) {
	account := accountForDir(srcDir, "")
	if account == nil {
		return
	}
	in, err := os.Open(tool)
	if err != nil {
		return
	}
	defer in.Close()
	dst := filepath.Join(srcDir, "urnet-tools")
	if err := account.run(func() error {
		if _, err := os.Stat(dst); err != nil {
			return nil // removed install
		}
		return installToolCopy(in, dst)
	}); err != nil {
		fmt.Fprintf(os.Stderr, "note: could not update %s: %v\n", dst, err)
	}
}

// removeRootTool removes the launchers of the install in binDir, and root's
// copy with them. A launcher of another install keeps both.
func removeRootTool(binDir string) error {
	removed := false
	for _, name := range rootLauncherNames {
		dst := filepath.Join(uninstallSystemBinDir, name)
		if launcherSource(dst) != binDir {
			continue
		}
		if err := os.Remove(dst); err != nil {
			return err
		}
		removed = true
	}
	if !removed || openrcServiceInstalled() {
		return nil
	}
	for _, name := range rootLauncherNames {
		if launcherSource(filepath.Join(uninstallSystemBinDir, name)) != "" {
			return nil
		}
	}
	if err := os.Remove(filepath.Join(rootToolDir, "urnet-tools")); err != nil && !os.IsNotExist(err) {
		return err
	}
	_ = os.Remove(rootToolDir) // only when empty
	return nil
}
