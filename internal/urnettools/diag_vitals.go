package urnettools

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Tool-side vitals history for `urnet-tools diag`.
//
// The running provider answers {"cmd":"vitals"} over the control
// socket with its fine and coarse rings; when it does not answer
// (stuck or stopped provider, or a provider too old to know the
// command), the same coarse entries are read from the plain segment
// files it persists in its state directory
// (vitals-seg-NNNNNN.jsonl, one entry per line). Either way diag
// summarises only the coarse entries: they already carry min/avg/max
// per minute for the last 24 hours, which is exactly the window the
// report shows, so the fine ring would only double-count its last
// hour.
//
// Reading stays cheap, matching the light diag capture: every input
// is size-bounded before it is read (socket reply cap, segment file
// and total caps, entry cap), segment lines are scanned one at a
// time, and nothing here forces a garbage collection. The summary
// text holds only numbers and times, so the copy written into the
// bundle (vitals.txt) carries no ids, addresses or credentials for
// the share archive's scrubber to remove; it still goes through
// that scrubber like every other allowlisted file.

// diagVitalsTimeout bounds the {"cmd":"vitals"} exchange. The
// provider just copies its rings under a read lock, so seconds are
// generous; on expiry the caller falls back to the segment files.
var diagVitalsTimeout = 5 * time.Second

// Read bounds for vitals history. Variables so tests can shrink
// them, mirroring the provider's segment bounds. The socket cap
// comfortably holds a full fine+coarse reply (about 1.4 MiB at
// production sizes) while staying a hard bound against a hostile
// socket; the generic control-socket cap of 1 MiB would clip a
// full 24h history. Segment caps mirror the provider's on-disk
// bound (four 512 KiB segments) with headroom, and reading stops
// at the newest files first so a directory planted with extra
// segments cannot crowd out recent history. The state directory
// scan itself is bounded the same way: entries are read in chunks
// under a hard scanned cap, only the newest few segment numbers
// are kept (the writer keeps four), and files opened is capped
// including empty or unreadable ones, so a planted directory
// cannot force unbounded reads, memory, or open attempts before
// the byte and entry caps ever apply.
var (
	diagVitalsMaxSocketBytes       int64 = 4 << 20
	diagVitalsMaxSegmentBytes      int64 = 4 << 20
	diagVitalsMaxSegmentFileBytes  int64 = 1 << 20
	diagVitalsMaxEntries                 = 4096
	diagVitalsMaxScannedDirEntries       = 4096
	diagVitalsDirScanChunkSize           = 128
	diagVitalsMaxSegmentsToRead          = 4
	diagVitalsMaxSegmentsToOpen          = 4
)

// diagVitalsSample mirrors the provider's fine vitals sample. Diag
// summarises the coarse ring only (see the file comment), so only
// the timestamp is read here.
type diagVitalsSample struct {
	Unix int64 `json:"unix"`
}

// diagVitalsCoarse mirrors one provider coarse entry (one minute
// bucketed from fine samples). Only the fields the 24h summary
// reports are decoded; the rest of the wire shape is ignored.
type diagVitalsCoarse struct {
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

	GoroutinesMin int `json:"goroutines_min"`
	GoroutinesAvg int `json:"goroutines_avg"`
	GoroutinesMax int `json:"goroutines_max"`

	ConnectionsMin int64 `json:"connections_min"`
	ConnectionsAvg int64 `json:"connections_avg"`
	ConnectionsMax int64 `json:"connections_max"`
}

// diagVitalsHistory mirrors the provider's vitalsHistory reply.
type diagVitalsHistory struct {
	Version int                `json:"version"`
	Fine    []diagVitalsSample `json:"fine"`
	Coarse  []diagVitalsCoarse `json:"coarse"`
}

// diagVitalsStats is the last-24-hours summary of one metric set:
// weighted averages over the coarse buckets in the window, and the
// time each metric peaked (its worst, largest, value).
type diagVitalsStats struct {
	windowStart time.Time
	windowEnd   time.Time
	buckets     int
	samples     int

	rssMin, rssMax   uint64
	rssAvg           float64
	rssPeak          time.Time
	fdMin, fdMax     uint64
	fdAvg            float64
	fdPeak           time.Time
	loadMin, loadMax float64
	loadAvg          float64
	loadPeak         time.Time
	gorMin, gorMax   int
	gorAvg           float64
	gorPeak          time.Time
	connMin, connMax int64
	connAvg          float64
	connPeak         time.Time
}

