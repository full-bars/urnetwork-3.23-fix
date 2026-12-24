package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect"
)

// Vitals are bounded snapshots, containing no proxy identities or credentials.
//
// Persistence is append-only plain numbered segments (vitals-seg-NNNNNN.jsonl
// in the state directory, one JSON object per line, one coarse entry per
// minute). Exactly one process writes them at a time: the writer holds an
// OS advisory lock on vitals.lock in the same directory (flock on unix,
// LockFileEx on windows - see vitals_lock_unix.go / vitals_lock_windows.go).
// The kernel releases that lock when the holder dies, whatever the cause,
// and it is not tied to a pid, so it works across PID namespaces sharing a
// state directory. A process that cannot take the lock records in memory
// only and retries on every persist; the moment it acquires the lock it
// reloads the segments and merges them into its rings (dedup by entry
// timestamp) before writing, so a hotswap successor picks up everything
// the parent wrote during the drain. A segment rotates at
// vitalsSegmentMaxBytes and only the newest vitalsMaxSegments are kept -
// the sole writer prunes strictly, so disk use is bounded at
// vitalsMaxSegments*vitalsSegmentMaxBytes (~2 MiB) with no exemptions, and
// steady-state writes are one short append per minute - well under 1 MB/day
// at production sample sizes, against the ~222 MB/day the previous
// full-snapshot rewrite cost. The fine (10 s) ring is memory-only and is
// lost on any process exit. Coarse crash-loss is bounded by one persist
// interval (60 s) plus the bucket still accumulating (<60 s); a torn final
// line from a power loss mid-append is truncated away when the segment is
// reopened for append, and corrupt lines or segments are skipped on load,
// so damage costs only its own entries.
const (
	vitalsFineCapacity   = 361
	vitalsCoarseCapacity = 1441
	vitalsVersion        = 2

	// vitalsCoarsePerBucket is how many fine samples (10 s apart) one coarse
	// entry aggregates: about one minute.
	vitalsCoarsePerBucket = 6

	// vitalsPersistInterval is how often the persistence goroutine appends
	// completed coarse entries and refreshes the proxy.state metrics. It
	// runs off the incident ticker goroutine, so a slow disk can never
	// delay sampling or incident detection.
	vitalsPersistInterval = 60 * time.Second
)

// Segment bounds are variables so tests can shrink them.
var (
	vitalsSegmentMaxBytes int64 = 512 << 10
	vitalsMaxSegments           = 4
)

type vitalsSample struct {
	Unix         int64               `json:"unix"`
	Goroutines   int                 `json:"goroutines"`
	HeapFraction float64             `json:"heap_fraction"`
	Proxies      connect.ProxyVitals `json:"proxies"`
	HeapObjects  uint64              `json:"heap_objects_bytes"`
	HeapStacks   uint64              `json:"heap_stacks_bytes"`
	HeapGoal     uint64              `json:"heap_goal_bytes"`
	AllocBytes   uint64              `json:"alloc_bytes"`
	GCCycles     uint64              `json:"gc_cycles"`
	Connections  int64               `json:"connections"`
	Streams      uint64              `json:"stream_sequences"`
	RSS          uint64              `json:"rss_bytes"`
	OpenFDs      uint64              `json:"open_fds"`
	Load1        float64             `json:"load1"`
	Load5        float64             `json:"load5"`
}

// vitalsCoarseEntry is one minute bucketed from vitalsCoarsePerBucket fine
// samples. Gauges that can spike carry min/avg/max so a brief excursion
// survives downsampling instead of vanishing between retained points;
// cumulative counters carry the bucket's final value.
type vitalsCoarseEntry struct {
	Unix  int64 `json:"unix"`
	Count int   `json:"count"`

	RSSMin uint64 `json:"rss_min"`
	RSSAvg uint64 `json:"rss_avg"`
	RSSMax uint64 `json:"rss_max"`

	OpenFDsMin uint64 `json:"open_fds_min"`
	OpenFDsAvg uint64 `json:"open_fds_avg"`
	OpenFDsMax uint64 `json:"open_fds_max"`

	Load1Min float64 `json:"load1_min"`
	Load1Avg float64 `json:"load1_avg"`
	Load1Max float64 `json:"load1_max"`

	Load5Min float64 `json:"load5_min"`
	Load5Avg float64 `json:"load5_avg"`
	Load5Max float64 `json:"load5_max"`

	GoroutinesMin int `json:"goroutines_min"`
	GoroutinesAvg int `json:"goroutines_avg"`
	GoroutinesMax int `json:"goroutines_max"`

	ConnectionsMin int64 `json:"connections_min"`
	ConnectionsAvg int64 `json:"connections_avg"`
	ConnectionsMax int64 `json:"connections_max"`

	StreamsMin uint64 `json:"streams_min"`
	StreamsAvg uint64 `json:"streams_avg"`
	StreamsMax uint64 `json:"streams_max"`

	HeapFractionMin float64 `json:"heap_fraction_min"`
	HeapFractionAvg float64 `json:"heap_fraction_avg"`
	HeapFractionMax float64 `json:"heap_fraction_max"`

	HeapObjects uint64              `json:"heap_objects_bytes"`
	HeapStacks  uint64              `json:"heap_stacks_bytes"`
	HeapGoal    uint64              `json:"heap_goal_bytes"`
	AllocBytes  uint64              `json:"alloc_bytes"`
	GCCycles    uint64              `json:"gc_cycles"`
	Proxies     connect.ProxyVitals `json:"proxies"`
}

