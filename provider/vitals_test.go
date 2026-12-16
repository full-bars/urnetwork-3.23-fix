package main

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestVitalsRetentionAndRestart(t *testing.T) {
	dir := t.TempDir()
	r := newVitalsRecorder(filepath.Join(dir, "vitals"))
	for i := 0; i < 9000; i++ {
		r.record(vitalsSample{Unix: int64(i), Goroutines: i})
	}
	fine, coarse := r.history()
	if len(fine) != 361 || fine[0].Unix != 8639 || fine[360].Unix != 8999 {
		t.Fatalf("fine retention: %d %+v %+v", len(fine), fine[0], fine[len(fine)-1])
	}
	// 9000 samples bucket into 1500 coarse entries; the ring keeps the last
	// 1441, starting at sample 354.
	if len(coarse) != 1441 || coarse[0].Unix != 354 || coarse[1440].Unix != 8994 {
		t.Fatalf("coarse retention: %d %+v %+v", len(coarse), coarse[0], coarse[len(coarse)-1])
	}
	if coarse[0].Count != 6 || coarse[0].GoroutinesMin != 354 || coarse[0].GoroutinesAvg != 356 || coarse[0].GoroutinesMax != 359 {
		t.Fatalf("coarse aggregation: %+v", coarse[0])
	}
	if err := r.persist(); err != nil {
		t.Fatal(err)
	}
	// Segment files carry no credentials and are owner-only.
	segs, err := vitalsSegmentFiles(dir)
	if err != nil || len(segs) == 0 {
		t.Fatalf("segments: %v %v", segs, err)
	}
	for _, seg := range segs {
		info, err := os.Stat(filepath.Join(dir, seg.name))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("segment mode: %s %v %v", seg.name, info, err)
		}
	}
	if err := r.close(); err != nil {
		t.Fatal(err)
	}

	restored := newVitalsRecorder(filepath.Join(dir, "vitals"))
	if err := restored.load(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restored.close() }()
	f, c := restored.history()
	if len(c) != len(coarse) || c[0] != coarse[0] || c[len(c)-1] != coarse[len(coarse)-1] {
		t.Fatal("restart lost coarse history")
	}
	// The fine ring is memory-only by design: up to an hour of 10 s history
	// does not survive a restart, and the coarse ring carries the record.
	if len(f) != 0 {
		t.Fatalf("fine ring survived restart: %d entries", len(f))
	}
}

func TestVitalsClockChangesAndConcurrentReads(t *testing.T) {
	r := newVitalsRecorder(filepath.Join(t.TempDir(), "vitals"))
	defer func() { _ = r.close() }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 10000; i++ {
			r.record(vitalsSample{Unix: int64(10000 - i)})
		}
	}()
	remaining := true
	for reads := 0; remaining; reads++ {
		select {
		case <-done:
			remaining = false
		default:
		}
		r.history()
		if reads%50 == 0 {
			// Persisting from a second goroutine while recording is the
			// production shape; the race detector owns this assertion.
			if err := r.persist(); err != nil {
				t.Fatalf("concurrent persist: %v", err)
			}
		}
	}
	f, _ := r.history()
	if len(f) != 361 || f[0].Unix != 361 || f[360].Unix != 1 {
		t.Fatal("clock change affected retention")
	}
}

func TestVitalsCoarseBucketKeepsSpike(t *testing.T) {
	r := newVitalsRecorder(filepath.Join(t.TempDir(), "vitals"))
	defer func() { _ = r.close() }()
	// One minute bucket: five quiet samples and one RSS/fd/load spike. The
	// old one-point-per-minute retention sampled every sixth point and
	// could miss the spike entirely; min/avg/max keeps it visible.
	for i := 0; i < vitalsCoarsePerBucket; i++ {
		s := vitalsSample{Unix: int64(i) * 10, RSS: 1000, OpenFDs: 100, Goroutines: 100, Load1: 1}
		if i == 3 {
			s.RSS = 9000
			s.OpenFDs = 8000
			s.Load1 = 42
		}
		r.record(s)
	}
	_, coarse := r.history()
	if len(coarse) != 1 {
		t.Fatalf("coarse entries: %d", len(coarse))
	}
	e := coarse[0]
	if e.Count != 6 || e.RSSMin != 1000 || e.RSSAvg != 2333 || e.RSSMax != 9000 {
		t.Fatalf("rss bucket: %+v", e)
	}
	if e.OpenFDsMax != 8000 || e.Load1Max != 42 || e.Load1Min != 1 {
		t.Fatalf("spike lost: %+v", e)
	}
	// The seventh sample starts the next bucket; nothing flushes early.
	r.record(vitalsSample{Unix: 60, RSS: 1000})
	if _, coarse := r.history(); len(coarse) != 1 {
		t.Fatalf("bucket flushed early: %d entries", len(coarse))
	}
	// A persist folds the partial bucket so shutdown loses nothing.
	if err := r.persist(); err != nil {
		t.Fatal(err)
	}
	_, coarse = r.history()
	if len(coarse) != 2 || coarse[1].Count != 1 || coarse[1].Unix != 60 {
		t.Fatalf("partial bucket after persist: %+v", coarse)
	}
}

