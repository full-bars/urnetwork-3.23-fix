//go:build unix

package urnettools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// diagOpenLogForAccount opens the log at an absolute path for a root-run diag,
// with the rights of account's owner. The path is walked from / one component
// at a time without following symlinks. The owner must be able to search every
// directory on the way and read the file.
func diagOpenLogForAccount(path string, account *stateDirHandle) (*os.File, error) {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) || clean == "/" {
		return nil, fmt.Errorf("log path %q is not an absolute file path", path)
	}
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	const openDir = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	dir, err := unix.Open("/", openDir, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: "/", Err: err}
	}
	defer func() { unix.Close(dir) }()
	for i := 0; ; i++ {
		var st unix.Stat_t
		if err := unix.Fstat(dir, &st); err != nil {
			return nil, &os.PathError{Op: "fstat", Path: clean, Err: err}
		}
		if !accountHasAccess(uint32(st.Mode), st.Uid, st.Gid, account.uid, account.gid, 1) {
			return nil, fmt.Errorf("refusing to read %s: the provider account may not reach it: %w", clean, os.ErrPermission)
		}
		if i == len(parts)-1 {
			break
		}
		next, err := unix.Openat(dir, parts[i], openDir, 0)
		if err != nil {
			return nil, &os.PathError{Op: "open", Path: clean, Err: err}
		}
		unix.Close(dir)
		dir = next
	}
	fd, err := unix.Openat(dir, parts[len(parts)-1], unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: clean, Err: err}
	}
	return account.finishReadable(fd, clean)
}

// diagOpenOutputForAccount opens a process's output file through its
// /proc/<pid>/fd link, which must be followed. The provider account must be
// able to read the file that was opened: holding a descriptor to a file does
// not prove that.
func diagOpenOutputForAccount(fdPath string, account *stateDirHandle) (*os.File, error) {
	fd, err := unix.Open(fdPath, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: fdPath, Err: err}
	}
	return account.finishReadable(fd, fdPath)
}