type vitalsRing struct {
	Values []vitalsSample `json:"values"`
	Next   int            `json:"next"`
	Count  int            `json:"count"`
}

func newVitalsRing(capacity int) vitalsRing {
	return vitalsRing{Values: make([]vitalsSample, capacity)}
}
func (r *vitalsRing) add(s vitalsSample) {
	r.Values[r.Next] = s
	r.Next = (r.Next + 1) % len(r.Values)
	if r.Count < len(r.Values) {
		r.Count++
	}
}
func (r *vitalsRing) read() []vitalsSample {
	out := make([]vitalsSample, r.Count)
	start := (r.Next - r.Count + len(r.Values)) % len(r.Values)
	for i := range out {
		out[i] = r.Values[(start+i)%len(r.Values)]
	}
	return out
}

type vitalsCoarseRing struct {
	Values []vitalsCoarseEntry
	Next   int
	Count  int
}

func newVitalsCoarseRing(capacity int) vitalsCoarseRing {
	return vitalsCoarseRing{Values: make([]vitalsCoarseEntry, capacity)}
}
func (r *vitalsCoarseRing) add(e vitalsCoarseEntry) {
	r.Values[r.Next] = e
	r.Next = (r.Next + 1) % len(r.Values)
	if r.Count < len(r.Values) {
		r.Count++
	}
}
func (r *vitalsCoarseRing) read() []vitalsCoarseEntry {
	out := make([]vitalsCoarseEntry, r.Count)
	start := (r.Next - r.Count + len(r.Values)) % len(r.Values)
	for i := range out {
		out[i] = r.Values[(start+i)%len(r.Values)]
	}
	return out
}

// coarseAccumulator folds fine samples into one coarse entry's min/avg/max.
type coarseAccumulator struct {
	count int
	start int64

	rssSum  uint64
	rssMin  uint64
	rssMax  uint64
	fdSum   uint64
	fdMin   uint64
	fdMax   uint64
	gorSum  int
	gorMin  int
	gorMax  int
	connSum int64
	connMin int64
	connMax int64
	strSum  uint64
	strMin  uint64
	strMax  uint64

	load1Sum float64
	load1Min float64
	load1Max float64
	load5Sum float64
	load5Min float64
	load5Max float64
	heapSum  float64
	heapMin  float64
	heapMax  float64

	latest vitalsSample
}

func (a *coarseAccumulator) add(s vitalsSample) {
	if a.count == 0 {
		a.start = s.Unix
		a.rssMin, a.rssMax = s.RSS, s.RSS
		a.fdMin, a.fdMax = s.OpenFDs, s.OpenFDs
		a.gorMin, a.gorMax = s.Goroutines, s.Goroutines
		a.connMin, a.connMax = s.Connections, s.Connections
		a.strMin, a.strMax = s.Streams, s.Streams
		a.load1Min, a.load1Max = s.Load1, s.Load1
		a.load5Min, a.load5Max = s.Load5, s.Load5
		a.heapMin, a.heapMax = s.HeapFraction, s.HeapFraction
	}
	a.rssSum += s.RSS
	a.rssMin = min(a.rssMin, s.RSS)
	a.rssMax = max(a.rssMax, s.RSS)
	a.fdSum += s.OpenFDs
	a.fdMin = min(a.fdMin, s.OpenFDs)
	a.fdMax = max(a.fdMax, s.OpenFDs)
	a.gorSum += s.Goroutines
	a.gorMin = min(a.gorMin, s.Goroutines)
	a.gorMax = max(a.gorMax, s.Goroutines)
	a.connSum += s.Connections
	a.connMin = min(a.connMin, s.Connections)
	a.connMax = max(a.connMax, s.Connections)
	a.strSum += s.Streams
	a.strMin = min(a.strMin, s.Streams)
	a.strMax = max(a.strMax, s.Streams)
	a.load1Sum += s.Load1
	a.load1Min = min(a.load1Min, s.Load1)
	a.load1Max = max(a.load1Max, s.Load1)
	a.load5Sum += s.Load5
	a.load5Min = min(a.load5Min, s.Load5)
	a.load5Max = max(a.load5Max, s.Load5)
	a.heapSum += s.HeapFraction
	a.heapMin = min(a.heapMin, s.HeapFraction)
	a.heapMax = max(a.heapMax, s.HeapFraction)
	a.count++
	a.latest = s
}

