//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestControlSocketTightensExistingOwnedDirectory(t *testing.T) {
	path := setControlHome(t)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	b, err := newControlSocketBinder(newControlState())
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0700 {
		t.Fatalf("directory mode = %04o, want 0700", got)
	}
}
