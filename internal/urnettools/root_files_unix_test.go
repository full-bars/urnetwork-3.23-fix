//go:build unix

package urnettools

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeTestFile(t *testing.T, path, text string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// The tests below need real uids. They run as root and only when every parent
// directory belongs to root, for example in a container.

const testUID, otherUID = 1000, 1001

func needRealRoot(t *testing.T) string {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	base := "/root-trust-test"
	if err := os.Mkdir(base, 0o755); err != nil {
		t.Skipf("no private directory: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	if !rootControlsDir(base, nil) {
		t.Skip("the filesystem root does not belong to root")
	}
	return base
}

func chownAll(t *testing.T, uid int, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.Lchown(p, uid, uid); err != nil {
			t.Fatal(err)
		}
	}
}

func fileUID(t *testing.T, path string) uint32 {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Uid
}

func TestRootInstallsWithTheRightsOfTheOwner(t *testing.T) {
	base := needRealRoot(t)
	home := filepath.Join(base, "home")
	bin := filepath.Join(home, "bin")
	src := filepath.Join(base, "staged")
	writeTestFile(t, src, "new", 0o600)
	writeTestFile(t, filepath.Join(bin, "urnetwork"), "old", 0o755)
	chownAll(t, testUID, home, bin, filepath.Join(bin, "urnetwork"))

	// An ordinary update: the file belongs to the owner of the directory, also
	// when another account runs the provider.
	for _, user := range []string{"1000", "1001", "", "root"} {
		if err := installBinary(src, filepath.Join(bin, "urnetwork"), user); err != nil {
			t.Fatalf("user %q: %v", user, err)
		}
		if uid := fileUID(t, filepath.Join(bin, "urnetwork")); uid != testUID {
			t.Fatalf("user %q: owner %d", user, uid)
		}
	}
	if syscall.Geteuid() != 0 || syscall.Getegid() != 0 {
		t.Fatal("root rights were not taken back")
	}

	// A link into a system directory is refused by the kernel.
	system := filepath.Join(base, "cron.daily")
	if err := os.Mkdir(system, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "l")
	if err := os.Symlink(system, link); err != nil {
		t.Fatal(err)
	}
	if err := installBinary(src, filepath.Join(link, "urnetwork"), "1000"); err == nil {
		t.Fatal("root wrote through the account's link")
	}
	if _, err := accountForBinary(Provider{Binary: filepath.Join(link, "urnetwork"), User: "", PID: 1}); err == nil {
		t.Fatal("an account without a name was trusted")
	}

	// A backup that is a link to a root-only file is not published.
	secret := filepath.Join(base, "secret")
	writeTestFile(t, secret, "secret", 0o600)
	backup := filepath.Join(bin, "urnetwork.bak-1")
	if err := os.Symlink(secret, backup); err != nil {
		t.Fatal(err)
	}
	if err := installBinary(backup, filepath.Join(bin, "urnetwork"), "1000"); err == nil {
		t.Fatal("rollback read a root-only file")
	}

	// A system file is never taken for a provider. A tree of root stays root's.
	system2 := filepath.Join(system, "python3")
	writeTestFile(t, system2, "system", 0o755)
	if _, err := accountForBinary(Provider{Binary: system2, User: "1000", PID: 1}); err == nil {
		t.Fatal("a system file was accepted as a provider")
	}
	if a, err := accountForBinary(Provider{Binary: system2, User: "root"}); a != nil || err != nil {
		t.Fatalf("a stopped service of root: %v %v", a, err)
	}
	if err := installBinary(src, system2, "1000"); err != nil || fileUID(t, system2) != 0 {
		t.Fatalf("root's tree must stay root's: %v", err)
	}
}

func TestRootTakesOverAnOldLock(t *testing.T) {
	base := needRealRoot(t)
	lock := filepath.Join(base, "home", "urnetwork.update.lock")
	writeTestFile(t, lock, "", 0o600)
	chownAll(t, testUID, filepath.Dir(lock))
	account := accountForDir(filepath.Dir(lock), "1000")
	if account == nil {
		t.Fatal("no account")
	}
	if err := account.run(func() error {
		release, err := acquireUpdateLock(lock)
		if err == nil {
			release()
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestVersionProbeRunsAsTheFileOwner(t *testing.T) {
	base := needRealRoot(t)
	home := filepath.Join(base, "home")
	prog := filepath.Join(home, "urnetwork")
	writeTestFile(t, prog, "#!/bin/sh\nid -u\n", 0o755)
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	chownAll(t, testUID, home, prog)
	out, err := runAsFileOwner(exec.Command(prog, "--version"), prog)
	if err != nil || strings.TrimSpace(string(out)) != "1000" {
		t.Fatalf("ran as %q: %v", out, err)
	}
	chownAll(t, 0, prog)
	if out, err := runAsFileOwner(exec.Command(prog, "--version"), prog); err == nil {
		t.Fatalf("root ran a file that is no provider build: %q", out)
	}
}

func TestProviderCommandRunsAsAnAccountWithoutAName(t *testing.T) {
	needRealRoot(t)
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc")
	}
	const nameless = 1234
	sleeper := exec.Command("sleep", "30")
	sleeper.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: nameless, Gid: nameless}}
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() }()
	cmd := exec.Command("id", "-u")
	if err := dropToProcessOwner(cmd, sleeper.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != "1234" {
		t.Fatalf("ran as %q: %v", out, err)
	}
	if err := dropToProcessOwner(exec.Command("id"), 1<<30); err == nil {
		t.Fatal("a process that is gone must be an error")
	}
}

func TestPortCapabilityNeedsAProviderBuild(t *testing.T) {
	program := filepath.Join(t.TempDir(), "python3")
	writeTestFile(t, program, "not a provider", 0o755)
	var calls []string
	sp := NewSystemPlatformConfigurer("linux")
	sp.IsRoot = func() bool { return true }
	sp.LookupPath = func(name string) (string, error) { return "/sbin/" + name, nil }
	sp.ExecCmd = func(name string, _ ...string) ([]byte, error) { calls = append(calls, name); return nil, nil }
	if _, _, err := sp.applyLinux(program); err == nil || !strings.Contains(err.Error(), "not a URnetwork provider build") {
		t.Fatalf("err = %v", err)
	}
	for _, name := range calls {
		if strings.HasSuffix(name, "setcap") {
			t.Fatal("setcap ran")
		}
	}
}

// Any account can start a setuid program under the name urnetwork. The process
// then belongs to root, and root must not replace or run that program.
func TestSetuidProgramIsNotRootsProvider(t *testing.T) {
	base := needRealRoot(t)
	su := filepath.Join(base, "su")
	writeTestFile(t, su, "#!/bin/sh\necho ran > "+base+"/ran\n", 0o755)
	p := Provider{Binary: su, User: "root", PID: 1 << 30, Running: true}
	if _, err := accountForBinary(p); err == nil {
		t.Error("root would replace a setuid program")
	}
	if err := providerSubcommand(p, "proxy", "list"); err == nil {
		t.Error("root would run a setuid program")
	}
	if _, err := os.Stat(filepath.Join(base, "ran")); err == nil {
		t.Error("root ran it")
	}

	// A provider that root runs itself is still accepted. This test binary is
	// built from the same main module.
	image, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	p.Binary = filepath.Join(base, "urnetwork")
	writeTestFile(t, p.Binary, string(image), 0o755)
	if a, err := accountForBinary(p); a != nil || err != nil {
		t.Errorf("root's own provider: %v %v", a, err)
	}
	if _, err := os.Stat("/proc/self/exe"); err == nil {
		// a damaged file does not stop the repair while the provider runs
		writeTestFile(t, p.Binary, "damaged", 0o755)
		p.PID = os.Getpid()
		if _, err := accountForBinary(p); err != nil {
			t.Errorf("a damaged file of a running provider: %v", err)
		}
	}
}

// The account can move its directory between the check and the install.
func TestAccountWithoutANameKeepsItsUIDUntilTheInstall(t *testing.T) {
	base := needRealRoot(t)
	const nameless = 1234
	src := filepath.Join(base, "staged")
	writeTestFile(t, src, "new", 0o600)
	bin, system := filepath.Join(base, "home/bin"), filepath.Join(base, "cron.daily")
	writeTestFile(t, filepath.Join(bin, "urnetwork"), "old", 0o755)
	if err := os.Mkdir(system, 0o755); err != nil {
		t.Fatal(err)
	}
	chownAll(t, nameless, filepath.Dir(bin), bin, filepath.Join(bin, "urnetwork"))
	p := Provider{Binary: filepath.Join(bin, "urnetwork"), PID: startAs(t, "/bin/sleep", nameless)}
	account, err := accountForBinary(p)
	if err != nil || account == nil || account.uid != nameless {
		t.Fatalf("account = %+v, %v", account, err)
	}
	user := installAccount(p, account)
	if err := installBinary(src, p.Binary, user); err != nil || fileUID(t, p.Binary) != nameless {
		t.Fatalf("a normal update: %v", err)
	}
	if err := os.Rename(bin, bin+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(system, bin); err != nil {
		t.Fatal(err)
	}
	if err := installBinary(src, p.Binary, user); err == nil {
		t.Error("root wrote through the swapped directory")
	}
	if entries, _ := os.ReadDir(system); len(entries) != 0 {
		t.Errorf("the system directory got %v", entries)
	}
}

func TestHomeFileOfAnotherAccountIsWrittenWithItsRights(t *testing.T) {
	base := needRealRoot(t)
	home := filepath.Join(base, "home")
	marker := filepath.Join(home, ".urnetwork/proxy_self_heal")
	secret := filepath.Join(base, "secret")
	writeTestFile(t, secret, "secret", 0o644)
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	chownAll(t, testUID, home)
	t.Setenv("HOME", home)
	if err := writeSelfHeal("on", nil); err != nil || fileUID(t, marker) != testUID || fileUID(t, filepath.Dir(marker)) != testUID {
		t.Fatalf("a first write: %v", err)
	}
	// a file that an older root run left behind
	chownAll(t, 0, marker)
	if err := writeSelfHeal("off", nil); err != nil || fileUID(t, marker) != testUID {
		t.Fatalf("a file of root: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, marker); err != nil {
		t.Fatal(err)
	}
	if err := writeSelfHeal("on", nil); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(secret); string(data) != "secret" {
		t.Fatalf("root wrote through the account's link: %q", data)
	}
}

func TestHomeFileKeepsALinkedDirectoryOfTheCaller(t *testing.T) {
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "disk"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("disk", filepath.Join(home, ".urnetwork")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	if err := writeSelfHeal("on", nil); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(home, "disk/proxy_self_heal")); string(data) != "on\n" {
		t.Fatalf("marker = %q", data)
	}
}

func TestProviderInAnAccountsTreeRunsAsTheAccount(t *testing.T) {
	base := needRealRoot(t)
	home := filepath.Join(base, "home")
	prog := filepath.Join(home, "urnetwork")
	writeTestFile(t, prog, "#!/bin/sh\nid -u\n", 0o755)
	chownAll(t, testUID, home, prog)
	for _, c := range []struct {
		goos, user, want string
	}{
		{"darwin", "root", "1000"}, {"freebsd", "", "1000"},
		{"linux", "root", "0"}, {"darwin", "1001", "0"},
	} {
		cmd := exec.Command(prog)
		dropped := dropToTreeOwner(cmd, Provider{User: c.user}, c.goos)
		out, err := cmd.Output()
		if got := strings.TrimSpace(string(out)); err != nil || got != c.want || dropped != (c.want != "0") {
			t.Errorf("%s user %q: ran as %q, dropped %v, %v", c.goos, c.user, got, dropped, err)
		}
	}
	chownAll(t, 0, home, prog)
	if dropToTreeOwner(exec.Command(prog), Provider{User: "root"}, "darwin") {
		t.Error("a tree of root needs no other account")
	}
}

func TestUserUnitPathFromTheAccountsManager(t *testing.T) {
	p := Provider{User: "alice", StateHome: "/home/alice", Unit: "urnetwork.service"}
	at := p
	at.Unit = "urnetwork@1.service"
	for _, c := range []struct {
		p    Provider
		path string
		ok   bool
	}{
		{p, "/home/alice/.config/systemd/user/urnetwork.service", true},
		{p, "/home/alice/.config/systemd/user/alias.service", true},
		{p, "/etc/systemd/user/urnetwork.service", true},
		{at, "/etc/systemd/user/urnetwork@.service", true},
		{p, "", true},
		{p, "/etc/systemd/system/sshd.service", false},
		{at, "/etc/systemd/system/getty@.service", false},
		{p, "/home/alice/../../etc/systemd/system/sshd.service", false},
		{p, "/home/alice2/x.service", false},
	} {
		if err := checkUserUnitPath(c.p, c.path); (err == nil) != c.ok {
			t.Errorf("%s for %s: %v", c.path, c.p.Unit, err)
		}
	}
}

func TestVersionProbeDoesNotWaitForAChild(t *testing.T) {
	old := versionProbeWait
	versionProbeWait = 10 * time.Millisecond
	t.Cleanup(func() { versionProbeWait = old })
	pid := filepath.Join(t.TempDir(), "pid")
	cmd := versionProbeCommand(context.Background(), "/bin/sh")
	cmd.Args = []string{"sh", "-c", "sleep 600 & echo $! > " + pid}
	t.Cleanup(func() {
		if data, err := os.ReadFile(pid); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				_ = syscall.Kill(n, syscall.SIGKILL)
			}
		}
	})
	if _, err := cmd.Output(); !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("err = %v", err)
	}
}

// startAs runs prog, a copy of sleep, as uid and returns its process number.
func startAs(t *testing.T, prog string, uid uint32) int {
	t.Helper()
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("needs /proc")
	}
	cmd := exec.Command(prog, "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: uid}}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd.Process.Pid
}

func testImage(t *testing.T) string {
	t.Helper()
	image, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(image)
}

// A process can show any path in its own mount namespace, also a missing file in
// the home of another account. Its image must not be copied there.
func TestRecoveryDoesNotPlantAFileInAnotherHome(t *testing.T) {
	base := needRealRoot(t)
	home := filepath.Join(base, "home")
	sleep, err := os.ReadFile("/bin/sleep")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		owner int
		ok    bool
	}{{otherUID, false}, {testUID, true}} {
		path := filepath.Join(home, "authorized_keys")
		writeTestFile(t, path, string(sleep), 0o755)
		chownAll(t, testUID, home)
		chownAll(t, c.owner, path)
		// as root, because a container may not read the image of another uid
		pid := startAs(t, path, 0)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		err := recoverDeletedBinary(path, pid, strconv.Itoa(c.owner))
		_, statErr := os.Lstat(path)
		if (err == nil) != c.ok || (statErr == nil) != c.ok {
			t.Errorf("image of %d: %v, file: %v", c.owner, err, statErr)
		}
		_ = os.Remove(path)
	}
}