// diagVitalsSummarize folds coarse entries into the last-24-hours
// summary. The window is anchored at the newest entry rather than
// the wall clock, so a provider that has been down for a day still
// shows its last day of data instead of an empty report; the
// window bounds are printed with the summary so the anchoring is
// never hidden. Entries are sorted and deduplicated by timestamp
// (segment files can overlap across a hot swap), averages are
// weighted by each bucket's sample count, and a peak tie keeps the
// earliest time. ok is false when no usable entry remains.
func diagVitalsSummarize(entries []diagVitalsCoarse) (diagVitalsStats, bool) {
	var st diagVitalsStats
	var kept []diagVitalsCoarse
	// Sorting mutates its input, so filter into a fresh slice
	// instead of sorting the caller's entries.
	sorted := make([]diagVitalsCoarse, 0, len(entries))
	for _, e := range entries {
		if e.Unix > 0 {
			sorted = append(sorted, e)
		}
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Unix < sorted[j].Unix })
	for _, e := range sorted {
		if n := len(kept); n > 0 && kept[n-1].Unix == e.Unix {
			continue
		}
		kept = append(kept, e)
	}
	if len(kept) == 0 {
		return st, false
	}
	if len(kept) > diagVitalsMaxEntries {
		kept = kept[len(kept)-diagVitalsMaxEntries:]
	}
	anchor := kept[len(kept)-1].Unix
	windowStart := anchor - int64((24*time.Hour)/time.Second)
	st.windowStart = time.Unix(windowStart, 0).UTC()
	st.windowEnd = time.Unix(anchor, 0).UTC()

	var rssSum, fdSum, loadSum, gorSum, connSum float64
	for i, e := range kept {
		if e.Unix <= windowStart {
			continue
		}
		weight := e.Count
		if weight <= 0 {
			weight = 1
		}
		at := time.Unix(e.Unix, 0).UTC()
		if i == 0 || st.buckets == 0 {
			st.rssMin, st.rssMax, st.rssPeak = e.RSSMin, e.RSSMax, at
			st.fdMin, st.fdMax, st.fdPeak = e.OpenFDsMin, e.OpenFDsMax, at
			st.loadMin, st.loadMax, st.loadPeak = e.Load1Min, e.Load1Max, at
			st.gorMin, st.gorMax, st.gorPeak = e.GoroutinesMin, e.GoroutinesMax, at
			st.connMin, st.connMax, st.connPeak = e.ConnectionsMin, e.ConnectionsMax, at
		} else {
			if e.RSSMin < st.rssMin {
				st.rssMin = e.RSSMin
			}
			if e.RSSMax > st.rssMax {
				st.rssMax, st.rssPeak = e.RSSMax, at
			}
			if e.OpenFDsMin < st.fdMin {
				st.fdMin = e.OpenFDsMin
			}
			if e.OpenFDsMax > st.fdMax {
				st.fdMax, st.fdPeak = e.OpenFDsMax, at
			}
			if e.Load1Min < st.loadMin {
				st.loadMin = e.Load1Min
			}
			if e.Load1Max > st.loadMax {
				st.loadMax, st.loadPeak = e.Load1Max, at
			}
			if e.GoroutinesMin < st.gorMin {
				st.gorMin = e.GoroutinesMin
			}
			if e.GoroutinesMax > st.gorMax {
				st.gorMax, st.gorPeak = e.GoroutinesMax, at
			}
			if e.ConnectionsMin < st.connMin {
				st.connMin = e.ConnectionsMin
			}
			if e.ConnectionsMax > st.connMax {
				st.connMax, st.connPeak = e.ConnectionsMax, at
			}
		}
		st.buckets++
		st.samples += weight
		w := float64(weight)
		rssSum += float64(e.RSSAvg) * w
		fdSum += float64(e.OpenFDsAvg) * w
		loadSum += e.Load1Avg * w
		gorSum += float64(e.GoroutinesAvg) * w
		connSum += float64(e.ConnectionsAvg) * w
	}
	if st.buckets == 0 || st.samples == 0 {
		return diagVitalsStats{}, false
	}
	n := float64(st.samples)
	st.rssAvg = rssSum / n
	st.fdAvg = fdSum / n
	st.loadAvg = loadSum / n
	st.gorAvg = gorSum / n
	st.connAvg = connSum / n
	return st, true
}

