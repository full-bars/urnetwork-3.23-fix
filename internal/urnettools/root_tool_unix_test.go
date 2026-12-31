//go:build unix

package urnettools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func useTestToolDirs(t *testing.T, root string) (system, tool string) {
	t.Helper()
	oldSystem, oldTool := uninstallSystemBinDir, rootToolDir
	uninstallSystemBinDir, rootToolDir = filepath.Join(root, "local/bin"), filepath.Join(root, "local/libexec/urnetwork")
	t.Cleanup(func() { uninstallSystemBinDir, rootToolDir = oldSystem, oldTool })
	return uninstallSystemBinDir, rootToolDir
}

func TestRootLauncherPicksTheRightCopy(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "it's a home", "bin")
	account, root := filepath.Join(bin, "urnet-tools"), filepath.Join(dir, "root-tools")
	writeTestFile(t, account, "#!/bin/sh\necho account \"$@\"\n", 0o755)
	writeTestFile(t, root, "#!/bin/sh\necho root \"$@\"\n", 0o755)
	for _, name := range rootLauncherNames {
		writeTestFile(t, filepath.Join(dir, "sys", name), rootLauncher(bin, root), 0o755)
	}
	if got := launcherSource(filepath.Join(dir, "sys/urtop")); got != bin {
		t.Fatalf("launcherSource = %q, want %q", got, bin)
	}
	run := func(uid, name string, args ...string) string {
		stubs := filepath.Join(dir, "stubs")
		writeTestFile(t, filepath.Join(stubs, "id"), "#!/bin/sh\necho "+uid+"\n", 0o755)
		cmd := exec.Command(filepath.Join(dir, "sys", name), args...)
		cmd.Env = []string{"PATH=" + stubs + ":/usr/bin:/bin"}
		out, _ := cmd.CombinedOutput()
		return strings.TrimSpace(string(out))
	}
	check := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: got %q, want %q", what, got, want)
		}
	}
	check("root", run("0", "urnet-tools", "status", "a b"), "root status a b")
	check("root urtop", run("0", "urtop", "-x"), "root top -x")
	check("account", run("1000", "urnet-tools", "status"), "account status")
	check("account urlogs", run("1000", "urlogs"), "account logs")
	if os.Geteuid() != 0 {
		if err := os.Chmod(bin, 0o555); err != nil {
			t.Fatal(err)
		}
		check("another account", run("1001", "urnet-tools"), "root")
		_ = os.Chmod(bin, 0o755)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	check("account without root's copy", run("1000", "urnet-tools"), "account")
	if got := run("0", "urnet-tools"); !strings.Contains(got, "is missing") {
		t.Errorf("root without its copy must stop, got %q", got)
	}
}

