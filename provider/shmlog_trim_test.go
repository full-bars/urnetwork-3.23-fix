//go:build linux

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// openTestLog opens a temp file the way the RAM logger does, so the tests
// exercise the real descriptor flags rather than a convenient read-write one.
func openTestLog(t *testing.T, flags int) (*os.File, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "urnetwork.log")
	f, err := os.OpenFile(path, os.O_CREATE|flags|os.O_APPEND, 0644)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { f.Close() })
	return f, path
}

// writeLines fills the file with numbered lines until it exceeds size.
func writeLines(t *testing.T, f *os.File, size int64) {
	t.Helper()
	for i := 0; ; i++ {
		if _, err := fmt.Fprintf(f, "line %06d padding padding padding padding padding\n", i); err != nil {
			t.Fatalf("write: %v", err)
		}
		fi, err := f.Stat()
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if fi.Size() > size {
			return
		}
	}
}

// TestTrimRAMLogKeepsNewestContent is the regression test for the defect that
// shipped: the trim wrote back a zero-filled buffer, so the file kept its size
// in RAM and lost every byte of content. Assert on the CONTENT, not the size —
// a size check alone passes against a file full of NULs.
func TestTrimRAMLogKeepsNewestContent(t *testing.T) {
	f, path := openTestLog(t, os.O_RDWR)
	const maxSize = 64 * 1024
	writeLines(t, f, maxSize)

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read before: %v", err)
	}
	lastLine := lastCompleteLine(before)

	if err := trimRAMLog(f, maxSize, shmLogTrimRatio); err != nil {
		t.Fatalf("trim: %v", err)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after: %v", err)
	}

	if bytes.IndexByte(after, 0) >= 0 {
		t.Fatalf("trimmed file contains NUL bytes: the kept region was not read back (first NUL at %d of %d)",
			bytes.IndexByte(after, 0), len(after))
	}
	if len(after) >= len(before) {
		t.Errorf("file did not shrink: %d -> %d", len(before), len(after))
	}
	if !bytes.Contains(after, []byte(lastLine)) {
		t.Errorf("newest line %q missing after trim", lastLine)
	}
	if bytes.Contains(after, []byte("line 000000 ")) {
		t.Error("oldest line survived the trim")
	}
	if !bytes.HasPrefix(after, []byte("line ")) {
		t.Errorf("file starts mid-line: %q", string(after[:min(40, len(after))]))
	}
}

// TestTrimRAMLogFailsClosedOnWriteOnlyFD pins the fail-closed contract against
// the exact descriptor that caused the incident. A write-only fd cannot be read
// back, so the trim must report the error and leave the file untouched rather
// than replacing its contents with padding.
func TestTrimRAMLogFailsClosedOnWriteOnlyFD(t *testing.T) {
	f, path := openTestLog(t, os.O_WRONLY)
	const maxSize = 32 * 1024
	writeLines(t, f, maxSize)

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read before: %v", err)
	}

	err = trimRAMLog(f, maxSize, shmLogTrimRatio)
	if err == nil {
		t.Fatal("trim on a write-only descriptor returned nil error")
	}
	if !strings.Contains(err.Error(), "read newest") {
		t.Errorf("error does not name the failing step: %v", err)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("file was modified despite the failed read: %d bytes -> %d bytes", len(before), len(after))
	}
	if bytes.IndexByte(after, 0) >= 0 {
		t.Error("file contains NUL bytes: the failed trim wrote padding")
	}
}

