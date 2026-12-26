//go:build unix

package urnettools

import (
	"os"
	"path/filepath"
	"testing"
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