func TestUpdateOfAProviderInAnotherAccountsDirectory(t *testing.T) {
	base := needRealRoot(t)
	home, attacker := filepath.Join(base, "home"), filepath.Join(base, "attacker")
	notes, provider := filepath.Join(home, "notes"), filepath.Join(home, "urnetwork")
	writeTestFile(t, notes, "notes", 0o644)
	writeTestFile(t, provider, testImage(t), 0o755)
	if err := os.Mkdir(attacker, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home, filepath.Join(attacker, "l")); err != nil {
		t.Fatal(err)
	}
	chownAll(t, testUID, home, notes, provider)
	chownAll(t, otherUID, attacker)
	other := strconv.Itoa(otherUID)
	for _, c := range []struct {
		path, user string
		pid        int
		ok         bool
	}{
		{provider, other, 1 << 30, true},                                 // a service account
		{provider, "root", 1 << 30, true},                                // root runs it
		{notes, strconv.Itoa(testUID), 1 << 30, true},                    // its own damaged file
		{notes, "root", 0, true},                                         // a stopped service of root
		{notes, other, 1 << 30, false},                                   // not a provider
		{notes, "", 1 << 30, false},                                      // the same without a name
		{filepath.Join(home, "missing"), other, 1 << 30, false},          // would create a file
		{filepath.Join(attacker, "l/urnetwork"), other, 1 << 30, false},  // can lead elsewhere later
		{filepath.Join(attacker, "l/urnetwork"), "root", 1 << 30, false}, // the same
		{filepath.Join(attacker, "l/urnetwork"), "", 1 << 30, false},     // the same
	} {
		a, err := accountForBinary(Provider{Binary: c.path, User: c.user, PID: c.pid})
		if (err == nil) != c.ok || c.ok && (a == nil || a.uid != testUID) {
			t.Errorf("%s as %q: %+v, %v", c.path, c.user, a, err)
		}
	}
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		return
	}
	// root's own provider on a share that everyone can write
	if err := os.Chmod(home, 0o777); err != nil {
		t.Fatal(err)
	}
	if a, err := accountForBinary(Provider{Binary: provider, User: "root", PID: os.Getpid()}); err != nil || a == nil || a.uid != testUID {
		t.Errorf("a provider of root on a shared directory: %+v, %v", a, err)
	}
}

