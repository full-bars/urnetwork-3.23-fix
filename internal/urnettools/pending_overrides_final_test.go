//go:build unix

package urnettools

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s blocked on a FIFO", what)
	}
}

func plantFifo(t *testing.T, dir, name string) {
	t.Helper()
	fifo := filepath.Join(dir, name)
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	t.Cleanup(func() {
		if f, err := os.OpenFile(fifo, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
			f.Close()
		}
	})
}

func TestReadRejectedPendingOverridesDoesNotBlockOnAFifo(t *testing.T) {
	dir := t.TempDir()
	plantFifo(t, dir, rejectedPendingOverridesFile)
	within(t, "readRejectedPendingOverrides", func() {
		if got := readRejectedPendingOverrides(Provider{StateDir: dir}); got != nil {
			t.Errorf("read %d entries from a FIFO", len(got))
		}
	})
}

// The status path pins the state dir and refuses a symlink at the leaf, like
// every other state read.
func TestReadRejectedPendingOverridesRefusesASymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "elsewhere.json")
	if err := os.WriteFile(target, []byte(`[{"op":"set","key":"k","reason":"r","at":"t"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, rejectedPendingOverridesFile)); err != nil {
		t.Fatal(err)
	}
	if got := readRejectedPendingOverrides(Provider{StateDir: dir}); got != nil {
		t.Fatalf("followed a symlink and read %d entries", len(got))
	}
}

func TestReadRejectedPendingOverridesPinsStateDirectory(t *testing.T) {
	root := t.TempDir()
	realDir := filepath.Join(root, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := `[{"op":"set","key":"k","reason":"r","at":"t"}]`
	if err := os.WriteFile(filepath.Join(realDir, rejectedPendingOverridesFile), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(root, "state")
	if err := os.Symlink(realDir, stateDir); err != nil {
		t.Fatal(err)
	}
	if got := readRejectedPendingOverrides(Provider{StateDir: stateDir}); got != nil {
		t.Fatalf("read %d entries through a state-directory symlink", len(got))
	}
}

func TestReadStoredControlValueDoesNotBlockOnAFifo(t *testing.T) {
	dir := t.TempDir()
	plantFifo(t, dir, providerStateFile)
	var err error
	within(t, "readStoredControlValue", func() { _, _, err = readStoredControlValue(Provider{StateDir: dir}, "node_name") })
	if err == nil {
		t.Fatal("a FIFO state file read as a clean miss, want an error")
	}
}

func TestReadStoredControlValueReportsACorruptFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, providerStateFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readStoredControlValue(Provider{StateDir: dir}, "node_name"); err == nil {
		t.Fatal("a corrupt state file read as a clean miss, want an error")
	}
}