// text renders the summary as the short section shown in the diag
// report and written to vitals.txt.
func (s diagVitalsStats) text(source string) string {
	var b strings.Builder
	b.WriteString("Vitals history (last 24 hours)\n")
	fmt.Fprintf(&b, "window: %s to %s UTC\n",
		s.windowStart.Format(time.RFC3339), s.windowEnd.Format(time.RFC3339))
	fmt.Fprintf(&b, "source: %s\n", source)
	fmt.Fprintf(&b, "samples: %d minute buckets (%d samples)\n", s.buckets, s.samples)
	fmt.Fprintf(&b, "memory (RSS): min %s avg %s max %s (peak at %s)\n",
		formatBytes(float64(s.rssMin)), formatBytes(s.rssAvg), formatBytes(float64(s.rssMax)),
		s.rssPeak.Format(time.RFC3339))
	fmt.Fprintf(&b, "open files: min %d avg %.1f max %d (peak at %s)\n",
		s.fdMin, s.fdAvg, s.fdMax, s.fdPeak.Format(time.RFC3339))
	fmt.Fprintf(&b, "load1: min %.2f avg %.2f max %.2f (peak at %s)\n",
		s.loadMin, s.loadAvg, s.loadMax, s.loadPeak.Format(time.RFC3339))
	fmt.Fprintf(&b, "goroutines: min %d avg %.1f max %d (peak at %s)\n",
		s.gorMin, s.gorAvg, s.gorMax, s.gorPeak.Format(time.RFC3339))
	fmt.Fprintf(&b, "connections: min %d avg %.1f max %d (peak at %s)\n",
		s.connMin, s.connAvg, s.connMax, s.connPeak.Format(time.RFC3339))
	return b.String()
}

// diagVitalsFromSocket asks the running provider for its vitals
// history over the control socket. The reply is read under
// diagVitalsMaxSocketBytes, a bound sized for a full history but
// still hard against a hostile socket.
func diagVitalsFromSocket(sock string) ([]diagVitalsCoarse, error) {
	resp, err := sendSocketRequestCheckedRawLimit(sock, controlRequest{Cmd: "vitals"}, diagVitalsTimeout, nil, diagVitalsMaxSocketBytes)
	if err != nil {
		return nil, err
	}
	if !resp.OK {
		msg := strings.TrimSpace(resp.Error)
		if msg == "" {
			msg = "provider refused the vitals request"
		}
		return nil, fmt.Errorf("%s", msg)
	}
	if resp.Vitals == nil {
		return nil, fmt.Errorf("provider answered vitals without a history")
	}
	return resp.Vitals.Coarse, nil
}

type diagVitalsCountingReader struct {
	r io.Reader
	n int64
}

