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
