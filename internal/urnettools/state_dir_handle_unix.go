//go:build unix

package urnettools

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// stateDirHandle is an open directory descriptor for a provider state dir (or
// a subdirectory created under one). Every operation is relative to that
// descriptor (openat, mkdirat), so once the handle is open the directory
// cannot be swapped for a symlink or another tree between operations. The
// pathname APIs it replaces (write, then chown by path) re-resolve the state
// dir on every call, and the provider user owns that directory and can
// rename it at any time.
//
// Ownership handed to files and subdirectories is the owner recorded from
// fstat on the handle itself, so there is no second pathname lookup to
// redirect either.
//
// Scope of the guarantee: the handle pins the LEAF directory. Ancestors of
// path are resolved normally when the handle is opened, so a caller that got
// path from an untrusted source must have validated the whole path (see
// stateDirInsideHome) and a swap of an ancestor between that validation and
// openStateDirHandle is not caught here.
type stateDirHandle struct {
	fd       int
	path     string // for messages only; never used to access anything
	uid, gid uint32
	// keepCreator leaves what is created here with whoever created it, and
	// skips the owner's read check. See keepCreatorOwnership.
	keepCreator bool
}

// openStateDirHandle opens path as a directory without following a symlink
// in its final component. Ancestors are still resolved normally (legitimate
// system paths are often symlinks, e.g. macOS /var).
func openStateDirHandle(path string) (*stateDirHandle, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return nil, fmt.Errorf("state dir %s is not a plain directory (symlink?): %w", path, err)
		}
		return nil, fmt.Errorf("open state dir %s: %w", path, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("fstat state dir %s: %w", path, err)
	}
	return &stateDirHandle{fd: fd, path: path, uid: st.Uid, gid: st.Gid}, nil
}

// openStateDirWithin opens path, which must lie strictly beneath root, by
// walking the components from root one openat at a time with O_NOFOLLOW.
// Every step is relative to the descriptor of the step before it, so no
// component between root and path can be swapped for a symlink or another
// tree after the walk passes it, and the result is a handle on the real leaf.
// root itself is opened normally: it is the trust anchor (the kernel-reported
// home of the process owner), and legitimate roots are often symlinked.
//
// With create, a missing component is made with mkdirat (mode 0700) and
// handed to root's owner through its descriptor, so a directory created by a
// root-run tool is usable by the unprivileged provider.
func openStateDirWithin(root, path string, create bool) (*stateDirHandle, error) {
	cleanRoot, cleanPath := filepath.Clean(root), filepath.Clean(path)
	rel, ok := strings.CutPrefix(cleanPath, cleanRoot+string(filepath.Separator))
	if !ok || rel == "" {
		return nil, fmt.Errorf("state dir %s is not beneath %s", path, root)
	}
	fd, err := unix.Open(cleanRoot, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", root, err)
	}
	var rootSt unix.Stat_t
	if err := unix.Fstat(fd, &rootSt); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("fstat %s: %w", root, err)
	}
	for _, comp := range strings.Split(rel, string(filepath.Separator)) {
		if err := checkComponent(comp); err != nil {
			unix.Close(fd)
			return nil, err
		}
		const openDir = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		next, err := unix.Openat(fd, comp, openDir, 0)
		if err != nil && create && errors.Is(err, unix.ENOENT) {
			if merr := unix.Mkdirat(fd, comp, 0o700); merr != nil && !errors.Is(merr, unix.EEXIST) {
				unix.Close(fd)
				return nil, fmt.Errorf("mkdir %s in %s: %w", comp, path, merr)
			}
			// Reopen NOFOLLOW: a directory swapped in after mkdirat is refused.
			next, err = unix.Openat(fd, comp, openDir, 0)
			if err == nil {
				var st unix.Stat_t
				if serr := unix.Fstat(next, &st); serr != nil {
					unix.Close(next)
					unix.Close(fd)
					return nil, fmt.Errorf("fstat %s: %w", comp, serr)
				}
				if st.Uid != rootSt.Uid || st.Gid != rootSt.Gid {
					if cerr := unix.Fchown(next, int(rootSt.Uid), int(rootSt.Gid)); cerr != nil {
						unix.Close(next)
						unix.Close(fd)
						return nil, fmt.Errorf("chown %s: %w", comp, cerr)
					}
				}
			}
		}
		unix.Close(fd)
		if err != nil {
			if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
				return nil, fmt.Errorf("state dir %s: component %q is not a plain directory (symlink?): %w", path, comp, err)
			}
			return nil, fmt.Errorf("open state dir %s: %w", path, err)
		}
		fd = next
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("fstat state dir %s: %w", path, err)
	}
	return &stateDirHandle{fd: fd, path: path, uid: st.Uid, gid: st.Gid}, nil
}

