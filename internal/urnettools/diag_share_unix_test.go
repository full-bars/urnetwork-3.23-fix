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

// TestDiagShareRefusesFIFO: a planted FIFO at an allowlisted name must
// make buildShareArchive fail fast, never block on opening it for read.
func TestDiagShareRefusesFIFO(t *testing.T) {
	root := t.TempDir()
	bundle := filepath.Join(root, "diag", "20261215T120000Z")
	if err := os.MkdirAll(bundle, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(bundle, "logs.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := buildTestShareArchive(bundle)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("buildShareArchive accepted a FIFO entry")
		} else if !strings.Contains(err.Error(), "logs.txt") {
			t.Errorf("error should name the FIFO entry: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("buildShareArchive blocked on a FIFO entry")
	}
}