func TestVitalsLoadSurvivesTornAndCorruptSegments(t *testing.T) {
	dir := t.TempDir()
	r := newVitalsRecorder(filepath.Join(dir, "vitals"))
	for i := 0; i < 12; i++ {
		r.record(vitalsSample{Unix: int64(i), Goroutines: i, RSS: uint64(i) * 1000})
	}
	if err := r.persist(); err != nil {
		t.Fatal(err)
	}
	if err := r.close(); err != nil {
		t.Fatal(err)
	}

	segs, err := vitalsSegmentFiles(dir)
	if err != nil || len(segs) != 1 {
		t.Fatalf("segments: %v %v", segs, err)
	}
	// A power loss mid-append tears the final line: append a partial JSON
	// line with no newline after the two good entries.
	seg := filepath.Join(dir, segs[0].name)
	f, err := os.OpenFile(seg, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"unix":999,"count":6,"rss_mi`); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// A wholly corrupt segment owned by another process must not hide the
	// good entries.
	if err := os.WriteFile(vitalsSegmentPath(dir, 424242, 1), []byte("not json\n\x00\x01\x02\n"), 0600); err != nil {
		t.Fatal(err)
	}

	restored := newVitalsRecorder(filepath.Join(dir, "vitals"))
	if err := restored.load(); err != nil {
		t.Fatalf("load with torn/corrupt segments: %v", err)
	}
	defer func() { _ = restored.close() }()
	_, coarse := restored.history()
	if len(coarse) != 2 || coarse[0].Unix != 0 || coarse[1].Unix != 6 {
		t.Fatalf("coarse after corruption: %+v", coarse)
	}
}

func TestVitalsLoadEmptyDirIsNotExist(t *testing.T) {
	r := newVitalsRecorder(filepath.Join(t.TempDir(), "vitals"))
	if err := r.load(); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("load on empty dir: %v, want fs.ErrNotExist", err)
	}
}