func (h *stateDirHandle) Close() error { return unix.Close(h.fd) }

// Path returns the pathname the handle was opened from, for messages and for
// showing the operator where files landed.
func (h *stateDirHandle) Path() string { return h.path }

// checkComponent rejects anything but a single plain path component, so a
// name can never walk out of the directory the handle pins.
func checkComponent(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') {
		return fmt.Errorf("invalid state file name %q", name)
	}
	return nil
}

// mkdirOwned creates the subdirectory name (mode 0700), fails if it already
// exists, hands it to the handle's owner through the open descriptor, and
// returns a handle on it.
func (h *stateDirHandle) mkdirOwned(name string) (*stateDirHandle, error) {
	if err := checkComponent(name); err != nil {
		return nil, err
	}
	if err := unix.Mkdirat(h.fd, name, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w", filepath.Join(h.path, name), err)
	}
	// Reopen with O_NOFOLLOW: if the fresh directory was already swapped for
	// a symlink this fails instead of following it.
	fd, err := unix.Openat(h.fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", filepath.Join(h.path, name), err)
	}
	if err := h.checkCreated(fd); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("mkdir %s: %w", filepath.Join(h.path, name), err)
	}
	if err := h.giveToOwner(fd); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("chown %s: %w", filepath.Join(h.path, name), err)
	}
	return h.child(fd, name), nil
}

// child wraps a descriptor opened beneath h with h's ownership rules.
func (h *stateDirHandle) child(fd int, name string) *stateDirHandle {
	return &stateDirHandle{fd: fd, path: filepath.Join(h.path, name), uid: h.uid, gid: h.gid, keepCreator: h.keepCreator}
}

// giveToOwner hands an open descriptor to the handle's owner.
func (h *stateDirHandle) giveToOwner(fd int) error {
	if h.keepCreator {
		return nil
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Uid == h.uid && st.Gid == h.gid {
		return nil
	}
	return unix.Fchown(fd, int(h.uid), int(h.gid))
}

// keepCreatorOwnership makes the handle leave new files and directories with
// the user who creates them. It is for a tool that runs without root, which
// cannot give files away, and for a directory outside the state directory.
func (h *stateDirHandle) keepCreatorOwnership() { h.keepCreator = true }

// checkCreated makes sure a directory root just made in a directory it does
// not give away is still root's own: another account may control the parent
// and could have replaced it before it was opened.
func (h *stateDirHandle) checkCreated(fd int) error {
	if !h.keepCreator || os.Geteuid() != 0 {
		return nil
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Uid != 0 {
		return errors.New("the new directory was replaced while it was being created")
	}
	return nil
}

// handToOwner gives the directory itself to the handle's owner.
func (h *stateDirHandle) handToOwner() error {
	if err := h.giveToOwner(h.fd); err != nil {
		return fmt.Errorf("chown %s: %w", h.path, err)
	}
	return nil
}

// createExclusive creates the new file name (mode 0600), fails if the name
// already exists in any form, and hands it to the handle's owner.
func (h *stateDirHandle) createExclusive(name string) (*os.File, error) {
	if err := checkComponent(name); err != nil {
		return nil, err
	}
	full := filepath.Join(h.path, name)
	fd, err := unix.Openat(h.fd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, &os.PathError{Op: "create", Path: full, Err: err}
	}
	if err := h.giveToOwner(fd); err != nil {
		unix.Close(fd)
		_ = unix.Unlinkat(h.fd, name, 0)
		return nil, fmt.Errorf("chown %s: %w", full, err)
	}
	return os.NewFile(uintptr(fd), full), nil
}

// unlink removes the file name from the directory.
func (h *stateDirHandle) unlink(name string) error {
	if err := checkComponent(name); err != nil {
		return err
	}
	return unix.Unlinkat(h.fd, name, 0)
}

// openDir opens the existing subdirectory name without following a symlink.
func (h *stateDirHandle) openDir(name string) (*stateDirHandle, error) {
	if err := checkComponent(name); err != nil {
		return nil, err
	}
	fd, err := unix.Openat(h.fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open directory %s: %w", filepath.Join(h.path, name), err)
	}
	return h.child(fd, name), nil
}

// list opens the directory itself for reading its entries.
func (h *stateDirHandle) list() (*os.File, error) {
	fd, err := unix.Openat(h.fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("read directory %s: %w", h.path, err)
	}
	return os.NewFile(uintptr(fd), h.path), nil
}

// openReadable opens the regular file name without following a symlink, and
// refuses a file the handle's owner could not read. A root-run tool uses it
// for files whose text ends up with that owner.
func (h *stateDirHandle) openReadable(name string) (*os.File, error) {
	if err := checkComponent(name); err != nil {
		return nil, err
	}
	fd, err := unix.Openat(h.fd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: filepath.Join(h.path, name), Err: err}
	}
	return h.finishReadable(fd, filepath.Join(h.path, name))
}

// finishReadable checks a descriptor opened O_RDONLY|O_NONBLOCK: it must be a
// regular file the handle's owner may read. It takes ownership of fd.
func (h *stateDirHandle) finishReadable(fd int, full string) (*os.File, error) {
	f, err := finishStateRead(fd, full)
	if err != nil {
		return nil, err
	}
	if h.keepCreator {
		return f, nil
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		f.Close()
		return nil, fmt.Errorf("fstat %s: %w", full, err)
	}
	if !h.mayAccess(int(f.Fd()), &st, 4) {
		f.Close()
		return nil, fmt.Errorf("refusing to read %s: the provider account may not read it: %w", full, os.ErrPermission)
	}
	return f, nil
}

// diagAccountGroups returns the primary and supplementary groups of the
// account uid, or nil when they cannot be resolved. It is a variable for tests.
var diagAccountGroups = func(uid uint32) []uint32 {
	u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10))
	if err != nil {
		return nil
	}
	ids, err := u.GroupIds()
	if err != nil {
		return nil
	}
	var groups []uint32
	for _, id := range append(ids, u.Gid) {
		n, err := strconv.ParseUint(id, 10, 32)
		if err != nil {
			return nil
		}
		groups = append(groups, uint32(n))
	}
	return groups
}