func (c *diagVitalsCountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// parseDiagVitalsSegmentName splits a plain numbered segment file
// name into its sequence number, mirroring the provider writer.
// Anything else is ignored.
func parseDiagVitalsSegmentName(name string) (int, bool) {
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

// readDiagVitalsSegments reads coarse entries from the vitals
// segment files in the state directory, newest segment first, under hard
// directory-scan, byte, entry, and open caps. The directory is
// scanned in chunks (never all at once) up to
// diagVitalsMaxScannedDirEntries entries, and only the newest
// diagVitalsMaxSegmentsToRead segment numbers survive the scan:
// the writer keeps four segments, so anything older (or planted)
// is neither collected nor opened. Files are opened no-follow as
// regular files, so a planted symlink or FIFO at a segment name
// is skipped, never followed or allowed to block, and every open
// attempt counts against diagVitalsMaxSegmentsToOpen including
// empty or unreadable files. Blank and unparseable lines are
// skipped, so a torn final line from a crash mid-append costs only
// its own entry — the same judgement the provider's own loader
// makes.
func readDiagVitalsSegments(state *stateDirHandle) ([]diagVitalsCoarse, error) {
	type segment struct {
		name string
		num  int
	}
	dirFile, err := state.list()
	if err != nil {
		return nil, err
	}
	defer dirFile.Close()

	// Kept segment candidates, at most diagVitalsMaxSegmentsToRead
	// of them, so an arbitrarily large directory costs only the
	// scanned cap in time and one chunk in memory.
	var segs []segment
	chunkSize := diagVitalsDirScanChunkSize
	if chunkSize < 1 {
		chunkSize = 1
	}
	scanned := 0
	for scanned < diagVitalsMaxScannedDirEntries {
		n := chunkSize
		if remaining := diagVitalsMaxScannedDirEntries - scanned; remaining < n {
			n = remaining
		}
		if n < 1 {
			break
		}
		batch, readErr := dirFile.ReadDir(n)
		for _, e := range batch {
			scanned++
			num, ok := parseDiagVitalsSegmentName(e.Name())
			if !ok || e.IsDir() || e.Type()&os.ModeSymlink != 0 {
				continue
			}
			if diagVitalsMaxSegmentsToRead <= 0 {
				continue
			}
			if len(segs) < diagVitalsMaxSegmentsToRead {
				segs = append(segs, segment{name: e.Name(), num: num})
				continue
			}
			// Full: replace the smallest kept number only when
			// this candidate is newer, keeping the newest few.
			minIdx := 0
			for i := 1; i < len(segs); i++ {
				if segs[i].num < segs[minIdx].num {
					minIdx = i
				}
			}
			if num > segs[minIdx].num {
				segs[minIdx] = segment{name: e.Name(), num: num}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, readErr
		}
		if len(batch) == 0 {
			break
		}
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].num > segs[j].num })

	var out []diagVitalsCoarse
	var total int64
	opened := 0
	for _, seg := range segs {
		if opened >= diagVitalsMaxSegmentsToOpen {
			break
		}
		if total >= diagVitalsMaxSegmentBytes || len(out) >= diagVitalsMaxEntries {
			break
		}
		// Count the attempt before opening so empty and
		// unreadable segment files consume the budget too.
		opened++
		f, err := state.openReadable(seg.name)
		if err != nil {
			continue
		}
		limit := diagVitalsMaxSegmentBytes - total
		if limit > diagVitalsMaxSegmentFileBytes {
			limit = diagVitalsMaxSegmentFileBytes
		}
		counter := &diagVitalsCountingReader{r: io.LimitReader(f, limit)}
		scanner := bufio.NewScanner(counter)
		scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			var entry diagVitalsCoarse
			if err := json.Unmarshal(line, &entry); err != nil {
				continue
			}
			out = append(out, entry)
			if len(out) >= diagVitalsMaxEntries {
				break
			}
		}
		total += counter.n
		f.Close()
	}
	return out, nil
}

// diagVitalsHistoryText returns the last-24-hours section text and
// whether any history was available. With allowSocket the running
// provider is asked first over its control socket; any failure
// there (down, too old, oversize reply) falls back to the segment
// files in the state directory. The stuck-provider path passes
// allowSocket=false because the socket is already known to be
// down.
func diagVitalsHistoryText(p Provider, sock string, allowSocket bool) (string, bool) {
	if p.StateDir == "" {
		return "", false
	}
	var entries []diagVitalsCoarse
	source := ""
	if allowSocket {
		if got, err := diagVitalsFromSocket(sock); err == nil && len(got) > 0 {
			entries, source = got, "provider control socket"
		}
	}
	if len(entries) == 0 {
		state, err := openDiagState(p)
		if err != nil {
			return "", false
		}
		got, err := readDiagVitalsSegments(state)
		state.Close()
		if err != nil || len(got) == 0 {
			return "", false
		}
		entries = got
		if allowSocket {
			source = "vitals segment files (control socket vitals unavailable)"
		} else {
			source = "vitals segment files (provider did not answer)"
		}
	}
	stats, ok := diagVitalsSummarize(entries)
	if !ok {
		return "", false
	}
	return stats.text(source), true
}

// writeDiagVitalsFile writes the tool-computed vitals section into
// the bundle as vitals.txt (0600, handed to the bundle owner like
// the other tool-written files). This file — never a raw segment
// or socket payload — is the only form of the vitals history the
// share archive may carry, via its allowlist.
func writeDiagVitalsFile(bundleDir, text string) error {
	if err := diagWriteFile0600(bundleDir, "vitals.txt", text); err != nil {
		return err
	}
	return diagChownPathToOwner(bundleDir, filepath.Join(bundleDir, "vitals.txt"))
}
