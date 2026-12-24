package urnettools

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

const diagNoACLID = 0xffffffff

type diagACLEntry struct {
	tag, perm uint16
	id        uint32
}

// diagACLBytes is the kernel's form of a POSIX access ACL.
func diagACLBytes(entries ...diagACLEntry) []byte {
	b := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range entries {
		b = binary.LittleEndian.AppendUint16(b, e.tag)
		b = binary.LittleEndian.AppendUint16(b, e.perm)
		b = binary.LittleEndian.AppendUint32(b, e.id)
	}
	return b
}

// diagStrangerACL gives the stranger account, and nobody else by name, perm.
func diagStrangerACL(owner, perm, other uint16) []byte {
	return diagACLBytes(
		diagACLEntry{0x01, owner, diagNoACLID},
		diagACLEntry{0x02, perm, diagStrangerUID},
		diagACLEntry{0x04, 0, diagNoACLID},
		diagACLEntry{0x10, 7, diagNoACLID},
		diagACLEntry{0x20, other, diagNoACLID},
	)
}

func diagSetACL(t *testing.T, path string, acl []byte) {
	t.Helper()
	if err := unix.Setxattr(path, "system.posix_acl_access", acl, 0); err != nil {
		if errors.Is(err, unix.ENOTSUP) {
			t.Skip("the test filesystem has no POSIX ACLs")
		}
		t.Fatal(err)
	}
}

// A named-user entry wins over the other bits, both ways.
func TestDiagFileACLDecidesRead(t *testing.T) {
	h, path := diagAccessFixture(t, 0o644)
	diagStubGroups(t, []uint32{h.gid + 1})
	diagSetACL(t, path, diagStrangerACL(6, 0, 4))
	if diagCanRead(h) {
		t.Fatal("a file whose ACL denies the account was read")
	}
	diagSetACL(t, path, diagStrangerACL(6, 4, 0))
	if !diagCanRead(h) {
		t.Fatal("a file whose ACL grants the account was refused")
	}
}

// The same holds for the search of a directory on the way to a log.
func TestDiagDirectoryACLDecidesSearch(t *testing.T) {
	h, path := diagAccessFixture(t, 0o644)
	diagStubGroups(t, []uint32{h.gid + 1})
	diagSetACL(t, filepath.Dir(path), diagStrangerACL(7, 0, 5))
	if f, err := diagOpenLogForAccount(path, h); err == nil {
		f.Close()
		t.Fatal("a directory whose ACL denies the account was searched")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
}

func TestDiagACLGrants(t *testing.T) {
	const fileGID, uid = 100, 200
	// Owning group none, group 300 read, others read.
	named := diagACLBytes(
		diagACLEntry{0x01, 6, diagNoACLID},
		diagACLEntry{0x04, 0, diagNoACLID},
		diagACLEntry{0x08, 4, 300},
		diagACLEntry{0x10, 4, diagNoACLID},
		diagACLEntry{0x20, 4, diagNoACLID},
	)
	masked := diagACLBytes(
		diagACLEntry{0x01, 6, diagNoACLID},
		diagACLEntry{0x02, 4, uid},
		diagACLEntry{0x04, 4, diagNoACLID},
		diagACLEntry{0x10, 0, diagNoACLID},
		diagACLEntry{0x20, 4, diagNoACLID},
	)
	for _, tc := range []struct {
		name   string
		acl    []byte
		groups []uint32
		want   bool
	}{
		{"a matching group entry grants", named, []uint32{300}, true},
		{"one of two matching group entries grants", named, []uint32{fileGID, 300}, true},
		{"a matching group entry without the bit shuts out the others bit", named, []uint32{fileGID}, false},
		{"no matching entry falls to others", named, []uint32{999}, true},
		{"unknown groups need every class", named, nil, false},
		{"the mask limits a named user", masked, []uint32{999}, false},
		{"a short value is refused", []byte{2, 0, 0}, []uint32{300}, false},
		{"an unknown version is refused", []byte{3, 0, 0, 0}, []uint32{300}, false},
	} {
		if got := diagACLGrants(tc.acl, fileGID, uid, tc.groups, 4); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