func (a *coarseAccumulator) flush() vitalsCoarseEntry {
	if a.count == 0 {
		return vitalsCoarseEntry{Unix: a.start}
	}
	n := float64(a.count)
	return vitalsCoarseEntry{
		Unix:  a.start,
		Count: a.count,

		RSSMin: a.rssMin, RSSAvg: uint64(float64(a.rssSum) / n), RSSMax: a.rssMax,
		OpenFDsMin: a.fdMin, OpenFDsAvg: uint64(float64(a.fdSum) / n), OpenFDsMax: a.fdMax,
		Load1Min: a.load1Min, Load1Avg: a.load1Sum / n, Load1Max: a.load1Max,
		Load5Min: a.load5Min, Load5Avg: a.load5Sum / n, Load5Max: a.load5Max,
		GoroutinesMin: a.gorMin, GoroutinesAvg: int(float64(a.gorSum) / n), GoroutinesMax: a.gorMax,
		ConnectionsMin: a.connMin, ConnectionsAvg: int64(float64(a.connSum) / n), ConnectionsMax: a.connMax,
		StreamsMin: a.strMin, StreamsAvg: uint64(float64(a.strSum) / n), StreamsMax: a.strMax,
		HeapFractionMin: a.heapMin, HeapFractionAvg: a.heapSum / n, HeapFractionMax: a.heapMax,

		HeapObjects: a.latest.HeapObjects,
		HeapStacks:  a.latest.HeapStacks,
		HeapGoal:    a.latest.HeapGoal,
		AllocBytes:  a.latest.AllocBytes,
		GCCycles:    a.latest.GCCycles,
		Proxies:     a.latest.Proxies,
	}
}

func (a *coarseAccumulator) reset() { *a = coarseAccumulator{} }

// vitalsSegmentFile is the slice of os.File the recorder needs. Tests inject
// a failing fake to exercise partial writes, which a real file cannot be
// made to produce on demand.
type vitalsSegmentFile interface {
	Write([]byte) (int, error)
	Sync() error
	Close() error
	Truncate(int64) error
	Stat() (os.FileInfo, error)
	ReadAt([]byte, int64) (int, error)
}

type vitalsRecorder struct {
	mu      sync.RWMutex
	fine    vitalsRing
	coarse  vitalsCoarseRing
	acc     coarseAccumulator
	pending []vitalsCoarseEntry // completed coarse entries not yet appended to segments

	dir string

	// persistMu serializes whole persist calls within this process: an
	// exit flush queues behind a periodic persist already in flight
	// instead of racing past its drained batch (see flushVitalsOnExit).
	persistMu sync.Mutex
	// segMu serializes segment appends, rotation and - together with
	// lockRelease/hasLock - writer-lock state. Lock order everywhere is
	// persistMu, then segMu, then mu; record/history take mu alone.
	segMu       sync.Mutex
	segNum      int               // current segment number; 0 until the first segment exists
	segSize     int64             // bytes written to the current segment
	segFile     vitalsSegmentFile // append handle for the current segment
	lockRelease func()            // releases the OS writer lock; nil while not the writer
	hasLock     bool              // true while this recorder is the sole segment writer
}

// vitalsLockName is the advisory-lock file in the state directory. It is
// never unlinked: removing a lock file another process is about to flock
// would let two later openers lock different inodes and both write.
const vitalsLockName = "vitals.lock"

// errVitalsNotWriter reports a persist taken while another process holds
// the writer lock. It is not a failure: the entries stay queued in memory
// and the next persist retries, acquiring and merging first.
var errVitalsNotWriter = errors.New("vitals: another process holds the writer lock")

// newVitalsRecorder keeps its segments in the directory of path, named
// vitals-seg-NNNNNN.jsonl. The path itself is never written: a leftover
// vitals.json.gz from the snapshot format is left untouched so a downgrade
// still finds its last snapshot.
func newVitalsRecorder(path string) *vitalsRecorder {
	return &vitalsRecorder{
		dir:    filepath.Dir(path),
		fine:   newVitalsRing(vitalsFineCapacity),
		coarse: newVitalsCoarseRing(vitalsCoarseCapacity),
	}
}

// record adds one fine sample in memory only. It never touches disk: the
// persistence goroutine appends completed coarse entries at its own pace.
func (r *vitalsRecorder) record(s vitalsSample) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fine.add(s)
	r.acc.add(s)
	if r.acc.count >= vitalsCoarsePerBucket {
		r.completeCoarseLocked()
	}
}

// completeCoarseLocked folds the accumulator into the coarse ring and queues
// the entry for the next persist. Caller holds mu.
func (r *vitalsRecorder) completeCoarseLocked() {
	entry := r.acc.flush()
	r.acc.reset()
	r.coarse.add(entry)
	r.pending = append(r.pending, entry)
	// A disk that stays unwritable would grow this without bound; the
	// entries are already in the ring, so drop the oldest unpersisted
	// ones past a full ring's worth rather than lose the history.
	if excess := len(r.pending) - vitalsCoarseCapacity; excess > 0 {
		r.pending = append(r.pending[:0], r.pending[excess:]...)
	}
}

