//go:build unix

package urnettools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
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
	if a, err := accountForBinary(Provider{Binary: system2, User: "root", PID: 1}); a != nil || err != nil {
		t.Fatalf("root's own provider: %v %v", a, err)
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

func TestUserTimerIsWrittenWithTheAccountsRights(t *testing.T) {
	base := needRealRoot(t)
	account := timerFileAccount(Provider{User: "1000"}, true)
	if account == nil || account.uid != testUID || timerFileAccount(Provider{User: "1000"}, false) != nil {
		t.Fatalf("account = %+v", account)
	}
	units := filepath.Join(base, "home/units")
	system := filepath.Join(base, "system")
	for _, dir := range []string{units, system} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	chownAll(t, testUID, filepath.Dir(units), units)
	link := filepath.Join(base, "home/link")
	if err := os.Symlink(system, link); err != nil {
		t.Fatal(err)
	}
	write := func(dir string) error {
		path := filepath.Join(dir, "x.timer")
		return account.run(func() error { return writeTimerUnitAtomic(path, "[Timer]\n") })
	}
	if err := write(units); err != nil || fileUID(t, filepath.Join(units, "x.timer")) != testUID {
		t.Fatalf("a normal timer: %v", err)
	}
	if err := write(link); err == nil {
		t.Fatal("root wrote a unit through the account's link")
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
