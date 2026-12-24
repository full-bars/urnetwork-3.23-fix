//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestDiagOpenRegularFileRejectsFIFO: opening a planted FIFO for the
// log tail must fail fast instead of blocking with no writer.
func TestDiagOpenRegularFileRejectsFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "planted.log")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		f, err := diagOpenRegularFile(fifo)
		if err == nil {
			f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("diagOpenRegularFile accepted a FIFO")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("diagOpenRegularFile blocked on a FIFO")
	}

	real := filepath.Join(dir, "real.log")
	if err := os.WriteFile(real, []byte("first\ntool line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := diagOpenRegularFile(real)
	if err != nil {
		t.Fatalf("regular file rejected: %v", err)
	}
	text, rerr := diagTailLines(f, 10)
	f.Close()
	if rerr != nil || !strings.Contains(text, "tool line") {
		t.Errorf("tail of regular file = %q, %v", text, rerr)
	}
}