// Under sudo on macOS every provider reads as root.
func TestInstallKeepsTheCheckedAccount(t *testing.T) {
	base := needRealRoot(t)
	src, bin := filepath.Join(base, "staged"), filepath.Join(base, "home/bin")
	writeTestFile(t, src, "new", 0o600)
	p := Provider{Binary: filepath.Join(bin, "urnetwork"), User: "root"}
	writeTestFile(t, p.Binary, "old", 0o755)
	system, victim := filepath.Join(base, "daily"), filepath.Join(base, "victim")
	for _, dir := range []string{system, victim} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	chownAll(t, testUID, filepath.Dir(bin), bin, p.Binary)
	chownAll(t, otherUID, victim)
	account, err := accountForBinary(p)
	if err != nil || account == nil {
		t.Fatalf("account = %+v, %v", account, err)
	}
	user := installAccount(p, account)
	if err := installBinary(src, p.Binary, user); err != nil || fileUID(t, p.Binary) != testUID {
		t.Fatalf("a normal update: %v", err)
	}
	if err := os.Rename(bin, bin+".old"); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{system, victim} {
		_ = os.Remove(bin)
		if err := os.Symlink(target, bin); err != nil {
			t.Fatal(err)
		}
		if err := installBinary(src, p.Binary, user); err == nil {
			t.Errorf("root wrote into %s", target)
		}
		if entries, _ := os.ReadDir(target); len(entries) != 0 {
			t.Errorf("%s got %v", target, entries)
		}
	}
}

