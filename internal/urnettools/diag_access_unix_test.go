//go:build unix

package urnettools

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// diagStrangerUID is an account that does not exist on a test host.
const diagStrangerUID = 3999999

// diagAccessFixture makes a directory with one file of the given mode, and a
// handle that acts for another account than the file's owner while the
// directory's group is the file's group.
func diagAccessFixture(t *testing.T, mode os.FileMode) (*stateDirHandle, string) {
	t.Helper()
	base := diagRealTempDir(t)
	// The directories above the test's own are not ours to open up.
	for dir := filepath.Dir(filepath.Dir(base)); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err != nil || info.Mode().Perm()&0o001 == 0 {
			t.Skipf("%s cannot be searched by another account", dir)
		}
	}
	// Let another account search the way down to the file.
	for _, dir := range []string{filepath.Dir(base), base} {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(base, "provider.log")
	diagWriteTestFile(t, path, "a line\n")
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	h, err := openStateDirHandle(base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	h.uid, h.gid = diagStrangerUID, st.Gid
	return h, path
}

func diagCanRead(h *stateDirHandle) bool {
	f, err := h.openReadable("provider.log")
	if err != nil {
		return false
	}
	f.Close()
	return true
}

// The group of the state directory says nothing about the groups of its owner.
func TestDiagDirectoryGroupIsNotMembership(t *testing.T) {
	h, _ := diagAccessFixture(t, 0o640)
	if diagCanRead(h) {
		t.Fatal("a group-only file was read for an account that is not known to be in the group")
	}
}

func diagStubGroups(t *testing.T, groups []uint32) {
	t.Helper()
	prev := diagAccountGroups
	diagAccountGroups = func(uint32) []uint32 { return groups }
	t.Cleanup(func() { diagAccountGroups = prev })
}

// A member of the file's group, primary or supplementary, keeps its read and
// its search of the directories on the way to a log.
func TestDiagAccountGroupsGrantAccess(t *testing.T) {
	h, path := diagAccessFixture(t, 0o640)
	diagStubGroups(t, []uint32{h.gid + 1, h.gid})
	if !diagCanRead(h) {
		t.Fatal("a member of the file's group was refused")
	}
	if err := os.Chmod(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	f, err := diagOpenLogForAccount(path, h)
	if err != nil {
		t.Fatalf("a member of the directory's group was refused: %v", err)
	}
	f.Close()

	diagStubGroups(t, []uint32{h.gid + 1})
	if diagCanRead(h) {
		t.Fatal("a group-only file was read for an account outside the group")
	}
	if f, err := diagOpenLogForAccount(path, h); err == nil {
		f.Close()
		t.Fatal("a group-only directory was searched for an account outside the group")
	}
}

// With unknown groups a file is read only when either class would allow it.
func TestDiagUnknownGroupsNeedBothClasses(t *testing.T) {
	for mode, want := range map[os.FileMode]bool{0o640: false, 0o604: false, 0o644: true} {
		h, _ := diagAccessFixture(t, mode)
		diagStubGroups(t, nil)
		if got := diagCanRead(h); got != want {
			t.Errorf("mode %o: read %v, want %v", mode, got, want)
		}
	}
}