func TestVitalsSegmentsRotateAndPrune(t *testing.T) {
	segMax, segKeep := vitalsSegmentMaxBytes, vitalsMaxSegments
	vitalsSegmentMaxBytes, vitalsMaxSegments = 200, 2
	t.Cleanup(func() { vitalsSegmentMaxBytes, vitalsMaxSegments = segMax, segKeep })

	dir := t.TempDir()
	r := newVitalsRecorder(filepath.Join(dir, "vitals"))
	for i := 0; i < 60; i++ {
		r.record(vitalsSample{Unix: int64(i) * 10, Goroutines: i})
		if err := r.persist(); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.close(); err != nil {
		t.Fatal(err)
	}
	segs, err := vitalsSegmentFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != vitalsMaxSegments {
		t.Fatalf("kept %d segments, want %d (%v)", len(segs), vitalsMaxSegments, segs)
	}
	for _, seg := range segs {
		info, err := os.Stat(filepath.Join(dir, seg.name))
		if err != nil {
			t.Fatal(err)
		}
		// Rotation happens before the write that would pass the bound, so
		// only the first entry in a fresh segment may overshoot it.
		if info.Size() > 2048 {
			t.Fatalf("segment %s is %d bytes", seg.name, info.Size())
		}
	}
	// Newest entries survive pruning and load back in order.
	restored := newVitalsRecorder(filepath.Join(dir, "vitals"))
	if err := restored.load(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restored.close() }()
	_, coarse := restored.history()
	if len(coarse) == 0 || coarse[len(coarse)-1].Unix != 590 {
		t.Fatalf("newest bucket lost: %+v", coarse)
	}
}

func TestVitalsTornTailRepairedBeforeAppend(t *testing.T) {
	dir := t.TempDir()
	r := newVitalsRecorder(filepath.Join(dir, "vitals"))
	for i := 0; i < 12; i++ {
		r.record(vitalsSample{Unix: int64(i), Goroutines: i})
	}
	if err := r.persist(); err != nil {
		t.Fatal(err)
	}
	if err := r.close(); err != nil {
		t.Fatal(err)
	}
	// A crash mid-append leaves a torn final line with no newline. The
	// next process reopens the segment for append; without repair the
	// next entry fuses onto the fragment and is lost with it.
	segs, err := vitalsSegmentFiles(dir)
	if err != nil || len(segs) != 1 {
		t.Fatalf("segments: %v %v", segs, err)
	}
	seg := filepath.Join(dir, segs[0].name)
	f, err := os.OpenFile(seg, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"unix":999,"count":6,"rss_mi`); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	restored := newVitalsRecorder(filepath.Join(dir, "vitals"))
	if err := restored.load(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < vitalsCoarsePerBucket; i++ {
		restored.record(vitalsSample{Unix: 1000 + int64(i)*10, Goroutines: 77})
	}
	if err := restored.persist(); err != nil {
		t.Fatal(err)
	}
	if err := restored.close(); err != nil {
		t.Fatal(err)
	}

	again := newVitalsRecorder(filepath.Join(dir, "vitals"))
	if err := again.load(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = again.close() }()
	_, coarse := again.history()
	if len(coarse) != 3 || coarse[0].Unix != 0 || coarse[1].Unix != 6 || coarse[2].Unix != 1000 {
		t.Fatalf("entry after torn tail lost: %+v", coarse)
	}
}

func TestVitalsPersistRetriesOnlyUnwritten(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a read-only directory does not block file creation on windows")
	}
	dir := t.TempDir()
	segMax, segKeep := vitalsSegmentMaxBytes, vitalsMaxSegments
	vitalsMaxSegments = 8
	t.Cleanup(func() { vitalsSegmentMaxBytes, vitalsMaxSegments = segMax, segKeep })

	r := newVitalsRecorder(filepath.Join(dir, "vitals"))
	bucket := func(unix int64) {
		for i := 0; i < vitalsCoarsePerBucket; i++ {
			r.record(vitalsSample{Unix: unix + int64(i)*10, Goroutines: 5})
		}
	}
	bucket(0)
	if err := r.persist(); err != nil {
		t.Fatal(err)
	}
	segs, err := vitalsSegmentFiles(dir)
	if err != nil || len(segs) != 1 {
		t.Fatalf("segments: %v %v", segs, err)
	}
	info, err := os.Stat(filepath.Join(dir, segs[0].name))
	if err != nil {
		t.Fatal(err)
	}
	// Exactly two entries fit a segment from here on, so the third
	// pending entry must rotate - and rotation cannot create its file
	// in a read-only directory.
	vitalsSegmentMaxBytes = 2*info.Size() + 64

	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0700) }()
	bucket(60)
	bucket(120)
	bucket(180)
	if err := r.persist(); err == nil {
		t.Fatal("persist into read-only dir succeeded, want rotation failure")
	}
	// Entry 60 reached disk before the failed rotation; retrying the
	// batch must not write it a second time.
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	bucket(240)
	if err := r.persist(); err != nil {
		t.Fatal(err)
	}
	if err := r.close(); err != nil {
		t.Fatal(err)
	}

	restored := newVitalsRecorder(filepath.Join(dir, "vitals"))
	if err := restored.load(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restored.close() }()
	_, coarse := restored.history()
	want := []int64{0, 60, 120, 180, 240}
	if len(coarse) != len(want) {
		t.Fatalf("coarse entries %d, want %d: %+v", len(coarse), len(want), coarse)
	}
	for i, w := range want {
		if coarse[i].Unix != w {
			t.Fatalf("coarse[%d].Unix = %d, want %d (%+v)", i, coarse[i].Unix, w, coarse)
		}
	}
}

// fakeSegmentFile fails writes on demand so the partial-write rollback in
// appendSegments can be exercised; a real file cannot be made to write half
// a line and then fail.
type fakeSegmentFile struct {
	data      []byte
	failAfter int // writes beyond this count fail
	partial   bool
	writes    int
	syncErr   error
}

func (f *fakeSegmentFile) Write(p []byte) (int, error) {
	f.writes++
	if f.writes > f.failAfter {
		if f.partial {
			f.data = append(f.data, p[:len(p)/2]...)
			return len(p) / 2, errors.New("simulated partial write")
		}
		return 0, errors.New("simulated write failure")
	}
	f.data = append(f.data, p...)
	return len(p), nil
}

func (f *fakeSegmentFile) Sync() error { return f.syncErr }

func (f *fakeSegmentFile) Close() error { return nil }

