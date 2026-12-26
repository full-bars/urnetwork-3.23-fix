//go:build unix

package urnettools

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

var uninstallEuid = os.Geteuid

// Pin both parents before prompting or stopping anything. A missing target
// stays a no-op even if someone creates a new tree during the stop.
func prepareUninstall(p Provider) (func(string) error, func(string) error, func(), error) {
	if uninstallEuid() != 0 {
		return os.Remove, os.RemoveAll, func() {}, nil
	}
	home := p.StateHome
	if home == "" {
		home = homeForUser(p.User)
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	var parents []func() error
	closeAll := func() {
		for _, r := range parents {
			r()
		}
	}
	pin := func(path string, state bool) (func(string) error, error) {
		noop := func(string) error { return nil }
		if path == "" {
			return noop, nil
		}
		if !safeRemoveTarget(path) || filepath.Clean(path) != path {
			return nil, fmt.Errorf("unsafe uninstall target %q", path)
		}
		parent, name := filepath.Dir(path), filepath.Base(path)
		var dir *os.Root
		var err error
		if home != "" && strings.HasPrefix(path, filepath.Clean(home)+"/") {
			// Resolve legitimate absolute as well as relative in-home links. Treat
			// the result only as a candidate relative name. OpenRoot enforces the
			// boundary again during lookup, including concurrent link changes.
			realHome, e := filepath.EvalSymlinks(home)
			if e != nil {
				return nil, e
			}
			rel, e := filepath.Rel(realHome, evalExistingPrefix(parent))
			if e != nil || !filepath.IsLocal(rel) {
				return nil, fmt.Errorf("%s escapes provider home", path)
			}
			root, e := os.OpenRoot(home)
			if e != nil {
				return nil, e
			}
			defer root.Close()
			dir, err = root.OpenRoot(rel)
		} else if state {
			return nil, fmt.Errorf("%s outside provider home %q", path, home)
		} else {
			// Custom binaries outside home have no account containment boundary.
			// Walk from / without following any account-provided link.
			return pinExternalBinary(parent, name, &parents)
		}
		if errors.Is(err, os.ErrNotExist) {
			return noop, nil
		}
		if err != nil {
			return nil, err
		}
		parents = append(parents, dir.Close)
		info, err := dir.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			return noop, nil
		}
		if err != nil {
			return nil, err
		}
		if !state && info.IsDir() {
			return nil, fmt.Errorf("binary %s is a directory", path)
		}
		return func(string) error {
			if state {
				return dir.RemoveAll(name)
			}
			return dir.Remove(name)
		}, nil
	}
	binary, err := pin(p.Binary, false)
	if err == nil {
		var state func(string) error
		state, err = pin(p.StateDir, true)
		if err == nil {
			return binary, state, closeAll, nil
		}
	}
	closeAll()
	return nil, nil, nil, err
}

func pinExternalBinary(parent, name string, parents *[]func() error) (func(string) error, error) {
	const flags = unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_RDONLY | unix.O_CLOEXEC
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return nil, err
	}
	for _, part := range strings.Split(strings.TrimPrefix(parent, "/"), "/") {
		if part == "" {
			continue
		}
		next, e := unix.Openat(fd, part, flags, 0)
		unix.Close(fd)
		if errors.Is(e, unix.ENOENT) {
			return func(string) error { return nil }, nil
		}
		if e != nil {
			return nil, fmt.Errorf("open binary parent %s: %w", parent, e)
		}
		fd = next
	}
	var st unix.Stat_t
	err = unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if err != nil || st.Mode&unix.S_IFMT == unix.S_IFDIR {
		unix.Close(fd)
		if errors.Is(err, unix.ENOENT) {
			return func(string) error { return nil }, nil
		}
		return nil, fmt.Errorf("invalid binary %s/%s: %v", parent, name, err)
	}
	*parents = append(*parents, func() error { return unix.Close(fd) })
	return func(string) error { return unix.Unlinkat(fd, name, 0) }, nil
}
