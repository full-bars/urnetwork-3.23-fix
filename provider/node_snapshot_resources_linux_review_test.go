//go:build linux

package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestCountOpenFDsMatchesReadDir(t *testing.T) {
	// Open a known batch of descriptors, then check the syscall counter
	// against the directory listing it replaces. The baseline is taken
	// before and after so unrelated descriptors cannot skew the delta,
	// and the final comparison checks the counter tracks each additional
	// pair exactly.
	baseline := countOpenFDs()
	var files []*os.File
	for i := 0; i < 50; i++ {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, r, w)
	}
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	if got := countOpenFDs(); got != baseline+100 {
		t.Fatalf("countOpenFDs = %d, want baseline %d plus 100 pipe ends", got, baseline)
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	// ReadDir holds one descriptor of its own open while it lists.
	if want := uint64(len(entries) - 1); countOpenFDs() != want {
		t.Fatalf("countOpenFDs = %d, ReadDir-derived count = %d", countOpenFDs(), want)
	}
}

func TestPidsCgroupPath(t *testing.T) {
	for _, c := range []struct{ line, want string }{
		{"0::/user.slice/session.scope", "/user.slice/session.scope"},
		{"4:cpu,pids:/test", "/test"},
		{"5:cpu:/wrong", ""},
		{"bad", ""},
	} {
		if got := pidsCgroupPath(c.line); got != c.want {
			t.Errorf("%q: %q", c.line, got)
		}
	}
}

func TestPidsMaxWithinInheritsTightestLimit(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "parent", "child")
	if err := os.MkdirAll(child, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "parent", "pids.max"), []byte("100\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"max", "200", "50"} {
		if err := os.WriteFile(filepath.Join(child, "pids.max"), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		want := uint64(100)
		if value == "50" {
			want = 50
		}
		if got := pidsMaxWithin(root, "/parent/child"); got != want {
			t.Fatalf("child %s: got %d, want %d", value, got, want)
		}
	}
}

// direntTestBuffer builds one getdents64 buffer holding the given names,
// with d_reclen encoded in the given byte order, the way a kernel of that
// endianness would emit it.
func direntTestBuffer(order binary.ByteOrder, names ...string) []byte {
	var buf []byte
	for _, name := range names {
		reclen := 19 + len(name) + 1 // header, name, NUL terminator
		rec := make([]byte, reclen)
		order.PutUint16(rec[16:18], uint16(reclen))
		copy(rec[19:], name)
		buf = append(buf, rec...)
	}
	return buf
}

func TestCountDirentsInByteOrders(t *testing.T) {
	names := []string{".", "..", "0", "1", "22", "333"}
	if got := countDirentsIn(direntTestBuffer(binary.LittleEndian, names...), binary.LittleEndian); got != 4 {
		t.Fatalf("little-endian count = %d, want 4", got)
	}
	if got := countDirentsIn(direntTestBuffer(binary.BigEndian, names...), binary.BigEndian); got != 4 {
		t.Fatalf("big-endian count = %d, want 4", got)
	}
	// The s390x failure mode: a big-endian kernel's record lengths read as
	// little-endian blow past the buffer and the parser counts nothing.
	if got := countDirentsIn(direntTestBuffer(binary.BigEndian, names...), binary.LittleEndian); got != 0 {
		t.Fatalf("mismatched-endian count = %d, want 0", got)
	}
}