// TestTrimRAMLogUnderCapIsNoOp asserts the common path does nothing at all.
// The trimmer runs every 5 seconds for the life of the process.
func TestTrimRAMLogUnderCapIsNoOp(t *testing.T) {
	f, path := openTestLog(t, os.O_RDWR)
	if _, err := f.WriteString("short\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := trimRAMLog(f, 64*1024, shmLogTrimRatio); err != nil {
		t.Fatalf("trim: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(b) != "short\n" {
		t.Errorf("under-cap file changed: %q", string(b))
	}
}

// TestTrimRAMLogAppendsAfterTrim covers the sequence that actually happens in
// production: the writer keeps appending through the same descriptor after a
// trim. O_APPEND means the offset is irrelevant, but a regression that dropped
// O_APPEND or reintroduced a Seek would strand writes past a NUL hole.
func TestTrimRAMLogAppendsAfterTrim(t *testing.T) {
	f, path := openTestLog(t, os.O_RDWR)
	const maxSize = 32 * 1024
	writeLines(t, f, maxSize)

	if err := trimRAMLog(f, maxSize, shmLogTrimRatio); err != nil {
		t.Fatalf("trim: %v", err)
	}
	if _, err := f.WriteString("after the trim\n"); err != nil {
		t.Fatalf("write after trim: %v", err)
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if bytes.IndexByte(b, 0) >= 0 {
		t.Fatalf("hole in file after post-trim append (first NUL at %d of %d)", bytes.IndexByte(b, 0), len(b))
	}
	if !bytes.HasSuffix(b, []byte("after the trim\n")) {
		t.Error("post-trim write did not land at end of file")
	}
}

// TestTrimRAMLogRepeatedTrimsStayBounded runs the loop the goroutine runs, so a
// drift that grows the file across cycles cannot pass.
func TestTrimRAMLogRepeatedTrimsStayBounded(t *testing.T) {
	f, path := openTestLog(t, os.O_RDWR)
	const maxSize = 16 * 1024

	for cycle := 0; cycle < 6; cycle++ {
		writeLines(t, f, maxSize)
		if err := trimRAMLog(f, maxSize, shmLogTrimRatio); err != nil {
			t.Fatalf("cycle %d: %v", cycle, err)
		}
		fi, err := f.Stat()
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if fi.Size() > maxSize {
			t.Fatalf("cycle %d: size %d exceeds cap %d after trim", cycle, fi.Size(), maxSize)
		}
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if bytes.IndexByte(b, 0) >= 0 {
		t.Error("NUL bytes accumulated across trim cycles")
	}
}

// TestTrimRAMLogRejectsBadRatio guards the arithmetic: ratio 1 would compute a
// zero-byte keep and ratio 0 would divide by zero.
func TestTrimRAMLogRejectsBadRatio(t *testing.T) {
	f, _ := openTestLog(t, os.O_RDWR)
	writeLines(t, f, 8*1024)
	for _, ratio := range []int64{0, 1, -3} {
		if err := trimRAMLog(f, 8*1024, ratio); err == nil {
			t.Errorf("ratio %d accepted", ratio)
		}
	}
}

func TestTrimRAMLogNilFile(t *testing.T) {
	if err := trimRAMLog(nil, 1024, shmLogTrimRatio); err != nil {
		t.Errorf("nil file: %v", err)
	}
}

// TestReportTrimFailureWarnsOnce asserts the warning does not become the log
// spam it is reporting on: the trimmer retries every 5 seconds forever.
func TestReportTrimFailureWarnsOnce(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer r.Close()

	var warned bool
	var warnTime time.Time
	for i := 0; i < 5; i++ {
		reportTrimFailure(w, &warned, &warnTime, "/dev/shm/test.log", fmt.Errorf("bad file descriptor"))
	}
	w.Close()

	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read pipe: %v", err)
	}
	if n := bytes.Count(out, []byte("cannot trim")); n != 1 {
		t.Errorf("warned %d times, want 1: %q", n, string(out))
	}
}

func lastCompleteLine(b []byte) string {
	trimmed := bytes.TrimRight(b, "\n")
	if i := bytes.LastIndexByte(trimmed, '\n'); i >= 0 {
		return string(trimmed[i+1:])
	}
	return string(trimmed)
}

// TestTrimRAMLogByRenameKeepsTheTailAndSwapsTheFile pins the rename trim: the
// oversized log is replaced by a smaller one that holds the newest lines, the
// cut lands on a line boundary, and the temporary sibling is gone afterwards.
// It is the variant the logger uses so the writer's lock is never held across
// the copy.
func TestTrimRAMLogByRenameKeepsTheTailAndSwapsTheFile(t *testing.T) {
	f, path := openTestLog(t, os.O_RDWR)
	writeLines(t, f, 64*1024)
	f.Close()

	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	trimmed, err := trimRAMLogByRename(path, 16*1024, 3)
	if err != nil {
		t.Fatalf("trim: %v", err)
	}
	if !trimmed {
		t.Fatal("an oversized log reported nothing trimmed")
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat after trim: %v", err)
	}
	if after.Size() >= before.Size() {
		t.Fatalf("trim left %d bytes of %d; nothing was reclaimed", after.Size(), before.Size())
	}
	if after.Size() > 16*1024 {
		t.Fatalf("trim left %d bytes, over the %d cap", after.Size(), 16*1024)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) == 0 || body[0] == '\n' {
		t.Fatalf("trimmed log starts with an empty line; the partial first line must be dropped")
	}
	if !strings.HasSuffix(string(body), "\n") {
		t.Fatalf("trimmed log does not end on a line boundary")
	}
	if _, err := os.Stat(path + ".trim"); !os.IsNotExist(err) {
		t.Fatalf("the temporary trim file survived: %v", err)
	}
}

// TestTrimRAMLogByRenameLeavesASmallLogAlone: an unremarkable file is not an
// error and is not rewritten, so the reader never loses a byte to a no-op trim.
func TestTrimRAMLogByRenameLeavesASmallLogAlone(t *testing.T) {
	f, path := openTestLog(t, os.O_RDWR)
	f.WriteString("one line\n")
	f.Close()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	trimmed, err := trimRAMLogByRename(path, 1024, 3)
	if err != nil {
		t.Fatalf("trim: %v", err)
	}
	if trimmed {
		t.Fatal("a small log reported a trim")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("a no-op trim changed the file: %q -> %q", before, after)
	}
}

// TestTrimRAMLogByRenameRejectsABadRatio keeps the guard the in-place trim has.
func TestTrimRAMLogByRenameRejectsABadRatio(t *testing.T) {
	f, path := openTestLog(t, os.O_RDWR)
	f.WriteString("one line\n")
	f.Close()
	if _, err := trimRAMLogByRename(path, 1024, 1); err == nil {
		t.Fatal("ratio 1 accepted; the kept share would be the whole file")
	}
}

// writeRestartDelimiter writes the provider start delimiter the same way the
// RAM logger does, with a leading newline.
func writeRestartDelimiter(t *testing.T, f *os.File, delimiter string) {
	t.Helper()
	if _, err := fmt.Fprintf(f, "\n%s\n", delimiter); err != nil {
		t.Fatalf("write delimiter: %v", err)
	}
}

// TestTrimRAMLogKeepsNewestRestartDelimiter covers the shakedown freshness
// gate: the delimiter marking the current provider run can be older than the
// kept tail, and dropping it closes the gate. With a small cap the trim must
// carry the newest complete delimiter line forward with the kept bytes.
func TestTrimRAMLogKeepsNewestRestartDelimiter(t *testing.T) {
	f, path := openTestLog(t, os.O_RDWR)
	const maxSize = 4 * 1024
	const delimiter = "--- provider restarted at 2026-01-02T03:04:05Z ---"
	writeRestartDelimiter(t, f, delimiter)
	writeLines(t, f, 4*maxSize)

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read before: %v", err)
	}
	keep := int64(len(before)) * (shmLogTrimRatio - 1) / shmLogTrimRatio
	if maxKeep := int64(maxSize) * (shmLogTrimRatio - 1) / shmLogTrimRatio; keep > maxKeep {
		keep = maxKeep
	}
	delimiterPos := int64(bytes.LastIndex(before, []byte(delimiter)))
	if delimiterPos < 0 || delimiterPos >= int64(len(before))-keep {
		t.Fatalf("test setup: delimiter at %d is not older than the kept tail starting at %d", delimiterPos, int64(len(before))-keep)
	}

	if err := trimRAMLog(f, maxSize, shmLogTrimRatio); err != nil {
		t.Fatalf("trim: %v", err)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after: %v", err)
	}
	if !bytes.HasPrefix(after, []byte("\n"+delimiter+"\n")) {
		t.Fatalf("trimmed log does not start with the newest restart delimiter: %q", string(after[:min(80, len(after))]))
	}
	if n := bytes.Count(after, []byte("--- provider restarted at ")); n != 1 {
		t.Errorf("restart delimiter count after trim = %d, want 1", n)
	}
	if len(after) > maxSize {
		t.Errorf("trimmed log with delimiter is %d bytes, over the %d cap", len(after), maxSize)
	}
}

// TestTrimRAMLogByRenameKeepsNewestRestartDelimiter is the rename-trim
// counterpart: the active main-log path must also retain the newest
// delimiter when it lies before the kept tail.
func TestTrimRAMLogByRenameKeepsNewestRestartDelimiter(t *testing.T) {
	f, path := openTestLog(t, os.O_RDWR)
	const maxSize = 4 * 1024
	const delimiter = "--- provider restarted at 2026-01-02T03:04:05Z ---"
	writeRestartDelimiter(t, f, delimiter)
	writeLines(t, f, 4*maxSize)
	f.Close()

	trimmed, err := trimRAMLogByRename(path, maxSize, shmLogTrimRatio)
	if err != nil {
		t.Fatalf("trim: %v", err)
	}
	if !trimmed {
		t.Fatal("an oversized log reported nothing trimmed")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after: %v", err)
	}
	if !bytes.HasPrefix(after, []byte("\n"+delimiter+"\n")) {
		t.Fatalf("trimmed log does not start with the newest restart delimiter: %q", string(after[:min(80, len(after))]))
	}
	if n := bytes.Count(after, []byte("--- provider restarted at ")); n != 1 {
		t.Errorf("restart delimiter count after trim = %d, want 1", n)
	}
	if len(after) > maxSize {
		t.Errorf("trimmed log with delimiter is %d bytes, over the %d cap", len(after), maxSize)
	}
}

// TestTrimRAMLogUnderCapWithRestartDelimiterIsNoOp ensures the delimiter
// carry-over never rewrites an under-cap log.
func TestTrimRAMLogUnderCapWithRestartDelimiterIsNoOp(t *testing.T) {
	f, path := openTestLog(t, os.O_RDWR)
	const delimiter = "--- provider restarted at 2026-01-02T03:04:05Z ---"
	writeRestartDelimiter(t, f, delimiter)
	if _, err := f.WriteString("short\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read before: %v", err)
	}
	if err := trimRAMLog(f, 64*1024, shmLogTrimRatio); err != nil {
		t.Fatalf("trim: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("under-cap log changed: %q -> %q", before, after)
	}
}

// TestTrimRAMLogByRenameIsSilentOnTheReplacement pins the fact the trimmer has
// to work around: after a rename the path holds a small file, so the next pass
// reports "not trimmed". That is why the descriptor swap is driven by a
// pending-swap flag rather than by this return value, and why a reopen that
// failed once is retried even though there is nothing left to trim.
func TestTrimRAMLogByRenameIsSilentOnTheReplacement(t *testing.T) {
	f, path := openTestLog(t, os.O_RDWR)
	writeLines(t, f, 64*1024)
	f.Close()

	trimmed, err := trimRAMLogByRename(path, 16*1024, 3)
	if err != nil || !trimmed {
		t.Fatalf("first trim = %v, %v; want a trim", trimmed, err)
	}
	trimmed, err = trimRAMLogByRename(path, 16*1024, 3)
	if err != nil {
		t.Fatal(err)
	}
	if trimmed {
		t.Fatal("the replacement reported another trim; then a failed reopen would never be retried on this signal")
	}
}
