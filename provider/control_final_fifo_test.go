//go:build linux || darwin || freebsd || openbsd

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// makeFifoNamed plants a FIFO at dir/name and unblocks a stuck opener at
// cleanup, so a failing run does not leak a goroutine.
func makeFifoNamed(t *testing.T, dir, name string) string {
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
	return fifo
}

// returnsWithin runs fn and fails the test when it does not return in time.
func returnsWithin(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s blocked on a FIFO", what)
	}
}

// A queue file or refusal archive that is a FIFO must never be opened for a
// blocking read while the queue lock is held.
func TestFinalFifoQueueAndArchiveReadersDoNotBlock(t *testing.T) {
	t.Run("supersede fresh queue", func(t *testing.T) {
		dir := t.TempDir()
		path := makeFifoNamed(t, dir, controlQueueFile)
		var err error
		returnsWithin(t, "supersedeFreshQueueOps", func() {
			_, err = supersedeFreshQueueOps(path, map[string]bool{"node_name": true})
		})
		if err == nil {
			t.Fatal("a FIFO queue file must fail the rewrite")
		}
	})
	t.Run("queue backup", func(t *testing.T) {
		dir := t.TempDir()
		path := makeFifoNamed(t, dir, controlQueueFile)
		returnsWithin(t, "readControlQueueFile", func() { readControlQueueFile(path) })
	})
	t.Run("archive probe", func(t *testing.T) {
		dir := t.TempDir()
		makeFifoNamed(t, dir, pendingOverridesRejectedFile)
		var err error
		returnsWithin(t, "checkRejectedOverridesArchive", func() { err = checkRejectedOverridesArchive(dir) })
		if err == nil {
			t.Fatal("a FIFO archive must read as an error")
		}
	})
	t.Run("archive append", func(t *testing.T) {
		dir := t.TempDir()
		makeFifoNamed(t, dir, pendingOverridesRejectedFile)
		var err error
		returnsWithin(t, "recordRejectedPendingOverrides", func() {
			err = recordRejectedPendingOverrides(filepath.Join(dir, controlQueueFile), []rejectedPendingOverride{{Op: "set", Key: "k", Reason: "r"}})
		})
		if err == nil {
			t.Fatal("a FIFO archive must fail the append")
		}
	})
}
