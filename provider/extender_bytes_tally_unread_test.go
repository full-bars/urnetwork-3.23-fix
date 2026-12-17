package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A saved file that exists but cannot be read is never replaced by a count that
// began at zero. Once it can be read, the bytes counted meanwhile are added.
func TestExtenderBytesTallyKeepsAnUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file with no permissions")
	}
	path := filepath.Join(t.TempDir(), "tally.json")
	first := newExtenderBytesTally(path)
	first.Observe(bytesReading(1000, 0, 2000, 0))
	if err := first.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}

	second := newExtenderBytesTally(path)
	if err := second.Load(); err == nil {
		t.Fatal("an unreadable file loaded without an error")
	}
	second.Observe(bytesReading(30, 0, 40, 0))
	if err := second.Save(); err == nil {
		t.Fatal("a save went ahead over a file it could not read")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	check := newExtenderBytesTally(path)
	if err := check.Load(); err != nil {
		t.Fatalf("the saved file was damaged: %v (%s)", err, b)
	}
	if _, got := check.Lifetime(); got["tcp-443"].IngressBytes != 1000 || got["tcp-443"].EgressBytes != 2000 {
		t.Fatalf("the saved totals changed while the file was unreadable: %+v", got["tcp-443"])
	}

	if err := second.Save(); err != nil {
		t.Fatal(err)
	}
	final := newExtenderBytesTally(path)
	if err := final.Load(); err != nil {
		t.Fatal(err)
	}
	_, got := final.Lifetime()
	if c := got["tcp-443"]; c.IngressBytes != 1030 || c.EgressBytes != 2040 {
		t.Fatalf("totals after the file became readable = %+v, want 1030 in and 2040 out", c)
	}
}
