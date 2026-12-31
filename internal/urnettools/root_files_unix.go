//go:build unix

package urnettools

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Root updates providers that live in another account's home. That account can
// rename, link or replace anything there at any moment, and a process it owns
// can even show a path it has no access to (/proc/<pid>/exe is read inside that
// process's own mount namespace). A check on a path followed by a use of the
// path is therefore never enough. For such a directory root takes on the
// account's own rights for the file steps, and the kernel refuses the rest.

// pinnedAccount starts an account name that was settled by an earlier check. It is
// followed by the uid, and accountForDir then no longer looks at the directory.
const pinnedAccount = "#"

// fileAccount is an account whose rights root uses for file work. A nil
// *fileAccount means: keep the caller's own rights.
type fileAccount struct {
	uid, gid int
	groups   []int
}

// lookupFileAccount resolves an account by name or numeric uid. It returns nil
// for root, for an empty name and for a name the system does not know. A uid
// without a name gets no groups.
func lookupFileAccount(name string) *fileAccount {
	u, err := user.Lookup(name)
	if err != nil {
		if u, err = user.LookupId(name); err != nil {
			const nogroup = 65534
			if uid, err := parseUnixID(name); err == nil && uid != 0 {
				return &fileAccount{uid: int(uid), gid: nogroup, groups: []int{nogroup}}
			}
			return nil
		}
	}
	uid, uidErr := parseUnixID(u.Uid)
	gid, gidErr := parseUnixID(u.Gid)
	if uidErr != nil || gidErr != nil || uid == 0 {
		return nil
	}
	a := &fileAccount{uid: int(uid), gid: int(gid), groups: []int{int(gid)}}
	ids, _ := u.GroupIds()
	for _, id := range ids {
		if g, err := parseUnixID(id); err == nil && !slices.Contains(a.groups, int(g)) {
			a.groups = append(a.groups, int(g))
		}
	}
	return a
}

// rootControlsDir reports whether only root can change what the path dir leads
// to: every directory on the way, links included, belongs to root and is not
// writable by others. A group may write only when a is not in it, because some
// distributions ship /usr/local as root:staff.
func rootControlsDir(dir string, a *fileAccount) bool {
	fd, trusted, _, err := walkBinaryParent(dir, func(st *unix.Stat_t) bool {
		mode := uint32(st.Mode)
		return st.Uid == 0 && mode&0o002 == 0 &&
			(mode&0o020 == 0 || a == nil && st.Gid == 0 || a != nil && !slices.Contains(a.groups, int(st.Gid)))
	})
	if err != nil {
		return false
	}
	unix.Close(fd)
	return trusted
}

// accountForDir returns the account whose rights root must use for files in
// dir, or nil when the caller's own rights are right: the tool is not root,
// only root can change dir, or the provider itself runs as root. username is
// the account the provider runs as.
func accountForDir(dir, username string) *fileAccount {
	if os.Geteuid() != 0 || openrcTreeOwnedByRoot(dir) || bsdTreeOwnedByRoot(dir) {
		return nil
	}
	if uid, ok := strings.CutPrefix(username, pinnedAccount); ok {
		return lookupFileAccount(uid)
	}
	provider := lookupFileAccount(username)
	if filepath.IsAbs(dir) && rootControlsDir(filepath.Clean(dir), provider) {
		return nil
	}
	// The owner of the directory comes first: a service account can run a
	// provider that another account installed.
	if fi, err := os.Stat(dir); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid != 0 {
			return lookupFileAccount(strconv.FormatUint(uint64(st.Uid), 10))
		}
	}
	return provider
}

// run calls fn with the account's rights and takes root's back afterwards. The
// real uid stays root, so fn must only touch files: a program started in here
// could become root again.
func (a *fileAccount) run(fn func() error) (err error) {
	if a == nil {
		return fn()
	}
	groups, err := syscall.Getgroups()
	if err != nil {
		return fmt.Errorf("read own groups: %w", err)
	}
	gid := syscall.Getegid()
	own := a.groups
	if runtime.GOOS != "linux" && len(own) > 16 {
		own = own[:16] // the limit of the BSDs and macOS
	}
	defer func() {
		if rerr := errors.Join(syscall.Seteuid(0), syscall.Setegid(gid), syscall.Setgroups(groups)); rerr != nil {
			err = errors.Join(err, fmt.Errorf("take root rights back: %w", rerr))
		}
	}()
	if serr := errors.Join(syscall.Setgroups(own), syscall.Setegid(a.gid), syscall.Seteuid(a.uid)); serr != nil {
		return fmt.Errorf("take on the rights of uid %d: %w", a.uid, serr)
	}
	return fn()
}

