package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// blockingSegmentFile blocks its first Write until released, so a persist can
// be held in flight while a second persist (the exit flush) piles up behind it.
type blockingSegmentFile struct {
	data    []byte
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (f *blockingSegmentFile) Write(p []byte) (int, error) {
	f.once.Do(func() { close(f.started) })
	<-f.release
	f.data = append(f.data, p...)
	return len(p), nil
}
func (f *blockingSegmentFile) Sync() error  { return nil }
func (f *blockingSegmentFile) Close() error { return nil }
func (f *blockingSegmentFile) Truncate(size int64) error {
	if int64(len(f.data)) > size {
		f.data = f.data[:size]
	}
	return nil
}
func (f *blockingSegmentFile) Stat() (os.FileInfo, error) {
	return fakeFileInfo{size: int64(len(f.data))}, nil
}
func (f *blockingSegmentFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func vitalsBucket(r *vitalsRecorder, unix int64) {
	for i := int64(0); i < vitalsCoarsePerBucket; i++ {
		r.record(vitalsSample{Unix: unix + i*10, Goroutines: 5})
	}
}

func vitalsUnixes(entries []vitalsCoarseEntry) []int64 {
	out := make([]int64, len(entries))
	for i, e := range entries {
		out[i] = e.Unix
	}
	return out
}

// Finding 1: the exit flush must wait for a persist already in flight. The
// periodic persist drains the pending batch before appending, so a flush
// that only looked at the pending queue returned at once and the following
// os.Exit/exec discarded the in-flight write.
func TestVitalsExitFlushWaitsForInflightPersist(t *testing.T) {
	r := newVitalsRecorder(filepath.Join(t.TempDir(), "vitals"))
	fake := &blockingSegmentFile{started: make(chan struct{}), release: make(chan struct{})}
	r.segFile = fake
	r.segNum = 1
	vitalsBucket(r, 0)
	activeVitals.Store(r)
	t.Cleanup(func() {
		activeVitals.CompareAndSwap(r, nil)
		_ = r.close()
	})

	persistDone := make(chan error, 1)
	go func() { persistDone <- r.persist() }()
	select {
	case <-fake.started:
	case <-time.After(5 * time.Second):
		t.Fatal("periodic persist never reached the segment write")
	}

	flushDone := make(chan struct{})
	go func() {
		flushVitalsOnExit(5 * time.Second)
		close(flushDone)
	}()
	select {
	case <-flushDone:
		t.Fatal("exit flush returned while the in-flight persist was still writing")
	case <-time.After(300 * time.Millisecond):
	}
	close(fake.release)
	select {
	case err := <-persistDone:
		if err != nil {
			t.Fatalf("in-flight persist: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight persist never finished")
	}
	select {
	case <-flushDone:
	case <-time.After(5 * time.Second):
		t.Fatal("exit flush never returned after the in-flight persist finished")
	}
	if got := parseFakeEntries(t, fake.data); len(got) != 1 || got[0] != 0 {
		t.Fatalf("persisted entries = %v, want [0]", got)
	}

	// A permanently stuck disk must not block shutdown past the timeout.
	stuck := newVitalsRecorder(filepath.Join(t.TempDir(), "vitals"))
	stuckFake := &blockingSegmentFile{started: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() {
		activeVitals.CompareAndSwap(stuck, nil)
		close(stuckFake.release)
		_ = stuck.close()
	})
	stuck.segFile = stuckFake
	stuck.segNum = 1
	vitalsBucket(stuck, 0)
	activeVitals.Store(stuck)
	go func() { _ = stuck.persist() }()
	select {
	case <-stuckFake.started:
	case <-time.After(5 * time.Second):
		t.Fatal("stuck persist never reached the write")
	}
	start := time.Now()
	flushVitalsOnExit(200 * time.Millisecond)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("exit flush blocked %s on a stuck disk, want the 200ms bound", elapsed)
	}
}

// The exit must also go on when the log that would report the failed flush is
// on the same stalled disk.
func TestVitalsExitFlushDoesNotWaitForAStalledLog(t *testing.T) {
	for _, tc := range []struct {
		name string
		file func() (vitalsSegmentFile, func())
	}{
		{"persist fails", func() (vitalsSegmentFile, func()) {
			return &fakeSegmentFile{failAfter: 1 << 30, syncErr: errors.New("simulated sync failure")}, func() {}
		}},
		{"persist does not finish", func() (vitalsSegmentFile, func()) {
			f := &blockingSegmentFile{started: make(chan struct{}), release: make(chan struct{})}
			return f, func() { close(f.release) }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			logStarted, logRelease, logDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
			critLogMu.Lock()
			critLogInCriticalSection = func() {
				close(logStarted)
				<-logRelease
				close(logDone)
			}
			critLogMu.Unlock()
			r := newVitalsRecorder(filepath.Join(t.TempDir(), "vitals"))
			file, releaseFile := tc.file()
			r.segFile = file
			r.segNum = 1
			vitalsBucket(r, 0)
			activeVitals.Store(r)
			t.Cleanup(func() {
				activeVitals.CompareAndSwap(r, nil)
				close(logRelease)
				select {
				case <-logDone:
				case <-time.After(5 * time.Second): // the test already failed
				}
				// The lock is free only once that log call has returned.
				critLogMu.Lock()
				critLogInCriticalSection = nil
				critLogMu.Unlock()
				releaseFile()
				_ = r.close()
			})

			flushed := make(chan struct{})
			go func() {
				flushVitalsOnExit(50 * time.Millisecond)
				close(flushed)
			}()
			select {
			case <-logStarted:
			case <-time.After(10 * time.Second):
				t.Fatal("the failed flush was not logged")
			}
			select {
			case <-flushed:
			case <-time.After(5 * time.Second):
				t.Fatal("the exit waited for a stalled log")
			}
		})
	}
}

// Finding 2: a successor that loaded before the parent's drain-period
// entries reached disk never saw them. On acquiring the writer lock it must
// reload and merge the segments (dedup by timestamp) before writing.
func TestVitalsSuccessorMergesParentDrainEntriesOnAcquire(t *testing.T) {
	dir := t.TempDir()
	parent := newVitalsRecorder(filepath.Join(dir, "vitals"))
	successor := newVitalsRecorder(filepath.Join(dir, "vitals"))

	vitalsBucket(parent, 0)
	if err := parent.persist(); err != nil {
		t.Fatal(err)
	}
	if err := successor.load(); err != nil {
		t.Fatalf("successor load: %v", err)
	}
	// Parent keeps writing during the drain overlap.
	vitalsBucket(parent, 60)
	vitalsBucket(parent, 120)
	if err := parent.persist(); err != nil {
		t.Fatal(err)
	}
	// The successor records its own bucket and tries to persist while the
	// parent still holds the writer lock: memory only, nothing on disk.
	vitalsBucket(successor, 1000)
	if err := successor.persist(); err != nil {
		t.Fatal(err)
	}
	segs, err := vitalsSegmentFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, seg := range segs {
		entries, err := readVitalsSegment(filepath.Join(dir, seg.name))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Unix == 1000 {
				t.Fatalf("non-writer's entry reached disk early in %s", seg.name)
			}
		}
	}

	if err := parent.close(); err != nil {
		t.Fatal(err)
	}
	// Now the successor acquires, reloads/merges, then writes its own entry.
	if err := successor.persist(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = successor.close() }()
	_, coarse := successor.history()
	want := []int64{0, 60, 120, 1000}
	got := vitalsUnixes(coarse)
	if len(got) != len(want) {
		t.Fatalf("successor history = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("successor history = %v, want %v", got, want)
		}
	}
}

// Finding 3: per-pid segment names do not separate writers in different PID
// namespaces sharing a state directory - both can see the same pid and open
// the same file. One lock holder writes plain numbered segments; the other
// process writes nothing until it acquires the lock.
func TestVitalsSingleWriterPlainSegmentsSamePID(t *testing.T) {
	dir := t.TempDir()
	segMax, segKeep := vitalsSegmentMaxBytes, vitalsMaxSegments
	t.Cleanup(func() { vitalsSegmentMaxBytes, vitalsMaxSegments = segMax, segKeep })
	probe, err := json.Marshal(vitalsCoarseEntry{Unix: 1000, Count: 6, GoroutinesMin: 5, GoroutinesAvg: 5, GoroutinesMax: 5})
	if err != nil {
		t.Fatal(err)
	}
	vitalsSegmentMaxBytes = int64(2*(len(probe)+1) + 32)
	vitalsMaxSegments = 1

	// Both recorders share this process's pid, standing in for two
	// containers whose pid namespaces both report the same pid.
	parent := newVitalsRecorder(filepath.Join(dir, "vitals"))
	successor := newVitalsRecorder(filepath.Join(dir, "vitals"))
	rec := func(r *vitalsRecorder, unix int64) {
		vitalsBucket(r, unix)
		if err := r.persist(); err != nil {
			t.Fatal(err)
		}
	}
	rec(parent, 0)
	rec(parent, 60)
	rec(successor, 1000)
	rec(parent, 120)
	if err := parent.close(); err != nil {
		t.Fatal(err)
	}
	if err := successor.persist(); err != nil {
		t.Fatal(err)
	}
	rec(successor, 1060)
	defer func() { _ = successor.close() }()

	segs, err := vitalsSegmentFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 1 {
		t.Fatalf("segments = %v, want exactly 1 (strict bound)", segs)
	}
	for _, seg := range segs {
		if !strings.HasPrefix(seg.name, "vitals-seg-") || len(seg.name) != len("vitals-seg-000001.jsonl") {
			t.Fatalf("segment name %q is not a plain numbered segment", seg.name)
		}
	}
	restored := newVitalsRecorder(filepath.Join(dir, "vitals"))
	if err := restored.load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	_, coarse := restored.history()
	seen := map[int64]bool{}
	for _, e := range coarse {
		if seen[e.Unix] {
			t.Fatalf("duplicate entry %d: %+v", e.Unix, coarse)
		}
		seen[e.Unix] = true
	}
	if !seen[1060] {
		t.Fatalf("successor's newest entry lost (shared-file write?): %+v", coarse)
	}
}

// Finding 4: retention must enforce the bound strictly. The old prune
// exempted every recently touched foreign segment, so enough writers left
// more segments than the bound indefinitely.
func TestVitalsRetentionBoundIsStrict(t *testing.T) {
	segKeep := vitalsMaxSegments
	vitalsMaxSegments = 2
	t.Cleanup(func() { vitalsMaxSegments = segKeep })

	dir := t.TempDir()
	for i := 1; i <= 8; i++ {
		line, err := json.Marshal(vitalsCoarseEntry{Unix: int64((i - 1) * 60), Count: 6})
		if err != nil {
			t.Fatal(err)
		}
		name := fmt.Sprintf("vitals-seg-%06d.jsonl", i)
		if err := os.WriteFile(filepath.Join(dir, name), append(line, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
	r := newVitalsRecorder(filepath.Join(dir, "vitals"))
	if err := r.load(); err != nil {
		t.Fatalf("load: %v", err)
	}
	defer func() { _ = r.close() }()
	segs, err := vitalsSegmentFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) > vitalsMaxSegments {
		t.Fatalf("kept %d segments, bound is %d (%v)", len(segs), vitalsMaxSegments, segs)
	}
	_, coarse := r.history()
	if len(coarse) == 0 || coarse[len(coarse)-1].Unix != 420 {
		t.Fatalf("newest entry not loaded: %+v", coarse)
	}
}

type truncateFailSegmentFile struct{ *fakeSegmentFile }

func (truncateFailSegmentFile) Truncate(int64) error {
	return errors.New("simulated truncate failure")
}

// Finding 5: when rolling back a partial write fails, the retry must not
// append after the fragment (it fuses and both entries are lost). The
// recorder rotates to a fresh segment and retries there.
func TestVitalsFailedTruncateRotatesToNewSegment(t *testing.T) {
	dir := t.TempDir()
	r := newVitalsRecorder(filepath.Join(dir, "vitals"))
	fake := &fakeSegmentFile{failAfter: 1, partial: true}
	r.segFile = truncateFailSegmentFile{fake}
	r.segNum = 1
	entries := make([]vitalsCoarseEntry, 5)
	for i := range entries {
		entries[i] = vitalsCoarseEntry{Unix: int64(i * 60), Count: 6}
	}
	committed, err := r.appendSegments(entries)
	if err == nil {
		t.Fatal("append with a failing writer succeeded")
	}
	if committed != 1 {
		t.Fatalf("committed = %d, want 1", committed)
	}
	fake.failAfter = 1 << 30 // the old fake would succeed now; rotation must not reuse it
	committed, err = r.appendSegments(entries[1:])
	if err != nil {
		t.Fatal(err)
	}
	if committed != 4 {
		t.Fatalf("retry committed = %d, want 4", committed)
	}
	if r.segNum != 2 {
		t.Fatalf("segNum = %d, want 2 after failed-truncate rotation", r.segNum)
	}
	// The abandoned segment keeps its fragment; the fresh segment holds
	// only complete entries 60..240, none fused onto the fragment.
	segs, err := vitalsSegmentFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 1 {
		t.Fatalf("real segments = %v, want 1 fresh segment", segs)
	}
	diskEntries, err := readVitalsSegment(filepath.Join(dir, segs[0].name))
	if err != nil {
		t.Fatal(err)
	}
	got := vitalsUnixes(diskEntries)
	want := []int64{60, 120, 180, 240}
	if len(got) != len(want) {
		t.Fatalf("fresh segment entries = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("fresh segment entries = %v, want %v", got, want)
		}
	}
	if err := r.close(); err != nil {
		t.Fatal(err)
	}
}