// mayAccess reports whether the handle's owner may use the open file fd that
// st describes. h.gid is the group of the state directory, which says nothing about the
// groups the owner is in, so those are looked up.
func (h *stateDirHandle) mayAccess(fd int, st *unix.Stat_t, bit uint32) bool {
	var groups []uint32
	if h.uid != 0 && st.Uid != h.uid {
		// An ACL can override the group and other bits for this account.
		// The owner of a file can always give itself the access, so its
		// own bits need no ACL.
		groups = diagAccountGroups(h.uid)
		acl, err := diagFdACL(fd)
		if err != nil {
			return false
		}
		if acl != nil {
			return diagACLGrants(acl, st.Gid, h.uid, groups, bit)
		}
	}
	return accountHasAccess(uint32(st.Mode), st.Uid, st.Gid, h.uid, groups, bit)
}

// accountHasAccess applies the file mode rules for one account: bit is 4 for
// read and 1 for directory search. nil groups means they are unknown: the
// account could be in the file's group or not, so both classes must grant the
// bit. It reads the mode bits only; mayAccess handles ACLs.
func accountHasAccess(mode, fileUID, fileGID, uid uint32, groups []uint32, bit uint32) bool {
	switch {
	case uid == 0:
		return true
	case fileUID == uid:
		return mode&(bit<<6) != 0
	case groups == nil:
		return mode&(bit<<3) != 0 && mode&bit != 0
	case slices.Contains(groups, fileGID):
		return mode&(bit<<3) != 0
	}
	return mode&bit != 0
}

// writeOwned writes data to name inside the directory and hands the file to
// the handle's owner, all through descriptors: no symlink or FIFO is followed
// or written into, a hardlinked file is refused, and ownership is applied with
// fchown on the descriptor that was written.
func (h *stateDirHandle) writeOwned(name string, data []byte, perm os.FileMode) error {
	if err := checkComponent(name); err != nil {
		return err
	}
	full := filepath.Join(h.path, name)
	fd, err := unix.Openat(h.fd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, uint32(perm.Perm()))
	if err != nil {
		return fmt.Errorf("write %s: %v", full, err)
	}
	return writeThroughFd(fd, full, data, perm, h.giveToOwner)
}