// accountForBinary is accountForDir for a provider binary root is about to
// replace. In a directory only root can change, root does the work itself, so
// the file there must be a provider build. Without that check a process that
// merely calls itself urnetwork would choose which system file is replaced.
func accountForBinary(p Provider) (*fileAccount, error) {
	dir := filepath.Dir(p.Binary)
	a := accountForDir(dir, p.User)
	if os.Geteuid() != 0 || openrcTreeOwnedByRoot(dir) || bsdTreeOwnedByRoot(dir) {
		return a, nil
	}
	if a != nil {
		if err := checkInstallOwner(p, a); err != nil {
			return nil, err
		}
		return a, nil
	}
	// A stopped service that runs as root was named by root itself.
	if (p.User == "root" || p.User == "") && p.PID == 0 {
		return nil, nil
	}
	if p.User == "root" {
		return nil, checkRootProcess(p)
	}
	if lookupFileAccount(p.User) == nil && !rootControlsDir(dir, nil) {
		return nil, fmt.Errorf("refusing to replace %s: the account that runs it has no name on this system", p.Binary)
	}
	if !isProviderBuild(p.Binary) {
		return nil, fmt.Errorf("refusing to replace %s: it is not a URnetwork provider build. If a provider belongs there, run the installer again", p.Binary)
	}
	return nil, nil
}

// checkInstallOwner decides whether root may work with the rights of a, the
// owner of the directory of p.Binary. The account that runs p can make its
// process show any path, so a directory of another account counts only when p
// cannot redirect the path and a provider is installed there.
func checkInstallOwner(p Provider, a *fileAccount) error {
	runner := lookupFileAccount(p.User)
	switch {
	case runner != nil && runner.uid == a.uid:
		return nil
	case runner == nil && p.PID > 0 && p.User != "root" && processUID(p.PID) == a.uid:
		return nil // the uid has no name in the password file
	case p.User == "root" && p.PID > 0 && isProviderBuild("/proc/"+strconv.Itoa(p.PID)+"/exe"):
		return nil // root chose this path itself, on a NAS often below a 0777 share
	case p.PID == 0 && (p.User == "root" || p.User == ""):
		return nil // a stopped service that root or the caller's own home named
	}
	fd, trusted, _, err := walkBinaryParent(filepath.Dir(p.Binary), func(st *unix.Stat_t) bool {
		mode := uint32(st.Mode)
		return (st.Uid == 0 || int(st.Uid) == a.uid) && (mode&0o002 == 0 || mode&unix.S_ISVTX != 0)
	})
	if err != nil {
		return fmt.Errorf("refusing to replace %s: %w", p.Binary, err)
	}
	unix.Close(fd)
	if !trusted {
		return fmt.Errorf("refusing to replace %s: accounts other than uid %d can change the path to it", p.Binary, a.uid)
	}
	build := false
	if err := a.run(func() error { build = isProviderBuild(p.Binary); return nil }); err != nil {
		return err
	}
	if !build {
		return fmt.Errorf("refusing to replace %s: it belongs to uid %d, another account runs it, and it is not a URnetwork provider build. If a provider belongs there, run the installer again", p.Binary, a.uid)
	}
	return nil
}

// processUID returns the uid the kernel reports for a process, or -1.
func processUID(pid int) int {
	if runtime.GOOS != "linux" {
		return -1
	}
	fi, err := os.Stat("/proc/" + strconv.Itoa(pid))
	if err != nil {
		return -1
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return -1
	}
	return int(st.Uid)
}

// unitFileAccount returns the account whose rights root uses for the unit files
// in dir. The account's own service manager named dir, and the account can turn
// it into a link to /etc/systemd/system between two steps.
func unitFileAccount(p Provider, dir string) (*fileAccount, error) {
	if os.Geteuid() != 0 || p.User == "" || p.User == "root" || !isUserUnit(p.Unit) {
		return nil, nil
	}
	a := lookupFileAccount(p.User)
	if a == nil {
		a = accountForDir(homeForUser(p.User), "")
	}
	if rootControlsDir(filepath.Clean(dir), a) {
		return nil, nil
	}
	if a == nil {
		return nil, fmt.Errorf("root does not change unit files in %s: account %s is unknown", dir, p.User)
	}
	return a, nil
}

// checkRootProcess refuses a root process that is no provider. Any account can
// start a setuid program such as su under the name urnetwork, and that process
// belongs to root. The running image counts too: the file on disk can be
// damaged or gone, and only the kernel sets that link.
func checkRootProcess(p Provider) error {
	if os.Geteuid() != 0 || p.User != "root" || p.PID == 0 || isProviderBuild(p.Binary) ||
		isProviderBuild("/proc/"+strconv.Itoa(p.PID)+"/exe") {
		return nil
	}
	return fmt.Errorf("refusing to use %s: process %d runs as root and is not a URnetwork provider build", p.Binary, p.PID)
}