func (f *fakeSegmentFile) Truncate(size int64) error {
	if int64(len(f.data)) > size {
		f.data = f.data[:size]
	}
	return nil
}

func (f *fakeSegmentFile) Stat() (os.FileInfo, error) {
	return fakeFileInfo{size: int64(len(f.data))}, nil
}

func (f *fakeSegmentFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

type fakeFileInfo struct{ size int64 }

func (fi fakeFileInfo) Name() string       { return "fake" }
func (fi fakeFileInfo) Size() int64        { return fi.size }
func (fi fakeFileInfo) Mode() os.FileMode  { return 0600 }
func (fi fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (fi fakeFileInfo) IsDir() bool        { return false }
func (fi fakeFileInfo) Sys() any           { return nil }

func parseFakeEntries(t *testing.T, data []byte) []int64 {
	t.Helper()
	var unix []int64
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line == "" {
			continue
		}
		var e vitalsCoarseEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("unparseable line %q: %v", line, err)
		}
		unix = append(unix, e.Unix)
	}
	return unix
}

func TestVitalsAppendRollsBackPartialWrite(t *testing.T) {
	r := newVitalsRecorder(filepath.Join(t.TempDir(), "vitals"))
	fake := &fakeSegmentFile{failAfter: 2, partial: true}
	r.segFile = fake
	r.segNum = 1
	entries := make([]vitalsCoarseEntry, 5)
	for i := range entries {
		entries[i] = vitalsCoarseEntry{Unix: int64(i * 60), Count: 6}
	}
	committed, err := r.appendSegments(entries)
	if err == nil {
		t.Fatal("append with a failing writer succeeded")
	}
	if committed != 2 {
		t.Fatalf("committed = %d, want 2", committed)
	}
	// The partial third line was rolled back, leaving two complete lines.
	if got := parseFakeEntries(t, fake.data); len(got) != 2 || got[0] != 0 || got[1] != 60 {
		t.Fatalf("file after rollback: %v, want [0 60]", got)
	}
	// The retry writes only the unwritten suffix, onto a clean tail.
	fake.failAfter = 1 << 30
	committed, err = r.appendSegments(entries[2:])
	if err != nil {
		t.Fatal(err)
	}
	if committed != 3 {
		t.Fatalf("retry committed = %d, want 3", committed)
	}
	if got := parseFakeEntries(t, fake.data); len(got) != 5 || got[4] != 240 {
		t.Fatalf("file after retry: %v, want 5 entries ending at 240", got)
	}
}

func TestVitalsAppendSyncFailureKeepsCommitted(t *testing.T) {
	r := newVitalsRecorder(filepath.Join(t.TempDir(), "vitals"))
	fake := &fakeSegmentFile{failAfter: 1 << 30, syncErr: errors.New("simulated sync failure")}
	r.segFile = fake
	r.segNum = 1
	entries := []vitalsCoarseEntry{{Unix: 0, Count: 6}, {Unix: 60, Count: 6}}
	committed, err := r.appendSegments(entries)
	if err == nil {
		t.Fatal("append with failing Sync succeeded")
	}
	// Written entries count as committed even when Sync fails: the bytes
	// are in the file, and rewriting them would duplicate history.
	if committed != len(entries) {
		t.Fatalf("committed = %d, want %d", committed, len(entries))
	}
	if got := parseFakeEntries(t, fake.data); len(got) != 2 {
		t.Fatalf("file after sync failure: %v, want 2 entries", got)
	}
}

