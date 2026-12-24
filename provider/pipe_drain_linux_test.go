package main

import (
	"io"
	"os"
	"testing"
	"time"
)

func TestPipeDrainCountsWhatItReads(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	conn, err := r.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var d pipeDrain
	if _, err := w.WriteString("12345\n"); err != nil {
		t.Fatal(err)
	}
	if got := pipePending(r); got != 6 {
		t.Fatalf("pending = %d, want 6", got)
	}
	buf := make([]byte, 64)
	if n, err := d.readFrom(conn, buf); n != 6 || err != nil {
		t.Fatalf("read = %d, %v, want 6 bytes", n, err)
	}
	if got := d.snapshot(func() int { return pipePending(r) }); got != 6 {
		t.Fatalf("snapshot = %d, want 6", got)
	}
	w.Close()
	if _, err := d.readFrom(conn, buf); err != io.EOF {
		t.Fatalf("closed pipe returned %v, want EOF", err)
	}
}

func TestPipeDrainSnapshotHoldsOffTheReader(t *testing.T) {
	var d pipeDrain
	d.wait(func() int {
		if d.mu.TryLock() {
			d.mu.Unlock()
			t.Error("the reader could take bytes during the snapshot")
		}
		return 0
	}, time.Second)
}
