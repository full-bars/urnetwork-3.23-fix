//go:build linux

package main

import (
	"os"
	"testing"
)

func TestPipePendingCountsUnreadBytes(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if _, err := w.WriteString("12345\n"); err != nil {
		t.Fatal(err)
	}
	if got := pipePending(r); got != 6 {
		t.Fatalf("pending = %d, want 6", got)
	}
}