func (r *vitalsRecorder) history() (fine []vitalsSample, coarse []vitalsCoarseEntry) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.fine.read(), r.coarse.read()
}

func (r *vitalsRecorder) latest() (vitalsSample, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.fine.Count == 0 {
		return vitalsSample{}, false
	}
	return r.fine.Values[(r.fine.Next-1+vitalsFineCapacity)%vitalsFineCapacity], true
}

// persist appends every completed coarse entry to the segment files. It is the disk-bound half of recording and runs on the
// persistence goroutine, never the sampling ticker. When an append fails
// partway, only the unwritten suffix stays queued for the next attempt;
// entries already in the file are never written twice. persistMu holds for
// the whole call, so a second persist - the exit flush - cannot return
// while this one is still writing: it queues, then runs on whatever the
// first persist left queued. A process that does not hold the writer lock
// keeps everything queued in memory and retries on the next persist.
func (r *vitalsRecorder) persist() error { return r.persistWith(false) }

// persistFinal is persist for a shutdown: it also folds the partial bucket, so
// a clean stop loses nothing. The periodic persist leaves that bucket alone,
// or it would cut entries short and the ring would hold less than a day.
func (r *vitalsRecorder) persistFinal() error { return r.persistWith(true) }

func (r *vitalsRecorder) persistWith(final bool) error {
	r.persistMu.Lock()
	defer r.persistMu.Unlock()
	r.mu.Lock()
	if final && r.acc.count > 0 {
		r.completeCoarseLocked()
	}
	pending := r.pending
	r.pending = nil
	r.mu.Unlock()
	if len(pending) == 0 {
		// Still try to become the writer (and with it merge whatever
		// the previous writer left on disk) so a successor takes over
		// promptly instead of only when it next has entries.
		r.segMu.Lock()
		_, _, err := r.ensureWriterLocked()
		r.segMu.Unlock()
		if errors.Is(err, errVitalsNotWriter) {
			return nil
		}
		return err
	}
	committed, err := r.appendSegments(pending)
	if errors.Is(err, errVitalsNotWriter) {
		committed, err = 0, nil
	}
	if committed < len(pending) {
		r.mu.Lock()
		r.pending = append(pending[committed:], r.pending...)
		r.mu.Unlock()
	}
	return err
}

// close flushes the partial bucket and pending entries, then closes the
// segment handle and releases the writer lock so a successor can take over
// at once. Call after the persistence goroutine has stopped; a persist
// still in flight finishing on another goroutine is waited out via
// persistMu.
func (r *vitalsRecorder) close() error {
	err := r.persistFinal()
	r.segMu.Lock()
	defer r.segMu.Unlock()
	if r.segFile != nil {
		_ = r.segFile.Close()
		r.segFile = nil
	}
	if r.lockRelease != nil {
		r.lockRelease()
		r.lockRelease = nil
	}
	r.hasLock = false
	return err
}

// vitalsExitLogWait is how long an exit waits for the line that reports a
// failed final persist.
const vitalsExitLogWait = 500 * time.Millisecond

// flushVitalsOnExit persists pending coarse entries (including the partial
// bucket) before a hotswap exit path that skips main's shutdown block and
// the recorder's own close, bounded so a stalled disk cannot hold the exit
// (the same shape as flushLifetimeAndClientsOnExit). Waiting is real, not
// just queue-shaped: persist serializes on persistMu, so this flush queues
// behind a periodic persist already in flight - entries it drained - and
// that persist's writes land before this returns, unless the timeout fires
// first and the exit proceeds without them. Reporting a failure is bounded
// too: that log is usually on the same disk.
func flushVitalsOnExit(timeout time.Duration) {
	r := activeVitals.Load()
	if r == nil {
		return
	}
	done := make(chan error, 1)
	go func() { done <- r.persistFinal() }()
	select {
	case err := <-done:
		if err != nil {
			critLogBounded(vitalsExitLogWait, "[vitals] final persist at exit failed: %v\n", err)
		}
	case <-time.After(timeout):
		critLogBounded(vitalsExitLogWait, "[vitals] final persist did not finish within %s before exit\n", timeout)
	}
}