// readFile reads name from the directory without following a symlink or
// blocking on a FIFO, refusing more than max bytes.
func (h *stateDirHandle) readFile(name string, max int64) ([]byte, error) {
	if err := checkComponent(name); err != nil {
		return nil, err
	}
	full := filepath.Join(h.path, name)
	fd, err := unix.Openat(h.fd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f, err := finishStateRead(fd, full)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s exceeds the %d byte state file limit", name, max)
	}
	return b, nil
}

// rename renames oldName to newName inside the directory with renameat, so
// both names resolve against the pinned descriptor. Like rename(2) it
// replaces a symlink at newName instead of writing through it.
func (h *stateDirHandle) rename(oldName, newName string) error {
	if err := checkComponent(oldName); err != nil {
		return err
	}
	if err := checkComponent(newName); err != nil {
		return err
	}
	if err := unix.Renameat(h.fd, oldName, h.fd, newName); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", filepath.Join(h.path, oldName), newName, err)
	}
	return nil
}

// removeAll removes name and anything under it with unlinkat relative to
// descriptors, so no symlink is ever followed and a swapped ancestor cannot
// redirect the removal. A name that does not exist is not an error.
func (h *stateDirHandle) removeAll(name string) error {
	if err := checkComponent(name); err != nil {
		return err
	}
	if err := removeAllAt(h.fd, name); err != nil {
		return fmt.Errorf("remove %s: %w", filepath.Join(h.path, name), err)
	}
	return nil
}

func removeAllAt(dirfd int, name string) error {
	err := unix.Unlinkat(dirfd, name, 0)
	if err == nil || errors.Is(err, unix.ENOENT) {
		return nil
	}
	// Linux reports a directory as EISDIR, the BSDs and macOS as EPERM.
	if !errors.Is(err, unix.EISDIR) && !errors.Is(err, unix.EPERM) {
		return err
	}
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	d := os.NewFile(uintptr(fd), name)
	names, err := d.Readdirnames(-1)
	if err != nil {
		d.Close()
		return err
	}
	for _, n := range names {
		if err := removeAllAt(int(d.Fd()), n); err != nil {
			d.Close()
			return err
		}
	}
	if err := d.Close(); err != nil {
		return err
	}
	if err := unix.Unlinkat(dirfd, name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	return nil
}

// adoptOwnerOf hands this directory to the owner recorded on ref, through the
// open descriptor, and makes it the owner applied to everything created
// under this handle afterwards. Use it for a directory the tool just created
// as root inside a provider's tree: its own fstat says root, which is not the
// owner the provider's unprivileged user needs.
func (h *stateDirHandle) adoptOwnerOf(ref *stateDirHandle) error {
	if h.uid == ref.uid && h.gid == ref.gid {
		return nil
	}
	if err := unix.Fchown(h.fd, int(ref.uid), int(ref.gid)); err != nil {
		return fmt.Errorf("chown %s: %w", h.path, err)
	}
	h.uid, h.gid = ref.uid, ref.gid
	return nil
}

// lockFile opens (creating if needed) the lock file name inside the
// directory and takes an exclusive flock on it, giving up after timeout
// (<= 0 blocks). The lock file is handed to the handle's owner so the
// unprivileged provider can open it for its own merge; a chown failure is
// reported on stderr rather than failing the lock.
func (h *stateDirHandle) lockFile(name string, timeout time.Duration) (func(), error) {
	if err := checkComponent(name); err != nil {
		return nil, err
	}
	full := filepath.Join(h.path, name)
	fd, err := unix.Openat(h.fd, name, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", full, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("fstat lock file %s: %w", full, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink > 1 {
		unix.Close(fd)
		return nil, fmt.Errorf("refusing lock file %s: not a regular file with a single link", full)
	}
	if st.Uid != h.uid || st.Gid != h.gid {
		if err := unix.Fchown(fd, int(h.uid), int(h.gid)); err != nil {
			fmt.Fprintf(os.Stderr, "warn: could not hand %s to the state dir owner: %v (the provider may be unable to read it)\n", full, err)
		}
	}
	f := os.NewFile(uintptr(fd), full)
	if err := flockWithTimeout(int(f.Fd()), timeout); err != nil {
		f.Close()
		return nil, fmt.Errorf("flock %s: %w", full, err)
	}
	return func() {
		unix.Flock(int(f.Fd()), unix.LOCK_UN)
		f.Close()
	}, nil
}
