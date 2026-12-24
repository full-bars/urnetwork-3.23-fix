//go:build unix

package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// diagActAsRoot makes diag apply its root rules in an ordinary test run.
func diagActAsRoot(t *testing.T) {
	t.Helper()
	prev := diagToolIsRoot
	diagToolIsRoot = func() bool { return true }
	t.Cleanup(func() { diagToolIsRoot = prev })
}

// diagRealTempDir is t.TempDir with symlinks resolved (/var on macOS).
func diagRealTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func diagWriteTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func diagSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
}

// TestDiagRootDoesNotFollowProviderLogSymlink: root reads provider.log
// only when it is a real file in the state directory.
func TestDiagRootDoesNotFollowProviderLogSymlink(t *testing.T) {
	diagActAsRoot(t)
	base := diagRealTempDir(t)
	state := filepath.Join(base, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(base, "other.txt")
	diagWriteTestFile(t, other, "private line\n")
	log := filepath.Join(state, "provider.log")
	diagSymlink(t, other, log)
	p := Provider{StateDir: state, Binary: "/x/diag-root-test-no-such-log"}

	if text, source := collectDiagLogs(p); strings.Contains(text, "private line") {
		t.Fatalf("root read the target of a symlink at provider.log (source %s)", source)
	}

	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	diagWriteTestFile(t, log, "ordinary line\n")
	text, source := collectDiagLogs(p)
	if !strings.Contains(text, "ordinary line") || source != log {
		t.Fatalf("regular provider.log = %q from %q, want its line from %s", text, source, log)
	}
}

// TestDiagRootLogPathRefusesSymlinks: no part of a log path root opens for
// the provider account may be a symlink.
func TestDiagRootLogPathRefusesSymlinks(t *testing.T) {
	base := diagRealTempDir(t)
	logs := filepath.Join(base, "logs")
	if err := os.Mkdir(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	diagWriteTestFile(t, filepath.Join(logs, "a.log"), "ordinary line\n")
	diagSymlink(t, filepath.Join(logs, "a.log"), filepath.Join(base, "leaf.log"))
	diagSymlink(t, logs, filepath.Join(base, "linkdir"))
	account, err := openStateDirHandle(base)
	if err != nil {
		t.Fatal(err)
	}
	defer account.Close()

	f, err := diagOpenLogForAccount(filepath.Join(logs, "a.log"), account)
	if err != nil {
		t.Fatalf("plain log path refused: %v", err)
	}
	f.Close()
	for _, path := range []string{filepath.Join(base, "leaf.log"), filepath.Join(base, "linkdir", "a.log"), "a.log", "/"} {
		if f, err := diagOpenLogForAccount(path, account); err == nil {
			f.Close()
			t.Errorf("%s was opened", path)
		}
	}
}

func TestAccountHasAccess(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		mode, fileUID, fileGID, uid, gid uint32
		bit                              uint32
		want                             bool
	}{
		{"owner reads", 0o600, 10, 10, 10, 10, 4, true},
		{"owner without the bit", 0o044, 10, 10, 10, 10, 4, false},
		{"group reads", 0o640, 0, 10, 10, 10, 4, true},
		{"group without the bit", 0o604, 0, 10, 10, 10, 4, false},
		{"others read", 0o644, 0, 0, 10, 10, 4, true},
		{"private to root", 0o600, 0, 0, 10, 10, 4, false},
		{"directory search", 0o711, 0, 0, 10, 10, 1, true},
		{"directory private to root", 0o700, 0, 0, 10, 10, 1, false},
		{"root account", 0o000, 10, 10, 0, 0, 4, true},
	} {
		if got := accountHasAccess(tc.mode, tc.fileUID, tc.fileGID, tc.uid, []uint32{tc.gid}, tc.bit); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestDiagRootReadsOnlyWhatTheAccountMayRead needs real root: files that only
// root may read stay out of the bundle, whichever way they are reached.
func TestDiagRootReadsOnlyWhatTheAccountMayRead(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to own files as another account")
	}
	const uid = 1
	base, err := os.MkdirTemp("/tmp", "diagroot")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(base, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(state, uid, uid); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(state, "provider.log")
	diagWriteTestFile(t, log, "root only line\n")
	p := Provider{StateDir: state, Binary: "/x/diag-root-test-no-such-log"}
	if text, _ := collectDiagLogs(p); strings.Contains(text, "root only line") {
		t.Fatal("a file private to root was read for the provider account")
	}
	account, err := openStateDirHandle(state)
	if err != nil {
		t.Fatal(err)
	}
	defer account.Close()
	if f, err := diagOpenOutputForAccount(log, account); err == nil {
		f.Close()
		t.Fatal("process output private to root was opened for the provider account")
	}
	if err := os.Chown(log, uid, uid); err != nil {
		t.Fatal(err)
	}
	if text, _ := collectDiagLogs(p); !strings.Contains(text, "root only line") {
		t.Fatal("the account's own log was not read")
	}
	f, err := diagOpenOutputForAccount(log, account)
	if err != nil {
		t.Fatalf("the account's own process output was refused: %v", err)
	}
	f.Close()
}

// TestDiagRootRefusesHardLinkedRead: a hard link in the state directory can
// name a file elsewhere that the provider account cannot reach. Root refuses
// it on both the state read and the walked log path; an ordinary user's own
// read still works.
func TestDiagRootRefusesHardLinkedRead(t *testing.T) {
	base := diagRealTempDir(t)
	state := filepath.Join(base, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside.txt")
	diagWriteTestFile(t, outside, "outside line\n")
	link := filepath.Join(state, "provider.log")
	if err := os.Link(outside, link); err != nil {
		t.Skipf("hardlink not permitted here: %v", err)
	}
	h, err := openStateDirHandle(state)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	prev := diagToolIsRoot
	diagToolIsRoot = func() bool { return false }
	f, err := h.openReadable("provider.log")
	diagToolIsRoot = prev
	if err != nil {
		t.Fatalf("an ordinary read of its own file was refused: %v", err)
	}
	f.Close()

	diagActAsRoot(t)
	if f, err := h.openReadable("provider.log"); err == nil {
		f.Close()
		t.Fatal("root read a hard-linked state file")
	} else if !strings.Contains(err.Error(), "hard link") {
		t.Fatalf("unexpected error: %v", err)
	}
	account, err := openStateDirHandle(base)
	if err != nil {
		t.Fatal(err)
	}
	defer account.Close()
	if f, err := diagOpenLogForAccount(link, account); err == nil {
		f.Close()
		t.Fatal("root opened a hard-linked log path")
	} else if !strings.Contains(err.Error(), "hard link") {
		t.Fatalf("unexpected log path error: %v", err)
	}
}
