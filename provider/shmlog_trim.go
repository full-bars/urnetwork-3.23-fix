//go:build linux

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// mainTrimWarned and impTrimWarned track failure state so warnings repeat at
// a bounded rate rather than being silenced permanently.
var (
	trimWarnMu       sync.Mutex
	mainTrimWarned   bool
	mainTrimWarnTime time.Time
	impTrimWarned    bool
	impTrimWarnTime  time.Time
)

const ramLogRestartPrefix = "--- provider restarted at "

// hasRAMLogRestartLine reports whether b contains a complete line starting
// with the provider restart delimiter.
func hasRAMLogRestartLine(b []byte) bool {
	marker := []byte(ramLogRestartPrefix)
	for offset := 0; offset < len(b); {
		i := bytes.Index(b[offset:], marker)
		if i < 0 {
			return false
		}
		pos := offset + i
		if (pos == 0 || b[pos-1] == '\n') && bytes.IndexByte(b[pos+len(marker):], '\n') >= 0 {
			return true
		}
		offset = pos + 1
	}
	return false
}

// findNewlineBefore returns the offset of the first newline in f[from:end).
func findNewlineBefore(f *os.File, from, end int64) (int64, bool, error) {
	const chunkSize int64 = 4096
	for from < end {
		n := end - from
		if n > chunkSize {
			n = chunkSize
		}
		buf := make([]byte, n)
		if _, err := f.ReadAt(buf, from); err != nil {
			return 0, false, fmt.Errorf("read log prefix: %w", err)
		}
		if i := bytes.IndexByte(buf, '\n'); i >= 0 {
			return from + int64(i), true, nil
		}
		from += n
	}
	return 0, false, nil
}

// findNewestRAMLogRestartLine returns the newest complete delimiter line in
// f[0:end), including its trailing newline, or nil when there is none. It
// scans backward from end in bounded chunks so a large prefix is never loaded
// into memory at once.
func findNewestRAMLogRestartLine(f *os.File, end int64) ([]byte, error) {
	marker := []byte(ramLogRestartPrefix)
	const chunkSize int64 = 64 * 1024
	scanEnd := end
	for scanEnd > 0 {
		start := scanEnd - chunkSize
		if start < 0 {
			start = 0
		}
		buf := make([]byte, scanEnd-start)
		if _, err := f.ReadAt(buf, start); err != nil {
			return nil, fmt.Errorf("read log prefix: %w", err)
		}
		for searchEnd := len(buf); searchEnd > 0; {
			idx := bytes.LastIndex(buf[:searchEnd], marker)
			if idx < 0 {
				break
			}
			pos := start + int64(idx)
			searchEnd = idx
			lineStart := pos == 0
			if !lineStart {
				if idx > 0 {
					lineStart = buf[idx-1] == '\n'
				} else {
					var prev [1]byte
					if _, err := f.ReadAt(prev[:], pos-1); err != nil {
						return nil, fmt.Errorf("read log prefix: %w", err)
					}
					lineStart = prev[0] == '\n'
				}
			}
			if !lineStart {
				continue
			}
			lineEnd, ok, err := findNewlineBefore(f, pos+int64(len(marker)), end)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			line := make([]byte, lineEnd+1-pos)
			if _, err := f.ReadAt(line, pos); err != nil {
				return nil, fmt.Errorf("read restart line: %w", err)
			}
			return line, nil
		}
		if start == 0 {
			break
		}
		// Overlap by the marker length so a marker spanning the chunk
		// boundary is still seen in the next, earlier chunk.
		scanEnd = start + int64(len(marker)) - 1
	}
	return nil, nil
}

// preserveRAMLogRestartLine keeps the newest provider restart delimiter in a
// trimmed log. The shakedown and log readers use that delimiter as the start
// of the current provider run; if the kept tail has none, the newest complete
// delimiter before prefixEnd is prepended with a leading newline.
func preserveRAMLogRestartLine(f *os.File, kept []byte, prefixEnd int64) ([]byte, error) {
	if hasRAMLogRestartLine(kept) {
		return kept, nil
	}
	line, err := findNewestRAMLogRestartLine(f, prefixEnd)
	if err != nil {
		return nil, fmt.Errorf("find restart delimiter: %w", err)
	}
	if len(line) == 0 {
		return kept, nil
	}
	out := make([]byte, 0, 1+len(line)+len(kept))
	out = append(out, '\n')
	out = append(out, line...)
	if line[len(line)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, kept...)
	return out, nil
}