// appendSegments writes entries to the segment files and reports how many
// of them are resolved - written by this call or already on disk from a
// previous writer (dropped by the merge on lock acquisition). A failed
// write stops the batch: the caller retries from the first unresolved
// entry onward, and any partial line from the failed write is rolled back
// so the retry does not fuse onto the fragment; when that rollback itself
// fails, the recorder rotates to a fresh segment and the retry starts
// there, leaving the fragment behind in the abandoned segment. A Sync
// failure still counts every written entry as committed - the bytes are in
// the file and the next successful Sync flushes them, while rewriting
// them would duplicate history. When another process holds the writer
// lock, nothing is written and errVitalsNotWriter comes back with 0.
func (r *vitalsRecorder) appendSegments(entries []vitalsCoarseEntry) (int, error) {
	r.segMu.Lock()
	defer r.segMu.Unlock()
	if err := os.MkdirAll(r.dir, 0700); err != nil {
		return 0, err
	}
	diskUnix, _, err := r.ensureWriterLocked()
	if err != nil {
		return 0, err
	}
	// Drop batch entries the merge found already on disk (a predecessor
	// persisted the same minute bucket), remembering each survivor's
	// index so a mid-batch failure still reports an exact count in
	// original-batch terms.
	var writes []int
	for i, entry := range entries {
		if !diskUnix[entry.Unix] {
			writes = append(writes, i)
		}
	}
	resolvedUpTo := func(k int) int {
		if k < len(writes) {
			return writes[k]
		}
		return len(entries)
	}
	if r.segFile == nil {
		if err := r.openSegmentLocked(r.segNum); err != nil {
			return 0, err
		}
	}
	for k, idx := range writes {
		entry := entries[idx]
		line, err := json.Marshal(entry)
		if err != nil {
			return resolvedUpTo(k), err
		}
		line = append(line, '\n')
		if r.segSize > 0 && r.segSize+int64(len(line)) > vitalsSegmentMaxBytes {
			if err := r.rotateSegmentLocked(); err != nil {
				return resolvedUpTo(k), err
			}
		}
		before := r.segSize
		n, err := r.segFile.Write(line)
		if err == nil && n != len(line) {
			err = io.ErrShortWrite
		}
		if err != nil {
			if n > 0 {
				// Roll back the partial line; the entry stays
				// unwritten and the retry starts on a clean tail.
				// If the rollback fails the fragment stays in
				// this segment, so abandon it: rotate to a
				// fresh segment and let the retry write there.
				// A failed rotation leaves segFile nil and the
				// next append reopens this segment, whose
				// torn-tail repair then cuts the fragment.
				if terr := r.segFile.Truncate(before); terr != nil {
					_ = r.rotateSegmentLocked()
				}
			}
			return resolvedUpTo(k), err
		}
		r.segSize += int64(len(line))
	}
	return len(entries), r.segFile.Sync()
}

// ensureWriterLocked makes this recorder the sole segment writer if it is
// not already, taking the OS advisory lock on vitals.lock (see
// tryVitalsWriterLock). On the transition it reloads and merges the
// segments left by any previous writer before returning the set of entry
// timestamps already on disk, so the caller can drop duplicates instead
// of writing them twice. Another holder is errVitalsNotWriter, not an
// error: the caller keeps its entries in memory and retries. Caller holds
// segMu; the directory must exist.
func (r *vitalsRecorder) ensureWriterLocked() (diskUnix map[int64]bool, acquired bool, err error) {
	if r.hasLock {
		return nil, true, nil
	}
	release, ok, err := tryVitalsWriterLock(filepath.Join(r.dir, vitalsLockName))
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, errVitalsNotWriter
	}
	r.lockRelease = release
	r.hasLock = true
	diskUnix, err = r.reloadMergedLocked()
	if err != nil {
		// Hand the lock back so the next attempt re-acquires and
		// re-merges from disk instead of writing on an unmerged,
		// possibly stale segment position.
		release()
		r.lockRelease = nil
		r.hasLock = false
		return nil, false, err
	}
	return diskUnix, true, nil
}

// reloadMergedLocked reads every segment, merges the entries into the
// coarse ring deduped by timestamp (disk wins over an in-memory copy of
// the same minute, queued pending entries already on disk are dropped),
// adopts the newest segment for appending and prunes to the strict bound.
// Caller holds segMu and the writer lock.
func (r *vitalsRecorder) reloadMergedLocked() (map[int64]bool, error) {
	segs, err := vitalsSegmentFiles(r.dir)
	if err != nil {
		return nil, err
	}
	var entries []vitalsCoarseEntry
	newest := 0
	for _, seg := range segs {
		if seg.num > newest {
			newest = seg.num
		}
		segEntries, err := readVitalsSegment(filepath.Join(r.dir, seg.name))
		if err != nil {
			continue
		}
		entries = append(entries, segEntries...)
	}
	diskUnix := r.mergeDiskEntriesLocked(entries)
	if r.segFile == nil && newest > 0 {
		if err := r.openSegmentLocked(newest); err != nil {
			return nil, err
		}
	}
	if err := r.pruneSegmentsLocked(); err != nil {
		return nil, err
	}
	return diskUnix, nil
}

