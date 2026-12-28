//go:build unix

package urnettools

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func simulateRootUninstall(t *testing.T) {
	old := uninstallEuid
	uninstallEuid = func() int { return 0 }
	t.Cleanup(func() { uninstallEuid = old })
}

func TestRootUninstallRejectsEscapeBeforeStop(t *testing.T) {
	simulateRootUninstall(t)
	f := newUninstallFixture(t, true)
	home := filepath.Dir(f.p.StateDir)
	f.p.StateHome = home
	link := filepath.Join(home, "current")
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	f.p.StateDir = filepath.Join(link, ".urnetwork")
	if !stateDirInsideHome(home, f.p.StateDir) {
		t.Fatal("fixture failed discovery")
	}
	victim := t.TempDir()
	if err := os.Rename(filepath.Join(home, ".urnetwork"), filepath.Join(victim, ".urnetwork")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	f.assertUntouched(cmdUninstall(nil, true, false), "escapes")
	if len(f.events) != 0 {
		t.Fatal(f.events)
	}
}

func TestRootUninstallPinsCustomInstall(t *testing.T) {
	simulateRootUninstall(t)
	home, victim := t.TempDir(), t.TempDir()
	data := filepath.Join(home, "data")
	link := filepath.Join(home, "current")
	for _, dir := range []string{data, victim} {
		if err := os.MkdirAll(filepath.Join(dir, "state"), 0700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"urnetwork", "state/token"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.Symlink(data, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(data, "state", "outside")); err != nil {
		t.Fatal(err)
	}
	p := Provider{StateHome: home, StateDir: filepath.Join(link, "state"), Binary: filepath.Join(link, "urnetwork")}
	binary, state, closePlan, err := prepareUninstall(p)
	if err != nil {
		t.Fatal(err)
	}
	defer closePlan()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	if err := binary(p.Binary); err != nil {
		t.Fatal(err)
	}
	if err := state(p.StateDir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"urnetwork", "state/token"} {
		if _, err := os.Stat(filepath.Join(data, name)); !os.IsNotExist(err) {
			t.Fatalf("%s remains", name)
		}
		if _, err := os.Stat(filepath.Join(victim, name)); err != nil {
			t.Fatal(err)
		}
	}
}

// sudo can keep $HOME while the stopped-install fallback reports root.
func TestRootUninstallAllowsSudoStoppedFallback(t *testing.T) {
	simulateRootUninstall(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	p := Provider{User: "root", StateDir: filepath.Join(home, ".urnetwork"), Binary: filepath.Join(home, ".local", "share", "urnetwork")}
	writeUninstallFiles(t, p.Binary, filepath.Join(p.StateDir, "jwt"))
	removeAll(t, p)
	assertGone(t, p.Binary, p.StateDir)
}

func TestRootUninstallSkipsInexactBinaryPath(t *testing.T) {
	simulateRootUninstall(t)
	home, other := t.TempDir(), t.TempDir()
	kept := filepath.Join(other, "urnetwork")
	for _, binary := range []string{"urnetwork", other + "//urnetwork"} {
		p := Provider{StateHome: home, StateDir: filepath.Join(home, ".urnetwork"), Binary: binary}
		writeUninstallFiles(t, kept, filepath.Join(p.StateDir, "jwt"))
		removeBinary, removeState, closePlan, err := prepareUninstall(p)
		if err != nil {
			t.Fatal(binary, err)
		}
		if safeRemoveTarget(binary) && removeBinary(binary) == nil {
			t.Fatal("reported a removal", binary)
		}
		if err := removeState(p.StateDir); err != nil {
			t.Fatal(err)
		}
		closePlan()
		assertGone(t, p.StateDir)
		if _, err := os.Stat(kept); err != nil {
			t.Fatal(err)
		}
	}
}

// A symlinked system directory is followed only along directories that others
// cannot change.
func TestRootUninstallSymlinkedBinaryParent(t *testing.T) {
	simulateRootUninstall(t)
	trustTestDirs(t)
	old := uninstallProviderBuild
	uninstallProviderBuild = func(*os.File) bool { return true }
	t.Cleanup(func() { uninstallProviderBuild = old })
	for _, test := range []struct {
		name     string
		absolute bool
		writable bool
	}{{"absolute", true, false}, {"relative", false, false}, {"writable target", true, true}} {
		t.Run(test.name, func(t *testing.T) {
			home, root := t.TempDir(), t.TempDir()
			real := filepath.Join(root, "var", "usrlocal")
			writeUninstallFiles(t, filepath.Join(real, "lib", "urnetwork"))
			target := "var/usrlocal"
			if test.absolute {
				target = real
			}
			if err := os.Symlink(target, filepath.Join(root, "local")); err != nil {
				t.Fatal(err)
			}
			if test.writable {
				if err := os.Chmod(real, 0o777); err != nil {
					t.Fatal(err)
				}
			}
			p := Provider{StateHome: home, StateDir: filepath.Join(home, ".urnetwork"), Binary: filepath.Join(root, "local", "lib", "urnetwork")}
			if test.writable {
				if _, _, _, err := prepareUninstall(p); err == nil {
					t.Fatal("followed a link into a writable directory")
				}
				return
			}
			removeAll(t, p)
			assertGone(t, filepath.Join(real, "lib", "urnetwork"))
		})
	}
}

// With the real rule, a link in a directory the caller owns is not followed.
func TestRootUninstallRejectsUntrustedSymlinkedParent(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("needs an unprivileged owner")
	}
	simulateRootUninstall(t)
	home, root := t.TempDir(), t.TempDir()
	writeUninstallFiles(t, filepath.Join(root, "real", "urnetwork"))
	if err := os.Symlink("real", filepath.Join(root, "local")); err != nil {
		t.Fatal(err)
	}
	p := Provider{StateHome: home, StateDir: filepath.Join(home, ".urnetwork"), Binary: filepath.Join(root, "local", "urnetwork")}
	if _, _, _, err := prepareUninstall(p); err == nil {
		t.Fatal("followed an untrusted link")
	}
}

func trustTestDirs(t *testing.T) {
	old := uninstallTrustedDir
	uninstallTrustedDir = func(st *unix.Stat_t) bool {
		mode := uint32(st.Mode)
		return (st.Uid == 0 || int(st.Uid) == os.Getuid()) && (mode&0o022 == 0 || mode&unix.S_ISVTX != 0)
	}
	t.Cleanup(func() { uninstallTrustedDir = old })
}

func writeUninstallFiles(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func removeAll(t *testing.T, p Provider) {
	t.Helper()
	removeBinary, removeState, closePlan, err := prepareUninstall(p)
	if err != nil {
		t.Fatal(err)
	}
	defer closePlan()
	if err := removeBinary(p.Binary); err != nil {
		t.Fatal(err)
	}
	if err := removeState(p.StateDir); err != nil {
		t.Fatal(err)
	}
}

func assertGone(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("%s remains: %v", path, err)
		}
	}
}

// argv[0] is the process owner's choice, so a program outside the home that is
// not a provider build stays. A renamed provider build is removed.
func TestRootUninstallRemovesOnlyProviderBuildsOutsideHome(t *testing.T) {
	simulateRootUninstall(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home, other := t.TempDir(), t.TempDir()
	if other, err = filepath.EvalSymlinks(other); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(other, "systemctl")
	writeUninstallFiles(t, foreign)
	renamed := filepath.Join(other, "my-provider")
	if err := os.Symlink(self, renamed); err != nil {
		t.Fatal(err)
	}
	for binary, removed := range map[string]bool{foreign: false, renamed: true} {
		p := Provider{StateHome: home, StateDir: filepath.Join(home, ".urnetwork"), Binary: binary}
		writeUninstallFiles(t, filepath.Join(p.StateDir, "jwt"))
		removeBinary, removeState, closePlan, err := prepareUninstall(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := removeBinary(binary); (err == nil) != removed {
			t.Fatal(binary, err)
		}
		if err := removeState(p.StateDir); err != nil {
			t.Fatal(err)
		}
		closePlan()
		_, err = os.Lstat(binary)
		if os.IsNotExist(err) != removed {
			t.Fatal(binary, err)
		}
	}
}
