package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeDirectoryTestFile(t *testing.T, dir, name string, modTime time.Time) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSweepExtenderDirectoryOrphans(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	old := now.Add(-2 * time.Hour)

	orphan := writeDirectoryTestFile(t, dir, extenderDirectoryFileName+".123.tmp", old)
	kept := []string{
		writeDirectoryTestFile(t, dir, extenderDirectoryFileName+".456.tmp", now.Add(-time.Minute)),
		writeDirectoryTestFile(t, dir, extenderDirectoryFileName+".789.tmp", now.Add(time.Hour)),
		writeDirectoryTestFile(t, dir, extenderDirectoryFileName, old),
		writeDirectoryTestFile(t, dir, extenderDirectoryFileName+".bak", old),
		writeDirectoryTestFile(t, dir, "other.json.1.tmp", old),
	}
	link := filepath.Join(dir, extenderDirectoryFileName+".link.tmp")
	if err := os.Symlink(kept[2], link); err == nil {
		kept = append(kept, link)
	}

	if n := sweepExtenderDirectoryOrphans(dir, now); n != 1 {
		t.Fatalf("removed %d files, want 1", n)
	}
	if _, err := os.Lstat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan still present: %v", err)
	}
	for _, path := range kept {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("%s was removed: %v", path, err)
		}
	}
}

// A save in progress must survive a sweep, even one whose clock says the file is old.
func TestSweepKeepsTheFileAWriterHolds(t *testing.T) {
	dir := t.TempDir()
	store := extenderDirectoryFileStore{path: filepath.Join(dir, extenderDirectoryFileName)}
	later := time.Now().Add(100 * time.Hour)

	err := store.SaveStream(func(w io.Writer) error {
		if n := sweepExtenderDirectoryOrphans(dir, later); n != 0 {
			t.Errorf("sweep removed %d files under a live writer", n)
		}
		_, err := w.Write([]byte("saved"))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.Load()
	if err != nil || string(b) != "saved" {
		t.Fatalf("Load() = %q, %v", b, err)
	}
}

func TestSweepUsesLiteralStateDirectory(t *testing.T) {
	root := t.TempDir()
	dir, sibling := filepath.Join(root, "state[1]"), filepath.Join(root, "state1")
	now := time.Now()
	old := now.Add(-2 * time.Hour)
	for _, d := range []string{dir, sibling} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	name := extenderDirectoryFileName + ".123.tmp"
	orphan := writeDirectoryTestFile(t, dir, name, old)
	other := writeDirectoryTestFile(t, sibling, name, old)
	backup := writeDirectoryTestFile(t, dir, extenderDirectoryFileName+".backup.tmp", old)
	if sweepExtenderDirectoryOrphans(dir, now) != 1 {
		t.Fatal("expected exactly one orphan")
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("orphan remains")
	}
	for _, path := range []string{other, backup} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}