// trimRAMLog bounds a RAM log file by discarding its oldest 1/ratio and
// keeping the newest (ratio-1)/ratio. The trim replaces the file rather than
// emptying it in place, so a follower has to reopen by name: `tail -F`, not
// `tail -f`.
//
// It fails closed. If the kept portion cannot be read back in full, the file is
// left exactly as it is: an oversized log that can still be read beats a
// correctly-sized log whose contents are gone. The original implementation did
// the opposite by accident. It read into a freshly allocated buffer, ignored
// the error, and wrote the buffer back regardless, so a failed read replaced
// the history with an equally long run of NUL bytes. Because the file lives on
// tmpfs, those NULs also went on occupying the RAM the cap exists to bound:
// the trim freed nothing and destroyed everything it claimed to preserve.
//
// f must be opened for reading as well as writing. That was the original
// defect: the log was opened O_WRONLY, so every ReadAt here returned EBADF.
func trimRAMLog(f *os.File, maxSize int64, ratio int64) error {
	if f == nil {
		return nil
	}
	if ratio < 2 {
		return fmt.Errorf("trim ratio %d must be at least 2", ratio)
	}

	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat: %w", err)
	}
	if fi.Size() <= maxSize {
		return nil
	}

	keep := fi.Size() * (ratio - 1) / ratio
	if maxKeep := maxSize * (ratio - 1) / ratio; keep > maxKeep {
		keep = maxKeep
	}
	if keep <= 0 {
		return nil
	}

	start := fi.Size() - keep
	b := make([]byte, keep)
	if _, err := f.ReadAt(b, start); err != nil {
		// Nothing is written: the oversized file survives intact.
		return fmt.Errorf("read newest %d bytes: %w", keep, err)
	}

	// The cut lands mid-line, so drop the partial first line. A log that opens
	// on half a line is confusing to read and breaks line-oriented tooling.
	if i := bytes.IndexByte(b, '\n'); i >= 0 && i+1 < len(b) {
		b = b[i+1:]
		start += int64(i + 1)
	}
	b, err = preserveRAMLogRestartLine(f, b, start)
	if err != nil {
		return fmt.Errorf("preserve restart delimiter: %w", err)
	}

	if err := f.Truncate(0); err != nil {
		return fmt.Errorf("truncate: %w", err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		return fmt.Errorf("seek: %w", err)
	}
	// f.Seek after Truncate restores the position to 0, which is defense-in-
	// depth against a future regression that drops O_APPEND. With O_APPEND
	// every Write already goes to end-of-file, so the Seek is redundant in
	// normal operation but prevents a stray positioned write from clobbering
	// the kept tail.
	if _, err := f.Write(b); err != nil {
		return fmt.Errorf("write kept %d bytes: %w", len(b), err)
	}
	return nil
}

// reportTrimFailure writes a warning to warnOut, which in production is the
// process's stderr, the RAM log itself once the redirect is in place. Unlike
// the original sync.Once approach, it re-emits after a 5-minute cooldown so a
// long-running daemon does not permanently silence the warning.
//
// The writer is passed in rather than read from os.Stderr inside, so a test
// can capture the warning without swapping the process global that glog reads
// from its own goroutines.
func reportTrimFailure(warnOut io.Writer, warned *bool, warnTime *time.Time, path string, err error) {
	now := time.Now()
	trimWarnMu.Lock()
	if *warned && now.Sub(*warnTime) < 5*time.Minute {
		trimWarnMu.Unlock()
		return
	}
	*warned = true
	*warnTime = now
	trimWarnMu.Unlock()
	fmt.Fprintf(warnOut, "[ramlogs] warning: cannot trim %s, leaving it oversized rather than losing history: %v\n", path, err)
}