// mergeDiskEntriesLocked folds disk entries into the coarse ring and the
// pending queue, deduped by entry timestamp, keeping the newest
// vitalsCoarseCapacity entries. Disk copies win over in-memory ones for
// the same timestamp - the previous writer's persisted values are the
// record, and a queued copy of the same minute must not be written again.
// Returns the set of timestamps present on disk. Caller holds segMu.
func (r *vitalsRecorder) mergeDiskEntriesLocked(disk []vitalsCoarseEntry) map[int64]bool {
	diskUnix := make(map[int64]bool, len(disk))
	merged := make(map[int64]vitalsCoarseEntry, len(disk))
	for _, entry := range disk {
		if diskUnix[entry.Unix] {
			continue
		}
		diskUnix[entry.Unix] = true
		merged[entry.Unix] = entry
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, entry := range r.coarse.read() {
		if _, ok := merged[entry.Unix]; !ok {
			merged[entry.Unix] = entry
		}
	}
	pending := r.pending[:0]
	for _, entry := range r.pending {
		if !diskUnix[entry.Unix] {
			pending = append(pending, entry)
		}
	}
	r.pending = pending
	timestamps := make([]int64, 0, len(merged))
	for unix := range merged {
		timestamps = append(timestamps, unix)
	}
	sort.Slice(timestamps, func(i, j int) bool { return timestamps[i] < timestamps[j] })
	r.coarse = newVitalsCoarseRing(vitalsCoarseCapacity)
	for _, unix := range timestamps {
		r.coarse.add(merged[unix])
	}
	return diskUnix
}

// openSegmentLocked opens (creating if needed) segment num for appending and
// adopts its current size. Caller holds segMu. A torn tail from a crash
// mid-append (partial final line, no newline) is cut back to the last
// complete line first: appending after the fragment would fuse the next
// entry into it and lose both on the next load.
func (r *vitalsRecorder) openSegmentLocked(num int) error {
	if num <= 0 {
		num = 1
	}
	// O_RDWR (not O_WRONLY) so the torn-tail check below can read the last
	// byte through the same handle; O_APPEND still pins every Write to the
	// end of file.
	f, err := os.OpenFile(vitalsSegmentPath(r.dir, num), os.O_RDWR|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	size := info.Size()
	if size > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], size-1); err != nil {
			f.Close()
			return err
		} else if last[0] != '\n' {
			size = lastNewlineOffset(f, size)
			if err := f.Truncate(size); err != nil {
				f.Close()
				return err
			}
		}
	}
	r.segFile = f
	r.segNum = num
	r.segSize = size
	return nil
}

// lastNewlineOffset returns the offset just past the last newline in the
// first size bytes of f, or 0 when there is none. Segments are bounded
// (vitalsSegmentMaxBytes), so the backward scan stays cheap.
func lastNewlineOffset(f vitalsSegmentFile, size int64) int64 {
	var buf [8192]byte
	for end := size; end > 0; {
		start := end - int64(len(buf))
		if start < 0 {
			start = 0
		}
		n, _ := f.ReadAt(buf[:end-start], start)
		for i := int64(n) - 1; i >= 0; i-- {
			if buf[i] == '\n' {
				return start + i + 1
			}
		}
		if n == 0 {
			break
		}
		end = start
	}
	return 0
}

// rotateSegmentLocked closes the current segment, opens the next and prunes
// all but the newest vitalsMaxSegments. Caller holds segMu.
func (r *vitalsRecorder) rotateSegmentLocked() error {
	if r.segFile != nil {
		_ = r.segFile.Sync()
		_ = r.segFile.Close()
		r.segFile = nil
	}
	if err := r.openSegmentLocked(r.segNum + 1); err != nil {
		return err
	}
	return r.pruneSegmentsLocked()
}

// pruneSegmentsLocked removes the oldest segment files until at most
// vitalsMaxSegments remain. The writer is the only process that ever
// prunes and every file left is sealed except the one it has open, so the
// bound is strict with no exemptions: the open segment is skipped (it is
// the newest anyway) and a failed Remove does not count as pruning - the
// next oldest is tried instead, so one stubborn file cannot stop the
// bound from being enforced with the files that can be removed. Caller
// holds segMu and the writer lock.
func (r *vitalsRecorder) pruneSegmentsLocked() error {
	segs, err := vitalsSegmentFiles(r.dir)
	if err != nil {
		return err
	}
	openName := ""
	if r.segFile != nil {
		openName = filepath.Base(vitalsSegmentPath(r.dir, r.segNum))
	}
	remaining := len(segs)
	for _, seg := range segs {
		if remaining <= vitalsMaxSegments {
			break
		}
		if seg.name == openName {
			continue
		}
		if err := os.Remove(filepath.Join(r.dir, seg.name)); err != nil {
			continue
		}
		remaining--
	}
	return nil
}

// vitalsSegmentPath names segment num. A non-positive num keeps sequence 1,
// which only zero-value recorders (never newVitalsRecorder) would produce.
func vitalsSegmentPath(dir string, num int) string {
	if num <= 0 {
		num = 1
	}
	return filepath.Join(dir, fmt.Sprintf("vitals-seg-%06d.jsonl", num))
}