func TestLauncherSourceRejectsOtherFiles(t *testing.T) {
	dir := t.TempDir()
	good := rootLauncher("/home/a/bin", "/x")
	writeTestFile(t, filepath.Join(dir, "good"), good, 0o755)
	writeTestFile(t, filepath.Join(dir, "foreign"), "#!/bin/sh\nexec foo\n", 0o755)
	writeTestFile(t, filepath.Join(dir, "big"), good+strings.Repeat("#", 9000), 0o755)
	if err := os.Symlink("good", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"good": "/home/a/bin", "foreign": "", "big": "", "link": "", "none": ""} {
		if got := launcherSource(filepath.Join(dir, name)); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

func TestRemoveRootToolKeepsAnotherInstall(t *testing.T) {
	system, toolDir := useTestToolDirs(t, t.TempDir())
	tool := filepath.Join(toolDir, "urnet-tools")
	setUp := func(sources map[string]string) {
		writeTestFile(t, tool, "tool", 0o755)
		for name, src := range sources {
			writeTestFile(t, filepath.Join(system, name), rootLauncher(src, tool), 0o755)
		}
	}
	exists := func(path string) bool { _, err := os.Lstat(path); return err == nil }

	setUp(map[string]string{"urnet-tools": "/b/bin", "urtop": "/b/bin", "urlogs": "/b/bin"})
	if err := removeRootTool("/a/bin"); err != nil || !exists(tool) || !exists(filepath.Join(system, "urtop")) {
		t.Fatalf("uninstalling a touched b: %v", err)
	}
	if err := removeRootTool("/b/bin"); err != nil || exists(tool) || exists(toolDir) || exists(filepath.Join(system, "urtop")) {
		t.Fatalf("uninstalling b left something: %v", err)
	}
	setUp(map[string]string{"urnet-tools": "/a/bin", "urtop": "/b/bin"})
	if err := removeRootTool("/a/bin"); err != nil || !exists(tool) || exists(filepath.Join(system, "urnet-tools")) {
		t.Fatalf("a launcher of b still needs root's copy: %v", err)
	}
}

func TestInstallRootToolRefusesDirectoriesOthersCanChange(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs an ordinary account")
	}
	system, toolDir := useTestToolDirs(t, t.TempDir())
	image, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	defer image.Close()
	if err := installRootTool("/home/a/bin", image); err == nil {
		t.Fatal("a directory of an ordinary account was accepted")
	}
	for _, dir := range []string{system, toolDir} {
		if _, err := os.Lstat(dir); err == nil {
			t.Errorf("%s was created", dir)
		}
	}
}

func TestRootToolReplacesTheLinks(t *testing.T) {
	base := needRealRoot(t)
	writeTestFile(t, filepath.Join(base, "local/keep"), "", 0o644)
	system, toolDir := useTestToolDirs(t, base)
	home := filepath.Join(base, "home")
	bin := filepath.Join(home, "bin")
	own := filepath.Join(bin, "urnet-tools")
	writeTestFile(t, own, "#!/bin/sh\necho v1\n", 0o755)
	writeTestFile(t, filepath.Join(bin, "urnetwork"), "", 0o755)
	chownAll(t, testUID, home, bin, own)
	if _, err := linkToolsIntoDir(system, bin); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(system, "urlogs")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(system, "urlogs"), "theirs", 0o755)

	image, err := os.Open(own)
	if err != nil {
		t.Fatal(err)
	}
	defer image.Close()
	for i := 0; i < 2; i++ {
		if err := installRootTool(bin, image); err != nil {
			t.Fatal(err)
		}
	}
	tool := filepath.Join(toolDir, "urnet-tools")
	for _, p := range []string{tool, filepath.Join(system, "urnet-tools"), filepath.Join(system, "urtop")} {
		if fileUID(t, p) != 0 {
			t.Errorf("%s does not belong to root", p)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(system, "urlogs")); string(data) != "theirs" {
		t.Error("a foreign file was replaced")
	}
	if target, _ := os.Readlink(filepath.Join(system, "urnetwork")); target != filepath.Join(bin, "urnetwork") {
		t.Errorf("urnetwork link changed to %q", target)
	}

	// Later link passes, of this and of older releases, keep the launchers.
	if _, err := linkToolsIntoDir(system, bin); err != nil || launcherSource(filepath.Join(system, "urnet-tools")) != bin {
		t.Fatalf("the launcher was replaced: %v", err)
	}

	// The account changes its file. Root keeps running its own.
	writeTestFile(t, own, "#!/bin/sh\necho evil\n", 0o755)
	if out, _ := exec.Command(filepath.Join(system, "urnet-tools")).Output(); string(out) != "v1\n" {
		t.Fatalf("root ran %q", out)
	}

	// Root updates its copy. The account gets the same version, as its own file.
	writeTestFile(t, tool, "#!/bin/sh\necho v2\n", 0o755)
	setUpRootTool(tool)
	if data, _ := os.ReadFile(own); !strings.Contains(string(data), "v2") || fileUID(t, own) != testUID {
		t.Fatalf("the account's copy: %q owner %d", data, fileUID(t, own))
	}

	// A directory the account can write is refused.
	if err := unix.Lchown(system, otherUID, otherUID); err != nil {
		t.Fatal(err)
	}
	if err := installRootTool(bin, image); err == nil {
		t.Fatal("a system directory of another account was accepted")
	}
}