func TestVitalsTwoWritersNeverShareSegment(t *testing.T) {
	dir := t.TempDir()
	segMax, segKeep := vitalsSegmentMaxBytes, vitalsMaxSegments
	t.Cleanup(func() { vitalsSegmentMaxBytes, vitalsMaxSegments = segMax, segKeep })
	// One entry is ~400 bytes of JSON; fit two per segment and keep one
	// segment, so a rotation prunes aggressively while the other writer
	// still holds its handle.
	probe, err := json.Marshal(vitalsCoarseEntry{Unix: 1000, Count: 6, GoroutinesMin: 5, GoroutinesAvg: 5, GoroutinesMax: 5})
	if err != nil {
		t.Fatal(err)
	}
	vitalsSegmentMaxBytes = int64(2*(len(probe)+1) + 32)
	vitalsMaxSegments = 1

	// Parent and successor during a hotswap overlap: two recorders, one
	// state directory, interleaved persists.
	parent := newVitalsRecorder(filepath.Join(dir, "vitals"))
	successor := newVitalsRecorder(filepath.Join(dir, "vitals"))
	// A hotswap overlap is two processes; stand them in with distinct pids.
	parent.pid = 1111
	successor.pid = 2222
	rec := func(r *vitalsRecorder, unix int64) {
		for i := int64(0); i < vitalsCoarsePerBucket; i++ {
			r.record(vitalsSample{Unix: unix + i*10, Goroutines: 5})
		}
		if err := r.persist(); err != nil {
			t.Fatal(err)
		}
	}
	rec(successor, 1000)
	rec(parent, 0)
	rec(parent, 60)
	// The parent rotates and prunes its oldest segment here. Under shared
	// segment naming that unlinks the file the successor still has open.
	rec(parent, 120)
	// The successor's next entry must reach a file that still exists.
	rec(successor, 1060)
	if err := parent.close(); err != nil {
		t.Fatal(err)
	}
	if err := successor.close(); err != nil {
		t.Fatal(err)
	}

	restored := newVitalsRecorder(filepath.Join(dir, "vitals"))
	if err := restored.load(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restored.close() }()
	_, coarse := restored.history()
	seen := map[int64]bool{}
	for _, e := range coarse {
		if seen[e.Unix] {
			t.Fatalf("duplicate entry %d in merged history: %+v", e.Unix, coarse)
		}
		seen[e.Unix] = true
	}
	if !seen[120] {
		t.Fatalf("parent's newest entry lost: %+v", coarse)
	}
	if !seen[1060] {
		t.Fatalf("successor entry written after parent prune lost: %+v", coarse)
	}
}

func TestProxyStateAgeComputedAtScrape(t *testing.T) {
	// The proxy.state age metric must be computed when a scrape renders
	// it, not baked into the per-minute cached text: backdate the start
	// by an hour, prime the cache, scrape twice across a sleep, and the
	// second age must have advanced.
	home := t.TempDir()
	t.Setenv("HOME", home)
	stateDir := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	started := time.Now().Add(-time.Hour).Truncate(time.Second)
	raw, err := json.Marshal(map[string]any{
		"started_at": started.Format(time.RFC3339),
		"proxies":    map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "proxy.state"), raw, 0600); err != nil {
		t.Fatal(err)
	}

	r := newVitalsRecorder(filepath.Join(t.TempDir(), "vitals"))
	activeVitals.Store(r)
	oldCache := cachedProxyStateMetrics.Load()
	t.Cleanup(func() {
		activeVitals.CompareAndSwap(r, nil)
		cachedProxyStateMetrics.Store(oldCache)
	})
	refreshProxyStateMetrics()

	ageAt := func() float64 {
		t.Helper()
		for _, line := range strings.Split(proxyStateMetricsForScrape(), "\n") {
			if strings.HasPrefix(line, "urnet_provider_proxy_age_seconds ") {
				v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, "urnet_provider_proxy_age_seconds ")), 64)
				if err != nil {
					t.Fatalf("parse age line %q: %v", line, err)
				}
				return v
			}
		}
		t.Fatalf("no age metric in scrape:\n%s", proxyStateMetricsForScrape())
		return 0
	}
	first := ageAt()
	if first < 3599 || first > 3605 {
		t.Fatalf("age at first scrape = %v, want about 3600", first)
	}
	time.Sleep(1500 * time.Millisecond)
	if second := ageAt(); second < first+1.0 {
		t.Fatalf("age frozen between scrapes: first %v, second %v", first, second)
	}
}

func TestVitalsControlAndMetrics(t *testing.T) {
	r := newVitalsRecorder(filepath.Join(t.TempDir(), "vitals"))
	// The recorder is never persisted here; close is a harmless no-op fold.
	defer func() { _ = r.close() }()
	activeVitals.Store(r)
	t.Cleanup(func() { activeVitals.CompareAndSwap(r, nil) })
	r.record(vitalsSample{Unix: 123, Goroutines: 22, Proxies: connect.ProxyVitals{Up: 3}})
	res := handleControlRequest(nil, controlRequest{Cmd: "vitals"})
	if !res.OK || res.Vitals == nil || len(res.Vitals.Fine) != 1 || res.Vitals.Fine[0].Unix != 123 {
		t.Fatalf("control: %+v", res)
	}
	var b strings.Builder
	writeVitalsMetrics(&b)
	if !strings.Contains(b.String(), "urnet_vitals_proxies{state=\"up\"} 3") || !strings.Contains(b.String(), "urnet_vitals_goroutines 22") {
		t.Fatalf("metrics: %s", b.String())
	}
}
