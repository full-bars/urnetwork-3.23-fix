package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	names, err := vitalsSegmentNames(dir)
	if err != nil || len(names) == 0 {
		t.Fatalf("segments: %v %v", names, err)
	}
	for _, name := range names {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("segment mode: %s %v %v", name, info, err)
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

	names, err := vitalsSegmentNames(dir)
	if err != nil || len(names) != 1 {
		t.Fatalf("segments: %v %v", names, err)
	}
	// A power loss mid-append tears the final line: append a partial JSON
	// line with no newline after the two good entries.
	seg := filepath.Join(dir, names[0])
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

	// A wholly corrupt newer segment must not hide the good entries.
	if err := os.WriteFile(vitalsSegmentPath(dir, 2), []byte("not json\n\x00\x01\x02\n"), 0600); err != nil {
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
	names, err := vitalsSegmentNames(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != vitalsMaxSegments {
		t.Fatalf("kept %d segments, want %d (%v)", len(names), vitalsMaxSegments, names)
	}
	for _, name := range names {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		// Rotation happens before the write that would pass the bound, so
		// only the first entry in a fresh segment may overshoot it.
		if info.Size() > 2048 {
			t.Fatalf("segment %s is %d bytes", name, info.Size())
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
	names, err := vitalsSegmentNames(dir)
	if err != nil || len(names) != 1 {
		t.Fatalf("segments: %v %v", names, err)
	}
	seg := filepath.Join(dir, names[0])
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
