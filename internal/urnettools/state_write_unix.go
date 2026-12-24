//go:build unix

package urnettools

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// writeStateFile writes data to a file inside stateDir with O_NOFOLLOW to
// prevent symlink-following attacks. If a symlink exists at the target path,
// the write is refused rather than silently overwriting the symlink target.
// This prevents a privileged-provider-user from planting
// node_name -> /etc/shadow and having root overwrite shadow via urnet-tools set.
func writeStateFile(stateDir, name string, data []byte, perm os.FileMode) error {
	return writeStateFileOwned(stateDir, name, data, perm, "")
}

// writeStateFileOwned is writeStateFile that additionally hands the file to
// the owner of ownerDir (when non-empty) with fchown on the descriptor it
// wrote through, so a root-run write leaves a file the provider's user can
// read without a second, swappable pathname lookup.
func writeStateFileOwned(stateDir, name string, data []byte, perm os.FileMode, ownerDir string) error {
	path := filepath.Join(stateDir, name)

	// Reject if path is already a symlink (attack indicator)
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write %s: path is a symlink (possible symlink attack)", path)
	}

	// No O_TRUNC here: truncation happens only after the opened object is
	// confirmed to be a regular file. O_NONBLOCK keeps an open of a FIFO with
	// no reader from hanging (it fails with ENXIO).
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_NONBLOCK, uint32(perm))
	if err != nil {
		return fmt.Errorf("write %s: %v", path, err)
	}
	return writeThroughFd(fd, path, data, perm, func(fd int) error {
		if ownerDir == "" {
			return nil
		}
		return chownFdLikeStateOwner(ownerDir, fd)
	})
}

// writeThroughFd finishes a state-file write on a descriptor the caller just
// opened O_WRONLY|O_NONBLOCK: it verifies the OPENED object, clears the
// non-blocking flag, truncates, writes, applies perm, runs chown (fd-based,
// may be nil) and closes. It takes ownership of fd on every path. Shared by
// the pathname writer above and the dirfd-relative stateDirHandle writer so
// both enforce the same checks.
func writeThroughFd(fd int, path string, data []byte, perm os.FileMode, chown func(fd int) error) error {
	// A FIFO that DOES have a reader opens successfully; refuse it (and
	// devices, sockets, directories) rather than write state into it.
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return fmt.Errorf("fstat %s: %v", path, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		unix.Close(fd)
		return fmt.Errorf("refusing to write %s: not a regular file", path)
	}
	// A second name for the same inode means the "state file" may really be a
	// file elsewhere (a hardlink planted by the directory owner). Truncating
	// and fchown'ing it would act on that other file. fs.protected_hardlinks
	// blocks this on most kernels; do not depend on the sysctl.
	if st.Nlink > 1 {
		unix.Close(fd)
		return fmt.Errorf("refusing to write %s: file has %d hard links", path, st.Nlink)
	}
	// O_NONBLOCK was only for FIFO detection — the actual file (regular,
	// freshly created or truncated) must be written in blocking mode, or a
	// slow disk could EAGAIN mid-write. Clear it on the open fd.
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFL, unix.O_WRONLY); err != nil {
		unix.Close(fd)
		return fmt.Errorf("clear nonblock on %s: %v", path, err)
	}
	// The *os.File owns fd from here, and f.Close is its only close.
	// Closing fd directly as well double-closed it: the File's finalizer
	// later closed whatever descriptor had reused the number.
	f := os.NewFile(uintptr(fd), path)

	if err := f.Truncate(0); err != nil {
		f.Close()
		return fmt.Errorf("truncate %s: %v", path, err)
	}
	// os.File.Write loops on short writes. Chmod enforces perm on existing
	// files, where O_CREAT's mode argument is ignored.
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("write %s: %v", path, err)
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return fmt.Errorf("chmod %s: %v", path, err)
	}
	if chown != nil {
		if err := chown(int(f.Fd())); err != nil {
			f.Close()
			return fmt.Errorf("chown %s: %v", path, err)
		}
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %v", path, err)
	}
	return nil
}

// openNonblockFlag is OR-ed into an open used only to inspect a path that may
// be a FIFO: a plain O_RDONLY open of a FIFO with no writer blocks forever.
const openNonblockFlag = unix.O_NONBLOCK

// openNoFollowFlag is OR-ed into an open whose final path component must not
// be a symlink.
const openNoFollowFlag = unix.O_NOFOLLOW

// openStateFileNoFollow opens a file in stateDir with O_NOFOLLOW so a
// planted symlink cannot redirect reads or writes. Returns the open *os.File;
// callers close it. Symlink targets, directories, and permission failures all
// error. Kept next to writeStateFile because both are unix-only fd-level
// state access primitives.
func openStateFileNoFollow(stateDir, name string) (*os.File, error) {
	full := filepath.Join(stateDir, name)
	fd, err := unix.Open(full, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return finishStateRead(fd, full)
}

// finishStateRead validates an fd opened O_RDONLY|O_NONBLOCK and wraps it.
// O_NONBLOCK is what lets the open of a planted FIFO return instead of
// blocking forever on a missing writer; the fstat then rejects it. It takes
// ownership of fd on every path.
func finishStateRead(fd int, full string) (*os.File, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("fstat %s: %w", full, err)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		unix.Close(fd)
		return nil, fmt.Errorf("refusing to read %s: not a regular file (symlink, FIFO or directory)", full)
	}
	// A second name for the same inode can point at a file elsewhere that the
	// state directory's owner only shares the inode with. Root refuses it; an
	// ordinary user already reads with its own rights, so its own hard link
	// stays readable.
	if diagToolIsRoot() && stat.Nlink > 1 {
		unix.Close(fd)
		return nil, fmt.Errorf("refusing to read %s: file has %d hard links", full, stat.Nlink)
	}
	// Regular file confirmed: return it to blocking mode.
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFL, 0); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("clear nonblock on %s: %w", full, err)
	}
	return os.NewFile(uintptr(fd), full), nil
}
