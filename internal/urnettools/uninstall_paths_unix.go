//go:build unix

package urnettools

import (
	"debug/buildinfo"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"

	"golang.org/x/sys/unix"
)

var uninstallEuid = os.Geteuid

// uninstallProviderBuild reports whether a file is a build of the provider.
// A process is discovered by its argv[0], which any user can set, so root
// checks the file itself before removing it from outside the home. The build
// information survives a rename, a custom path and -trimpath.
var uninstallProviderBuild = func(f *os.File) bool {
	info, err := buildinfo.Read(f)
	return err == nil && providerBuildInfo(info)
}

// providerBuildInfo takes any program of the provider's module except the
// tools. Root keeps its own urnet-tools, and an account can start that file
// under the provider's name.
func providerBuildInfo(info *debug.BuildInfo) bool {
	if strings.HasSuffix(info.Path, "/cmd/urnet-tools") || strings.HasSuffix(info.Path, "/cmd/urnet-docker") {
		return false
	}
	return info.Main.Path == "github.com/urnetwork/connect" || info.Main.Path == "github.com/urfoundation/sn"
}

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
	if p.StateHome == "" {
		// The macOS and FreeBSD stopped fallbacks name no home and put the
		// state under $HOME, which sudo can keep while the user reads root.
		if env, err := os.UserHomeDir(); err == nil && p.StateDir == filepath.Join(env, ".urnetwork") {
			home = env
		}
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
			if state {
				return nil, fmt.Errorf("unsafe uninstall target %q", path)
			}
			// A relative or unclean binary path (macOS ps) must not stop the
			// rest of the uninstall. It is left in place.
			return func(string) error {
				return fmt.Errorf("not an exact absolute path; remove it by hand")
			}, nil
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

// uninstallTrustedDir reports whether only root can change a directory's names.
var uninstallTrustedDir = func(st *unix.Stat_t) bool {
	return st.Uid == 0 && uint32(st.Mode)&0o022 == 0
}

// openBinaryParent opens parent one name at a time. A symlink (a moved
// /usr/local or /opt) is followed only when every directory on the whole
// resolved path is one only root can change. A missing name is ENOENT.
func openBinaryParent(parent string) (int, error) {
	fd, trusted, links, err := walkBinaryParent(parent, uninstallTrustedDir)
	if err != nil {
		return -1, err
	}
	if links > 0 && !trusted {
		unix.Close(fd)
		return -1, fmt.Errorf("symlinked path leads to a directory that others can change")
	}
	return fd, nil
}

// walkBinaryParent is the walk itself. trusted tells whether trust accepted
// every directory it passed, and links how many symlinks it followed.
func walkBinaryParent(parent string, trust func(*unix.Stat_t) bool) (fd int, trusted bool, links int, err error) {
	const flags = unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_RDONLY | unix.O_CLOEXEC
	fd, err = unix.Open("/", flags, 0)
	if err != nil {
		return -1, false, 0, err
	}
	trusted = true
	check := func() {
		var st unix.Stat_t
		trusted = trusted && unix.Fstat(fd, &st) == nil && trust(&st)
	}
	check()
	parts := strings.Split(parent, "/")
	for len(parts) > 0 {
		part := parts[0]
		parts = parts[1:]
		if part == "" || part == "." {
			continue
		}
		next, err := unix.Openat(fd, part, flags, 0)
		if err == nil {
			unix.Close(fd)
			fd = next
			check()
			continue
		}
		buf := make([]byte, 4096)
		n, linkErr := unix.Readlinkat(fd, part, buf)
		if linkErr != nil || !trusted || links >= 40 {
			unix.Close(fd)
			return -1, false, links, err
		}
		links++
		target := string(buf[:n])
		if filepath.IsAbs(target) {
			unix.Close(fd)
			if fd, err = unix.Open("/", flags, 0); err != nil {
				return -1, false, links, err
			}
		}
		parts = append(strings.Split(target, "/"), parts...)
	}
	return fd, trusted, links, nil
}

func pinExternalBinary(parent, name string, parents *[]func() error) (func(string) error, error) {
	fd, err := openBinaryParent(parent)
	if errors.Is(err, unix.ENOENT) {
		return func(string) error { return nil }, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open binary parent %s: %w", parent, err)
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
	// A symlink is followed to read it; only the link itself is removed.
	target, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	provider := false
	if err == nil {
		file := os.NewFile(uintptr(target), name)
		provider = uninstallProviderBuild(file)
		file.Close()
	}
	if !provider {
		unix.Close(fd)
		return func(string) error {
			return fmt.Errorf("not a urnetwork provider build; remove it by hand if it is")
		}, nil
	}
	*parents = append(*parents, func() error { return unix.Close(fd) })
	return func(string) error { return unix.Unlinkat(fd, name, 0) }, nil
}