// trimRAMLogByRename trims the log at path without anyone holding the writer's
// lock for the copy.
//
// trimRAMLog rewrites the file in place, which is correct but expensive: the
// caller has to hold the write lock across a read and a write of most of a
// multi-megabyte file, and while it does, the goroutine draining the 64 KiB
// pipe cannot write. The pipe fills, and then every glog emit blocks inside the
// stderr sink's mutex - a lock convoy that shows up as most of a core on a
// small box, and as dials that appear to stall.
//
// This variant builds the kept tail in a sibling file and renames it over the
// log. The rename is atomic within a directory, so a reader that opens the path
// sees either the old file or the trimmed one, and the caller only has to swap
// its own descriptor afterwards. The copy never runs under the writer's lock.
//
// It reports whether it trimmed; an unremarkable file is not an error.
func trimRAMLogByRename(path string, maxSize int64, ratio int64) (bool, error) {
	if ratio < 2 {
		return false, fmt.Errorf("trim ratio %d must be at least 2", ratio)
	}
	source, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("open for trim: %w", err)
	}
	defer source.Close()

	fi, err := source.Stat()
	if err != nil {
		return false, fmt.Errorf("stat: %w", err)
	}
	if fi.Size() <= maxSize {
		return false, nil
	}

	keep := fi.Size() * (ratio - 1) / ratio
	if maxKeep := maxSize * (ratio - 1) / ratio; keep > maxKeep {
		keep = maxKeep
	}
	if keep <= 0 {
		return false, nil
	}

	start := fi.Size() - keep
	b := make([]byte, keep)
	if _, err := source.ReadAt(b, start); err != nil {
		// Nothing has been written: the oversized log survives intact.
		return false, fmt.Errorf("read newest %d bytes: %w", keep, err)
	}
	// The cut lands mid-line, so drop the partial first line for the same
	// reason trimRAMLog does: line-oriented tooling must not open on half a line.
	if i := bytes.IndexByte(b, '\n'); i >= 0 && i+1 < len(b) {
		b = b[i+1:]
		start += int64(i + 1)
	}
	b, err = preserveRAMLogRestartLine(source, b, start)
	if err != nil {
		return false, fmt.Errorf("preserve restart delimiter: %w", err)
	}

	// A fixed `path + ".trim"` is a liability where the log lives in a shared
	// world-writable directory: anyone who can create that name can block
	// trimming, and a pre-created regular file would be truncated by us. A
	// uniquely named temp file in the same directory keeps the rename atomic
	// (same filesystem) without giving anyone a name to squat on.
	out, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".trim.*")
	if err != nil {
		return false, fmt.Errorf("open trim target: %w", err)
	}
	tmp := out.Name()
	if _, err := out.Write(b); err != nil {
		out.Close()
		os.Remove(tmp)
		return false, fmt.Errorf("write kept %d bytes: %w", len(b), err)
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return false, fmt.Errorf("close trim target: %w", err)
	}
	// the temp file must keep the log's mode rather than CreateTemp's 0600
	if err := os.Chmod(tmp, 0644); err != nil {
		os.Remove(tmp)
		return false, fmt.Errorf("chmod trim target: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return false, fmt.Errorf("rename trim target: %w", err)
	}
	return true, nil
}

// reopenIfOrphaned reports whether cur no longer names the file at path and, if
// so, opens the file now at path for appending.
//
// Two processes share one log path during a HotSwap handoff, and a trim by
// either one renames a new file over that path (trimRAMLogByRename). The other
// process still holds the old inode, which no path refers to any more: its
// writes succeed and land nowhere, and nothing ever trims that file because the
// trimmer works by path. The same happens if an operator removes the file. The
// descriptor therefore has to be compared with the path from time to time.
//
// A missing path counts as orphaned and is recreated, so the log reappears
// instead of staying silent. It returns (nil, false, nil) when cur still names
// the file at path.
func reopenIfOrphaned(path string, cur *os.File, mode os.FileMode) (*os.File, bool, error) {
	curInfo, err := cur.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("stat open log: %w", err)
	}
	if pathInfo, err := os.Lstat(path); err == nil && os.SameFile(curInfo, pathInfo) {
		return nil, false, nil
	}
	next, err := openSafeLog(path, mode)
	if err != nil {
		return nil, false, fmt.Errorf("reopen orphaned log: %w", err)
	}
	return next, true, nil
}

// openSafeLog refuses links, special files, foreign ownership and permissions
// broader than the requested mode. NONBLOCK prevents a planted FIFO hanging open.
func openSafeLog(path string, mode os.FileMode) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_APPEND|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, uint32(mode.Perm()))
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err == nil {
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || !info.Mode().IsRegular() || stat.Uid != uint32(os.Geteuid()) || info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 || info.Mode().Perm() & ^mode.Perm() != 0 {
			err = fmt.Errorf("unsafe log file ownership, type or permissions")
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