// parseVitalsSegmentName splits a plain numbered segment file name into its
// sequence number. Anything else - including the pid-named files an
// intermediate format wrote - is rejected and ignored.
func parseVitalsSegmentName(name string) (num int, ok bool) {
	if !strings.HasPrefix(name, "vitals-seg-") || !strings.HasSuffix(name, ".jsonl") {
		return 0, false
	}
	mid := strings.TrimSuffix(strings.TrimPrefix(name, "vitals-seg-"), ".jsonl")
	n, err := strconv.Atoi(mid)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

type vitalsSegmentInfo struct {
	name    string
	num     int
	modTime time.Time
}

// vitalsSegmentFiles lists every plain segment file in dir, oldest
// modification first.
func vitalsSegmentFiles(dir string) ([]vitalsSegmentInfo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var segs []vitalsSegmentInfo
	for _, e := range entries {
		num, ok := parseVitalsSegmentName(e.Name())
		if !ok || e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		segs = append(segs, vitalsSegmentInfo{name: e.Name(), num: num, modTime: info.ModTime()})
	}
	sort.Slice(segs, func(i, j int) bool {
		if !segs[i].modTime.Equal(segs[j].modTime) {
			return segs[i].modTime.Before(segs[j].modTime)
		}
		return segs[i].name < segs[j].name
	})
	return segs, nil
}

// load rebuilds the coarse ring from the segment files merged by entry
// time deduped by timestamp, so the ring ends holding the newest
// vitalsCoarseCapacity entries. The fine ring is memory-only and stays
// empty. A missing directory or no segments is fs.ErrNotExist; corrupt
// lines and segments are skipped so a torn write costs only its own
// entries. Load also tries to become the writer: when it succeeds it
// adopts the newest segment for appending and prunes to the strict bound;
// when another process holds the lock it merges read-only and a later
// persist re-acquires, re-merges and only then writes - which is how a
// hotswap successor picks up parent entries written after its own load.
func (r *vitalsRecorder) load() error {
	r.segMu.Lock()
	defer r.segMu.Unlock()
	segs, err := vitalsSegmentFiles(r.dir)
	if err != nil {
		return err
	}
	if len(segs) == 0 {
		if err := os.MkdirAll(r.dir, 0700); err == nil {
			// Become the writer now so the first persist appends
			// without another directory scan; the error is the
			// caller's to see as ErrNotExist either way.
			_, _, _ = r.ensureWriterLocked()
		}
		return fs.ErrNotExist
	}
	if _, acquired, err := r.ensureWriterLocked(); err != nil && !errors.Is(err, errVitalsNotWriter) {
		return err
	} else if !acquired {
		// Not the writer: merge what is on disk read-only. The
		// writer may append a whole line concurrently; a torn
		// final line is skipped by the reader, and the next
		// acquire re-merges everything anyway.
		var entries []vitalsCoarseEntry
		for _, seg := range segs {
			segEntries, err := readVitalsSegment(filepath.Join(r.dir, seg.name))
			if err != nil {
				continue
			}
			entries = append(entries, segEntries...)
		}
		r.mergeDiskEntriesLocked(entries)
	}
	return nil
}

// readVitalsSegment parses one entry per line, skipping blank and
// unparseable lines: a torn final line from a crash mid-append reads here
// and is dropped, leaving every complete entry intact.
func readVitalsSegment(path string) ([]vitalsCoarseEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var entries []vitalsCoarseEntry
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var entry vitalsCoarseEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}
		entries = append(entries, entry)
	}
	return entries, scanner.Err()
}

var activeVitals atomic.Pointer[vitalsRecorder]

func vitalsGoroutines() int {
	samples := []metrics.Sample{{Name: "/sched/goroutines:goroutines"}}
	metrics.Read(samples)
	if samples[0].Value.Kind() == metrics.KindUint64 {
		return int(samples[0].Value.Uint64())
	}
	return 0
}

func collectVitals(s incidentSample) vitalsSample {
	samples := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}, {Name: "/memory/classes/heap/stacks:bytes"}, {Name: "/gc/heap/goal:bytes"}, {Name: "/gc/heap/allocs:bytes"}, {Name: "/gc/cycles/total:gc-cycles"}}
	metrics.Read(samples)
	value := func(i int) uint64 {
		if samples[i].Value.Kind() == metrics.KindUint64 {
			return samples[i].Value.Uint64()
		}
		return 0
	}
	var resources SnapshotResources
	readProcResources(&resources)
	load1, load5, _ := getSystemLoad()
	return vitalsSample{Unix: s.at.Unix(), Goroutines: s.goroutines, HeapFraction: s.heapFrac, Proxies: connect.ReadProxyVitals(), HeapObjects: value(0), HeapStacks: value(1), HeapGoal: value(2), AllocBytes: value(3), GCCycles: value(4), Connections: int64(connect.ActiveConnectionCount()), Streams: connect.StreamSequencesLive(), RSS: resources.RSSBytes, OpenFDs: resources.OpenFDs, Load1: load1, Load5: load5}
}

