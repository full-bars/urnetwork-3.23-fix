//go:build linux

package urnettools

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// recoverDeletedBinary restores a deleted-but-running provider binary from the
// process's /proc/<pid>/exe symlink. The kernel keeps the image inode open for
// the lifetime of the process even after the on-disk file was removed, so the
// symlink still yields the exact bytes the process is executing.
//
// Hard guard: the symlink target (minus the kernel's " (deleted)" marker) must
// equal the requested binary path exactly. Otherwise the process no longer
// corresponds to `binary` (PID reused, path drifted) and we refuse to recreate
// a file we might not own, rather than clobber a path that belongs to a
// different binary.
//
// The write is atomic (copy to a temp sibling, then rename) so an in-flight
// update installing a fresh binary at the same path can never be truncated by
// a half-written recovery. Root writes the file with the rights of the account
// that owns the directory, so the provider keeps reading/exec'ing its own binary.
func recoverDeletedBinary(binary string, pid int, user string) error {
	procExe := "/proc/" + strconv.Itoa(pid) + "/exe"
	target, err := os.Readlink(procExe)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", procExe, err)
	}
	if resolved := strings.TrimSuffix(target, " (deleted)"); resolved != binary {
		return fmt.Errorf("/proc/%d/exe resolves to %q, expected %q — refusing to recover", pid, resolved, binary)
	}

	in, err := os.Open(procExe)
	if err != nil {
		return fmt.Errorf("open %s: %w", procExe, err)
	}
	defer in.Close()

	account := accountForDir(filepath.Dir(binary), user)
	if os.Geteuid() == 0 && user == "root" && !uninstallProviderBuild(in) {
		return fmt.Errorf("refusing to recover %s: the running image is not a provider build", binary)
	}
	if os.Geteuid() == 0 && user != "root" {
		if account == nil && lookupFileAccount(user) == nil && !rootControlsDir(filepath.Dir(binary), nil) {
			return fmt.Errorf("refusing to recover %s: the account that runs it has no name on this system", binary)
		}
		if err := checkRecoverSource(in, account); err != nil {
			return fmt.Errorf("refusing to recover %s: %w", binary, err)
		}
	}
	return account.run(func() error { return writeRecovered(in, procExe, binary) })
}

// checkRecoverSource decides whether root may copy a running image to disk. In
// a directory only root can change, the image must be root's own provider
// build. Elsewhere it must belong to the owner of the directory, or be a provider
// build of root that the owner may read. The path comes from the process, so the
// account that runs it could name a missing file in the home of another account.
func checkRecoverSource(in *os.File, account *fileAccount) error {
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("the owner of the running image is unknown")
	}
	if account == nil {
		if st.Uid != 0 || !uninstallProviderBuild(in) {
			return fmt.Errorf("the running image is not a provider that root installed")
		}
		return nil
	}
	if int(st.Uid) == account.uid {
		return nil
	}
	if st.Uid != 0 || fi.Mode().Perm()&0o004 == 0 || !uninstallProviderBuild(in) {
		return fmt.Errorf("the running image does not belong to uid %d, the owner of the directory", account.uid)
	}
	return nil
}

// writeRecovered copies the running image to a temp file and moves it to binary.
func writeRecovered(in *os.File, procExe, binary string) error {
	// If the provider process exits mid-copy, /proc/<pid>/exe yields a
	// TRUNCATED image. fstat the open handle for its real size and require a
	// full read; a short, non-zero copy would otherwise pass the n==0 check and
	// install a corrupt executable.
	want := int64(-1)
	if fi, serr := in.Stat(); serr == nil {
		want = fi.Size()
	}

	// Unique temp sibling in the same directory (atomic rename must stay on
	// one filesystem). CreateTemp keeps the name collision-free even if two
	// providerSubcommand calls race for the same provider;
	// OpenFile(O_TRUNC) on a PID-derived name could truncate a peer's in-flight
	// copy. Mode 0600 until the final Chmod(0o755) below.
	tmp := ""
	if out, err := os.CreateTemp(filepath.Dir(binary), filepath.Base(binary)+".recover-*"); err != nil {
		return fmt.Errorf("create temp for %s: %w", binary, err)
	} else {
		tmp = out.Name()
		if n, copyErr := io.Copy(out, in); copyErr != nil {
			out.Close()
			_ = os.Remove(tmp)
			return fmt.Errorf("copy binary from %s: %v", procExe, copyErr)
		} else if n == 0 {
			out.Close()
			_ = os.Remove(tmp)
			return fmt.Errorf("recovered binary is empty (source %s gave 0 bytes)", procExe)
		} else if want > 0 && int64(n) != want {
			out.Close()
			_ = os.Remove(tmp)
			return fmt.Errorf("recovered binary truncated during copy (got %d bytes, expected %d from %s)", n, want, procExe)
		}
		// The mode goes on the HELD descriptor, not by path after the close: a
		// path-based chmod lets the directory's owner swap tmp for a symlink
		// in between. fchmod acts on the inode that was just written.
		if err := out.Chmod(0o755); err != nil {
			out.Close()
			_ = os.Remove(tmp)
			return fmt.Errorf("chmod %s: %w", tmp, err)
		}
		if closeErr := out.Close(); closeErr != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("close %s: %v", tmp, closeErr)
		}
	}
	// Belt-and-braces: confirm the recovered bytes are a valid executable for
	// this platform before installing (catches a truncated/corrupt image the
	// size check or the process-exit race could slip through).
	if !isRecognizedExecutable(tmp) {
		_ = os.Remove(tmp)
		return fmt.Errorf("recovered binary is not a valid %s executable — refusing to install", runtime.GOOS)
	}

	if err := installRecovered(tmp, binary); err != nil {
		return fmt.Errorf("install recovered binary: %w", err)
	}

	return nil
}

// lookupUserIDs resolves a user's numeric uid/gid via `id`, mirroring the
// existing pattern used by the update install path.
func lookupUserIDs(user string) (int, int, error) {
	uidOut, err := exec.Command("id", "-u", user).Output()
	if err != nil {
		return 0, 0, fmt.Errorf("id -u %s: %w", user, err)
	}
	gidOut, err := exec.Command("id", "-g", user).Output()
	if err != nil {
		return 0, 0, fmt.Errorf("id -g %s: %w", user, err)
	}
	uid, err := strconv.Atoi(strings.TrimSpace(string(uidOut)))
	if err != nil {
		return 0, 0, fmt.Errorf("parse uid for %s: %w", user, err)
	}
	gid, err := strconv.Atoi(strings.TrimSpace(string(gidOut)))
	if err != nil {
		return 0, 0, fmt.Errorf("parse gid for %s: %w", user, err)
	}
	return uid, gid, nil
}