// installAccount is the account installBinary gets for p. It keeps the uid that
// was checked: a directory swapped for a link later must not be written with the
// rights of root, or of whoever owns the place the link leads to.
func installAccount(p Provider, a *fileAccount) string {
	if a != nil {
		return pinnedAccount + strconv.Itoa(a.uid)
	}
	return p.User
}

// isProviderBuild reports whether path is a build of the provider.
func isProviderBuild(path string) bool {
	f, err := os.OpenFile(path, os.O_RDONLY|openNonblockFlag, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	return uninstallProviderBuild(f)
}

// openInstallSource opens the file installBinary copies. A source next to the
// target is a backup in a directory the account can change, so it is read with
// the account's rights: a link planted there must not leak a root-only file.
func openInstallSource(src, dst string, a *fileAccount) (*os.File, error) {
	if filepath.Dir(src) != filepath.Dir(dst) {
		a = nil
	}
	var in *os.File
	err := a.run(func() (err error) {
		in, err = os.Open(src)
		return err
	})
	return in, err
}

// runAsFileOwner runs cmd, which starts binary, and returns its output. When the
// tool is root the program runs as the owner of its file, in a session of its
// own so it cannot reach root's terminal. A file of root runs only when it is a
// provider build.
func runAsFileOwner(cmd *exec.Cmd, binary string) ([]byte, error) {
	if os.Geteuid() != 0 {
		return cmd.Output()
	}
	f, err := os.OpenFile(binary, os.O_RDONLY|openNonblockFlag, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a program file", binary)
	}
	if runtime.GOOS == "linux" {
		// Start the file that was just checked. The path can lead to another
		// one by now.
		cmd.Path = "/proc/self/fd/3"
		cmd.ExtraFiles = []*os.File{f}
	}
	a := lookupFileAccount(strconv.FormatUint(uint64(st.Uid), 10))
	if st.Uid == 0 {
		if !uninstallProviderBuild(f) {
			return nil, fmt.Errorf("%s is not a provider build", binary)
		}
		// The other systems start the path, which the owner of the directory
		// can point at another file by now.
		if runtime.GOOS != "linux" {
			a = accountForDir(filepath.Dir(binary), "")
		}
	}
	if a == nil {
		return cmd.Output()
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(a.uid), Gid: uint32(a.gid)}, Setsid: true}
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/"}
	cmd.Dir = "/"
	return cmd.Output()
}

// accountRightsHint explains a refusal in the account's own install, for example
// after a manual copy with sudo. It prints no chown command: the account chose
// the path, so running one as root could hand it a system directory.
func accountRightsHint(err error, binary string, a *fileAccount) error {
	if a == nil || !errors.Is(err, os.ErrPermission) {
		return err
	}
	return fmt.Errorf("%w. Root works in %s with the rights of uid %d, and that account may not write there. Check who owns the directory", err, filepath.Dir(binary), a.uid)
}

// dropToTreeOwner covers the systems that do not tell who runs a provider. On
// macOS the user is the caller's own $USER, so under sudo it reads root, and on
// FreeBSD a process in a jail can have a uid without a name. A program in a tree
// that an account controls runs as that account, with its home. It reports whether
// it did so.
func dropToTreeOwner(cmd *exec.Cmd, p Provider, goos string) bool {
	if goos == "linux" || p.User != "" && p.User != "root" {
		return false
	}
	a := accountForDir(filepath.Dir(cmd.Path), "")
	if a == nil {
		return false
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(a.uid), Gid: uint32(a.gid)}}
	if u, err := user.LookupId(strconv.Itoa(a.uid)); err == nil && u.HomeDir != "" {
		cmd.Env = append(cmd.Env, "HOME="+u.HomeDir, "USER="+u.Username, "LOGNAME="+u.Username)
	}
	return true
}

// dropToProcessOwner makes cmd run with the uid and gid of a running process
// whose account has no name. The kernel's record is the only source for it.
func dropToProcessOwner(cmd *exec.Cmd, pid int) error {
	if os.Geteuid() != 0 || pid <= 0 || runtime.GOOS != "linux" {
		return nil
	}
	fi, err := os.Stat("/proc/" + strconv.Itoa(pid))
	if err != nil {
		return fmt.Errorf("cannot tell which account it runs as: %w", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot tell which account it runs as")
	}
	// The process can be gone and its number taken by one of another account,
	// also by a setuid program. The uid of the discovered process has no name.
	if _, err := user.LookupId(strconv.FormatUint(uint64(st.Uid), 10)); err == nil {
		return fmt.Errorf("process %d now belongs to another account", pid)
	}
	if st.Uid != 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: st.Uid, Gid: st.Gid}}
		return nil
	}
	// a container without a password file
	if !rootControlsDir(filepath.Dir(cmd.Path), nil) || !isProviderBuild(cmd.Path) {
		return fmt.Errorf("root does not run %s", cmd.Path)
	}
	return nil
}