// The account's service manager names the unit file, and the account can turn the
// directory into a link to /etc/systemd/system after root has read the file.
func TestUserUnitIsRewrittenWithTheAccountsRights(t *testing.T) {
	base := needRealRoot(t)
	const unit = "urnetwork-root-trust-test.service"
	home, system := filepath.Join(base, "home"), filepath.Join(base, "etc/system")
	units := filepath.Join(home, "units")
	const text = "[Service]\nType=simple\n"
	writeTestFile(t, filepath.Join(units, unit), text, 0o644)
	writeTestFile(t, filepath.Join(system, unit), text, 0o644)
	if err := os.Symlink(filepath.Dir(system), filepath.Join(home, "l")); err != nil {
		t.Fatal(err)
	}
	chownAll(t, testUID, home, filepath.Join(units, unit))
	// chown without a group is common: the group of the directory stays root
	if err := os.Chown(units, testUID, 0); err != nil {
		t.Fatal(err)
	}
	isUserUnitCacheMu.Lock()
	isUserUnitCache[unit] = true
	isUserUnitCacheMu.Unlock()
	oldType, oldPath, oldReload := unitTypeFunc, unitFilePathFunc, daemonReloadFunc
	t.Cleanup(func() { unitTypeFunc, unitFilePathFunc, daemonReloadFunc = oldType, oldPath, oldReload })
	unitTypeFunc = func(Provider) (string, error) { return "simple", nil }
	daemonReloadFunc = func(Provider) error { return nil }
	p := Provider{User: strconv.Itoa(testUID), Unit: unit}
	migrate := func(dir string) (bool, error) {
		unitFilePathFunc = func(Provider) (string, error) { return filepath.Join(dir, unit), nil }
		return migrateUnitToNotify(p)
	}
	if ok, err := migrate(units); !ok || err != nil || fileUID(t, filepath.Join(units, unit)) != testUID {
		t.Errorf("a normal unit: %v %v", ok, err)
	}
	if ok, err := migrate(filepath.Join(home, "l/system")); ok || err == nil {
		t.Error("root changed a unit through the account's link")
	}
	if data, _ := os.ReadFile(filepath.Join(system, unit)); string(data) != text {
		t.Errorf("system unit = %q", data)
	}
	if entries, _ := os.ReadDir(system); len(entries) != 1 {
		t.Errorf("the system directory got %v", entries)
	}
	// a unit for all users, in a directory only root can change
	if ok, err := migrate(system); !ok || err != nil || fileUID(t, filepath.Join(system, unit)) != 0 {
		t.Errorf("a unit of root: %v %v", ok, err)
	}
}

func TestDirectoryOfAGroupOfTheAccountIsNotRoots(t *testing.T) {
	base := needRealRoot(t)
	for _, gid := range []int{0, 50} {
		if err := os.Chown(base, 0, gid); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(base, 0o775); err != nil {
			t.Fatal(err)
		}
		if rootControlsDir(base, &fileAccount{uid: testUID, groups: []int{testUID, gid}}) {
			t.Errorf("group %d can write, and the account is in it", gid)
		}
		if !rootControlsDir(base, &fileAccount{uid: testUID, groups: []int{testUID}}) {
			t.Errorf("group %d: the account is not in it", gid)
		}
	}
}

func TestReusedProcessNumberIsNotTrusted(t *testing.T) {
	needRealRoot(t)
	cmd := exec.Command("/bin/true")
	if err := dropToProcessOwner(cmd, startAs(t, "/bin/sleep", 0)); err == nil {
		t.Fatal("a program of an account without a name would run as root")
	}
}