// observe records one incident sample. Persistence and the proxy.state
// refresh deliberately do not run here: they are disk-bound and belong to
// the persistence goroutine, so a slow disk can never delay the ticker's
// next sample or its incident detection.
func (r *vitalsRecorder) observe(s incidentSample) {
	r.record(collectVitals(s))
}

func writeVitalsMetrics(b *strings.Builder) {
	r := activeVitals.Load()
	if r == nil {
		return
	}
	s, ok := r.latest()
	if !ok {
		return
	}
	fmt.Fprintf(b, "# HELP urnet_vitals_sample_timestamp_seconds Time of the latest vitals sample.\n# TYPE urnet_vitals_sample_timestamp_seconds gauge\nurnet_vitals_sample_timestamp_seconds %d\n", s.Unix)
	fmt.Fprintf(b, "# HELP urnet_vitals_proxies Proxy transition states in the latest sample.\n# TYPE urnet_vitals_proxies gauge\nurnet_vitals_proxies{state=\"up\"} %d\nurnet_vitals_proxies{state=\"connecting\"} %d\nurnet_vitals_proxies{state=\"parked\"} %d\nurnet_vitals_proxies{state=\"down\"} %d\n", s.Proxies.Up, s.Proxies.Connecting, s.Proxies.Parked, s.Proxies.Down)
	for _, v := range []struct {
		name  string
		value uint64
	}{
		{"goroutines", uint64(s.Goroutines)}, {"heap_objects_bytes", s.HeapObjects}, {"heap_stacks_bytes", s.HeapStacks}, {"heap_goal_bytes", s.HeapGoal}, {"alloc_bytes", s.AllocBytes}, {"gc_cycles", s.GCCycles}, {"connections", uint64(s.Connections)}, {"stream_sequences", s.Streams}, {"rss_bytes", s.RSS}, {"open_fds", s.OpenFDs}, {"moved_rx_bytes", s.Proxies.MovedRx}, {"moved_tx_bytes", s.Proxies.MovedTx}, {"billable_rx_bytes", s.Proxies.BillableRx}, {"billable_tx_bytes", s.Proxies.BillableTx}, {"auth_failures", s.Proxies.AuthFailures}, {"timeouts", s.Proxies.Timeouts}, {"rejections", s.Proxies.Rejections}, {"transport_drops", s.Proxies.TransportDrops},
	} {
		fmt.Fprintf(b, "# HELP urnet_vitals_%s Value at the latest vitals sample.\n# TYPE urnet_vitals_%s gauge\nurnet_vitals_%s %d\n", v.name, v.name, v.name, v.value)
	}
	fmt.Fprintf(b, "# HELP urnet_vitals_heap_fraction Heap fraction at the latest vitals sample.\n# TYPE urnet_vitals_heap_fraction gauge\nurnet_vitals_heap_fraction %g\n# HELP urnet_vitals_load1 One minute system load at the latest vitals sample.\n# TYPE urnet_vitals_load1 gauge\nurnet_vitals_load1 %g\n# HELP urnet_vitals_load5 Five minute system load at the latest vitals sample.\n# TYPE urnet_vitals_load5 gauge\nurnet_vitals_load5 %g\n", s.HeapFraction, s.Load1, s.Load5)

}

// The state file may also be changed by another process, so refresh this
// bounded summary periodically rather than caching a pointer to its proxy map.
// The rendered text excludes the provider age: the start timestamp rides
// alongside the cache and the age is computed at scrape time, so scrapes
// between refreshes never see a frozen value.
type proxyStateMetricsCache struct {
	text      string
	startedAt time.Time
}

var cachedProxyStateMetrics atomic.Pointer[proxyStateMetricsCache]

func refreshProxyStateMetrics() {
	state, err := readProxyState()
	if err != nil {
		return
	}
	rendered := renderProxyStateMetrics(state)
	cachedProxyStateMetrics.Store(&proxyStateMetricsCache{text: rendered, startedAt: state.StartedAt})
}

// providerAgeMetrics renders the proxy-set age for one scrape. Computing it
// here rather than at cache-refresh time keeps the gauge current between
// refreshes.
func providerAgeMetrics(startedAt time.Time) string {
	if startedAt.IsZero() {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# HELP urnet_provider_proxy_age_seconds How long managing current proxy set.\n")
	fmt.Fprintf(&b, "# TYPE urnet_provider_proxy_age_seconds gauge\n")
	fmt.Fprintf(&b, "urnet_provider_proxy_age_seconds %g\n", time.Since(startedAt).Seconds())
	return b.String()
}

func proxyStateMetricsForScrape() string {
	if activeVitals.Load() != nil {
		if p := cachedProxyStateMetrics.Load(); p != nil {
			return p.text + providerAgeMetrics(p.startedAt)
		}
		return ""
	}
	state, err := readProxyState()
	if err != nil {
		return ""
	}
	return renderProxyStateMetrics(state) + providerAgeMetrics(state.StartedAt)
}
