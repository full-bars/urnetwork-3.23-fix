package urnettools

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func diagChmodACL(t *testing.T, path, entry string) {
	t.Helper()
	if out, err := exec.Command("/bin/chmod", "+a", entry, path).CombinedOutput(); err != nil {
		t.Fatalf("chmod +a %q: %v: %s", entry, err, out)
	}
	t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-N", path).Run() })
}

// A deny entry wins over the mode bits that would let the account read.
func TestDiagDarwinFileACLDenyRefusesRead(t *testing.T) {
	h, path := diagAccessFixture(t, 0o644)
	diagStubGroups(t, []uint32{h.gid + 1})
	if !diagCanRead(h) {
		t.Fatal("a readable file without an ACL was refused")
	}
	diagChmodACL(t, path, "everyone allow read")
	if !diagCanRead(h) {
		t.Fatal("an allow entry refused the file")
	}
	diagChmodACL(t, path, "everyone deny delete")
	if !diagCanRead(h) {
		t.Fatal("a deny entry for delete refused the read")
	}
	diagChmodACL(t, path, "group:staff deny read")
	if diagCanRead(h) {
		t.Fatal("a file whose ACL denies reading was read")
	}
}

func TestDiagDarwinDirectoryACLDenyRefusesSearch(t *testing.T) {
	h, path := diagAccessFixture(t, 0o644)
	diagStubGroups(t, []uint32{h.gid + 1})
	diagChmodACL(t, filepath.Dir(path), "group:staff deny search")
	f, err := diagOpenLogForAccount(path, h)
	if err == nil {
		f.Close()
		t.Fatal("a directory whose ACL denies search was entered")
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
}
