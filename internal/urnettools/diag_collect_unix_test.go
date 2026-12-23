//go:build unix

package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func diagFileUID(t *testing.T, path string) uint32 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("%s: no Stat_t", path)
	}
	return st.Uid
}

// TestDiagChownHelpersSkipUnprivileged: without root the helpers must
// be no-ops (the invoker already owns what it creates), never errors.
func TestDiagChownHelpersSkipUnprivileged(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root exercises the real chown path")
	}
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(sub, "f.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := diagChownPathToOwner(dir, sub); err != nil {
		t.Errorf("dir chown unprivileged: %v", err)
	}
	if err := diagChownPathToOwner(dir, file); err != nil {
		t.Errorf("file chown unprivileged: %v", err)
	}
	if err := diagChownPathToOwner(filepath.Join(dir, "missing-owner"), file); err != nil {
		t.Errorf("chown with bogus owner dir unprivileged: %v", err)
	}
	if got, want := diagFileUID(t, sub), diagFileUID(t, dir); got != want {
		t.Errorf("sub uid = %d, want state dir uid %d", got, want)
	}
}

// TestDiagStuckBundleOwnedByStateOwner pins the invariant behind the
// root-run fix: whatever the tool creates under the state directory
// is owned by the state directory's owner, so a later unprivileged
// provider capture is never locked out of <state>/diag.
func TestDiagStuckBundleOwnedByStateOwner(t *testing.T) {
	stubDiagLogs(t, "recent log line\n", "test stub")
	dir := t.TempDir()
	_, _, err := runDiagForTest(t, nil, Provider{Unit: "urnetwork.service", StateDir: dir, Running: false})
	if err != nil {
		t.Fatalf("stuck collection: %v", err)
	}
	owner := diagFileUID(t, dir)
	diagRoot := filepath.Join(dir, "diag")
	if got := diagFileUID(t, diagRoot); got != owner {
		t.Errorf("diag root uid = %d, want state owner %d", got, owner)
	}
	entries, err := os.ReadDir(diagRoot)
	if err != nil || len(entries) != 1 {
		t.Fatalf("diag entries = %v, %v", entries, err)
	}
	bundle := filepath.Join(diagRoot, entries[0].Name())
	if got := diagFileUID(t, bundle); got != owner {
		t.Errorf("stuck bundle uid = %d, want state owner %d", got, owner)
	}
	for _, name := range []string{"summary.txt", "logs.txt", "host.txt", "settings.txt", "tool-notes.txt"} {
		if got := diagFileUID(t, filepath.Join(bundle, name)); got != owner {
			t.Errorf("%s uid = %d, want state owner %d", name, got, owner)
		}
	}
}

// TestDiagTailFileRefusesFIFO: tailing a planted FIFO must fail fast
// instead of blocking on open with no writer.
func TestDiagTailFileRefusesFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "planted.log")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := diagTailFile(fifo, 10)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("diagTailFile accepted a FIFO")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("diagTailFile blocked on a FIFO")
	}

	// A regular file tails normally, including through a symlink
	// (the /proc/<pid>/fd/1 source is a symlink to a regular file).
	real := filepath.Join(dir, "real.log")
	if err := os.WriteFile(real, []byte("first\ntool line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	text, err := diagTailFile(real, 10)
	if err != nil || !strings.Contains(text, "tool line") {
		t.Errorf("regular file tail = %q, %v", text, err)
	}
	link := filepath.Join(dir, "link.log")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	text, err = diagTailFile(link, 10)
	if err != nil || !strings.Contains(text, "tool line") {
		t.Errorf("symlink-to-regular tail = %q, %v", text, err)
	}
}
