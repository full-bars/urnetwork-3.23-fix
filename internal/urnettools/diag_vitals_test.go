package urnettools

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// diagVitalsTestBase anchors the synthetic vitals entries. The 24h
// window is anchored at the newest entry, so expectations below do
// not depend on the wall clock when the test runs.
var diagVitalsTestBase = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).Unix()

func diagVitalsTestEntry(unix int64, rssMin, rssAvg, rssMax, fdMin, fdAvg, fdMax uint64, loadMin, loadAvg, loadMax float64, gorMin, gorAvg, gorMax int, connMin, connAvg, connMax int64) string {
	return fmt.Sprintf(`{"unix":%d,"count":6,"rss_min":%d,"rss_avg":%d,"rss_max":%d,"open_fds_min":%d,"open_fds_avg":%d,"open_fds_max":%d,"load1_min":%v,"load1_avg":%v,"load1_max":%v,"load5_min":0,"load5_avg":0,"load5_max":0,"goroutines_min":%d,"goroutines_avg":%d,"goroutines_max":%d,"connections_min":%d,"connections_avg":%d,"connections_max":%d,"streams_min":0,"streams_avg":0,"streams_max":0,"heap_fraction_min":0,"heap_fraction_avg":0,"heap_fraction_max":0,"heap_objects_bytes":0,"heap_stacks_bytes":0,"heap_goal_bytes":0,"alloc_bytes":0,"gc_cycles":0,"proxies":{"Up":0,"Connecting":0,"Parked":0,"Down":0,"MovedRx":0,"MovedTx":0,"BillableRx":0,"BillableTx":0,"AuthFailures":0,"Timeouts":0,"Rejections":0,"TransportDrops":0}}`,
		unix, rssMin, rssAvg, rssMax, fdMin, fdAvg, fdMax, loadMin, loadAvg, loadMax, gorMin, gorAvg, gorMax, connMin, connAvg, connMax)
}

// diagVitalsTestEntries returns three coarse entries whose combined
// min/avg/max and peak times are known exactly. The newest entry is
// at base+2h, so the 24h window starts at base+2h-24h.
func diagVitalsTestEntries() []string {
	giB := uint64(1) << 30
	miB := uint64(1) << 20
	return []string{
		diagVitalsTestEntry(diagVitalsTestBase, 1*giB, 2*giB, 3*giB, 100, 110, 120, 0.5, 0.6, 0.7, 1000, 1100, 1200, 10, 12, 14),
		diagVitalsTestEntry(diagVitalsTestBase+3600, 2*giB, 4*giB, 8*giB, 90, 100, 300, 0.2, 0.4, 2.5, 900, 950, 5000, 5, 8, 40),
		diagVitalsTestEntry(diagVitalsTestBase+7200, 512*miB, 1*giB, 2*giB, 80, 90, 95, 0.1, 0.3, 0.4, 800, 850, 900, 1, 2, 3),
	}
}

func diagVitalsTestPeakTime() string {
	return time.Unix(diagVitalsTestBase+3600, 0).UTC().Format(time.RFC3339)
}

func readDiagVitalsTestDir(t *testing.T, dir string) ([]diagVitalsCoarse, error) {
	t.Helper()
	state, err := openDiagState(Provider{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	return readDiagVitalsSegments(state)
}

func writeDiagVitalsSegment(t *testing.T, dir, name string, entries []string) {
	t.Helper()
	body := strings.Join(entries, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeDiagVitalsProvider answers "diag" with a bundle in bundleDir
// and "vitals" with coarseJSON as the vitals history. Commands seen
// are appended to cmds in arrival order.
func fakeDiagVitalsProvider(t *testing.T, bundleDir string, coarseJSON string, cmds *[]string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix socket")
	}
	dir, err := socketTempDir("/tmp", os.TempDir(), "dg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "provider.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	replyBytes, _ := json.Marshal(diagReply{
		Dir: bundleDir, Files: []string{"summary.txt"}, RSSBytes: 1 << 20,
		HeapInuse: 1 << 20, HeapSys: 1 << 20, Goroutines: 3, UptimeSeconds: 60, Clients: 1,
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				line, _ := bufio.NewReader(c).ReadBytes('\n')
				var req controlRequest
				json.Unmarshal(line, &req)
				*cmds = append(*cmds, req.Cmd)
				switch req.Cmd {
				case "diag":
					json.NewEncoder(c).Encode(controlResponse{OK: true, Value: string(replyBytes)})
				case "vitals":
					fmt.Fprintf(c, `{"ok":true,"vitals":{"version":2,"fine":[],"coarse":[%s]}}`+"\n", coarseJSON)
				default:
					json.NewEncoder(c).Encode(controlResponse{Error: "unknown command " + req.Cmd})
				}
			}()
		}
	}()
	return dir
}

func makeDiagBundleDir(t *testing.T) string {
	t.Helper()
	bundle := filepath.Join(t.TempDir(), "diag", "20261215T120000Z")
	if err := os.MkdirAll(bundle, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "summary.txt"), []byte("Verdict: healthy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return bundle
}

func assertDiagVitalsSection(t *testing.T, where, text string) {
	t.Helper()
	peak := diagVitalsTestPeakTime()
	for _, want := range []string{
		"last 24 hours",
		"memory (RSS): min 512.0 MiB avg 2.3 GiB max 8.0 GiB",
		"open files: min 80 avg 100.0 max 300",
		"load1: min 0.10 avg 0.43 max 2.50",
		"goroutines: min 800 avg 966.7 max 5000",
		"connections: min 1 avg 7.3 max 40",
		"peak at " + peak,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("%s lacks %q:\n%s", where, want, text)
		}
	}
}

func TestDiagCmdVitalsFromSocketWritesSectionAndFile(t *testing.T) {
	stubDiagLogs(t, "", "test stub")
	bundle := makeDiagBundleDir(t)
	var cmds []string
	dir := fakeDiagVitalsProvider(t, bundle, strings.Join(diagVitalsTestEntries(), ","), &cmds)
	linkDiagRoot(t, dir, bundle)
	out, _, err := runDiagForTest(t, nil, Provider{Unit: "urnetwork.service", StateDir: dir, Running: true})
	if err != nil {
		t.Fatalf("diag: %v", err)
	}
	if len(cmds) != 2 || cmds[0] != "diag" || cmds[1] != "vitals" {
		t.Fatalf("provider saw commands %v, want [diag vitals]", cmds)
	}
	assertDiagVitalsSection(t, "stdout", out)
	if !strings.Contains(out, "provider control socket") {
		t.Errorf("stdout should name the socket source:\n%s", out)
	}
	body, err := os.ReadFile(filepath.Join(bundle, "vitals.txt"))
	if err != nil {
		t.Fatalf("bundle lacks tool-written vitals.txt: %v", err)
	}
	assertDiagVitalsSection(t, "vitals.txt", string(body))
	fi, err := os.Stat(filepath.Join(bundle, "vitals.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("vitals.txt mode = %v, want 0600", fi.Mode().Perm())
	}
}

func TestDiagCmdVitalsFallsBackToSegmentsWhenSocketUnknown(t *testing.T) {
	stubDiagLogs(t, "", "test stub")
	bundle := makeDiagBundleDir(t)
	reply := diagReply{Dir: bundle, Files: []string{"summary.txt"}, RSSBytes: 1 << 20, HeapInuse: 1 << 20, HeapSys: 1 << 20, Goroutines: 3, UptimeSeconds: 60, Clients: 1}
	b, _ := json.Marshal(reply)
	// fakeDiagProvider answers every non-diag command with
	// "unknown command", as an older provider answers "vitals".
	dir := fakeDiagProvider(t, controlResponse{OK: true, Value: string(b)}, 0)
	writeDiagVitalsSegment(t, dir, "vitals-seg-000001.jsonl", diagVitalsTestEntries())
	linkDiagRoot(t, dir, bundle)
	out, _, err := runDiagForTest(t, nil, Provider{Unit: "urnetwork.service", StateDir: dir, Running: true})
	if err != nil {
		t.Fatalf("diag: %v", err)
	}
	assertDiagVitalsSection(t, "stdout", out)
	if !strings.Contains(out, "segment files") {
		t.Errorf("stdout should name the segment-file fallback:\n%s", out)
	}
	body, err := os.ReadFile(filepath.Join(bundle, "vitals.txt"))
	if err != nil {
		t.Fatalf("bundle lacks vitals.txt from the segment fallback: %v", err)
	}
	assertDiagVitalsSection(t, "vitals.txt", string(body))
}

func TestDiagStuckBundleIncludesVitalsFromSegments(t *testing.T) {
	stubDiagLogs(t, "recent log line\n", "test stub")
	dir := t.TempDir()
	giB := uint64(1) << 30
	// An entry 25h before the newest must fall outside the window:
	// its 99 GiB peak must not appear.
	old := diagVitalsTestEntry(diagVitalsTestBase+7200-25*3600, 99*giB, 99*giB, 99*giB, 9999, 9999, 9999, 9.9, 9.9, 9.9, 99999, 99999, 99999, 9999, 9999, 9999)
	writeDiagVitalsSegment(t, dir, "vitals-seg-000002.jsonl", append(diagVitalsTestEntries(), old))
	out, _, err := runDiagForTest(t, nil, Provider{Unit: "urnetwork.service", StateDir: dir, Running: false})
	if err != nil {
		t.Fatalf("diag: %v", err)
	}
	assertDiagVitalsSection(t, "stdout", out)
	if strings.Contains(out, "99.0 GiB") {
		t.Errorf("stdout includes a peak from outside the 24h window:\n%s", out)
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "diag"))
	if len(entries) != 1 || !strings.HasSuffix(entries[0].Name(), "-stuck") {
		t.Fatalf("stuck bundle entries = %v, want one -stuck dir", entries)
	}
	stuck := filepath.Join(dir, "diag", entries[0].Name())
	body, err := os.ReadFile(filepath.Join(stuck, "vitals.txt"))
	if err != nil {
		t.Fatalf("stuck bundle lacks vitals.txt: %v", err)
	}
	assertDiagVitalsSection(t, "vitals.txt", string(body))
	summary, _ := os.ReadFile(filepath.Join(stuck, "summary.txt"))
	if !strings.Contains(string(summary), "last 24 hours") || !strings.Contains(string(summary), "vitals.txt") {
		t.Errorf("stuck summary lacks the vitals section or its file listing:\n%s", summary)
	}
	if strings.Contains(string(summary), "99.0 GiB") {
		t.Errorf("stuck summary includes an out-of-window peak:\n%s", summary)
	}
}

func TestDiagShareIncludesOnlyToolWrittenVitalsText(t *testing.T) {
	bundle := seedShareBundle(t)
	hostname, _ := os.Hostname()
	id := "019e8f3a-1234-4abc-8def-0123456789ab"
	// A tool-written vitals.txt carrying material that must be
	// scrubbed like every other share file, plus raw history files
	// that must never enter the archive at all.
	vitals := "Vitals history (last 24 hours)\nhost " + hostname + " token=tok_secret_999 client " + id + "\nmemory (RSS): min 512.0 MiB avg 2.3 GiB max 8.0 GiB\n"
	if err := os.WriteFile(filepath.Join(bundle, "vitals.txt"), []byte(vitals), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "vitals-seg-000001.jsonl"), []byte(`{"unix":1,"note":"tok_secret_999 `+id+`"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "vitals.json"), []byte(`{"note":"tok_secret_999"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	archive, err := buildTestShareArchive(bundle)
	if err != nil {
		t.Fatalf("buildShareArchive: %v", err)
	}
	entries := readShareArchive(t, archive)
	body, ok := entries["vitals.txt"]
	if !ok {
		t.Fatalf("share archive lacks vitals.txt; entries: %v", keysOf(entries))
	}
	for _, leak := range []string{"tok_secret_999", id, hostname} {
		if leak != "" && strings.Contains(body, leak) {
			t.Errorf("share vitals.txt leaks %q: %s", leak, body)
		}
	}
	if !strings.Contains(body, "redacted-id-1") {
		t.Errorf("share vitals.txt lacks the id stand-in: %s", body)
	}
	for _, raw := range []string{"vitals-seg-000001.jsonl", "vitals.json"} {
		if _, ok := entries[raw]; ok {
			t.Errorf("share archive contains raw history file %s", raw)
		}
	}
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestDiagVitalsSummarizeWindowsWeightsAndDedup(t *testing.T) {
	if _, ok := diagVitalsSummarize(nil); ok {
		t.Fatal("empty history summarised successfully")
	}
	if _, ok := diagVitalsSummarize([]diagVitalsCoarse{{Unix: 0, RSSMax: 1}}); ok {
		t.Fatal("zero-timestamp entry summarised successfully")
	}
	anchor := diagVitalsTestBase + 7200
	entries := []diagVitalsCoarse{
		// Exactly at the window start: outside the 24h window.
		{Unix: anchor - 86400, Count: 6, RSSMin: 1, RSSAvg: 99999, RSSMax: 99999},
		{Unix: diagVitalsTestBase, Count: 2, RSSMin: 50, RSSAvg: 100, RSSMax: 300},
		// Peak tie with the entry above: the earliest time wins.
		{Unix: diagVitalsTestBase + 3600, Count: 1, RSSMin: 60, RSSAvg: 400, RSSMax: 300},
		// Duplicate timestamp with absurd values: deduplicated away.
		{Unix: diagVitalsTestBase + 3600, Count: 1, RSSMin: 1, RSSAvg: 99999, RSSMax: 99999},
		{Unix: anchor, Count: 0, RSSMin: 70, RSSAvg: 90, RSSMax: 120},
	}
	st, ok := diagVitalsSummarize(entries)
	if !ok {
		t.Fatal("history did not summarise")
	}
	if st.buckets != 3 || st.samples != 4 { // weights 2 + 1 + (count 0 counts as 1)
		t.Errorf("buckets/samples = %d/%d, want 3/4", st.buckets, st.samples)
	}
	if st.rssMin != 50 || st.rssMax != 300 {
		t.Errorf("rss min/max = %d/%d, want 50/300", st.rssMin, st.rssMax)
	}
	if want := (100*2 + 400*1 + 90*1) / 4.0; st.rssAvg != want {
		t.Errorf("rss avg = %v, want weighted %v", st.rssAvg, want)
	}
	if got := st.rssPeak.Format(time.RFC3339); got != time.Unix(diagVitalsTestBase, 0).UTC().Format(time.RFC3339) {
		t.Errorf("rss peak at %s, want the earliest tied peak %s", got, time.Unix(diagVitalsTestBase, 0).UTC().Format(time.RFC3339))
	}
	if st.windowEnd.Unix() != anchor || st.windowStart.Unix() != anchor-86400 {
		t.Errorf("window = %v..%v, want anchored at the newest entry", st.windowStart, st.windowEnd)
	}
}

func TestReadDiagVitalsSegmentsSkipsCorruptAndNonSegmentFiles(t *testing.T) {
	dir := t.TempDir()
	good := diagVitalsTestEntries()
	body := "\nnot json\n" + good[0] + "\n{\"unix\": broken}\n" + good[1] + "\n"
	writeDiagVitalsSegment(t, dir, "vitals-seg-000001.jsonl", nil)
	if err := os.WriteFile(filepath.Join(dir, "vitals-seg-000001.jsonl"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// Files that are not plain numbered segments are ignored, even
	// with valid entries inside.
	if err := os.WriteFile(filepath.Join(dir, "vitals-seg-abc.jsonl"), []byte(good[2]+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "other.jsonl"), []byte(good[2]+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readDiagVitalsTestDir(t, dir)
	if err != nil {
		t.Fatalf("readDiagVitalsSegments: %v", err)
	}
	if len(got) != 2 || got[0].Unix != diagVitalsTestBase || got[1].Unix != diagVitalsTestBase+3600 {
		t.Fatalf("entries = %+v, want the two good lines in file order", got)
	}
}

func TestReadDiagVitalsSegmentsRefusesSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privilege on windows")
	}
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "payload.jsonl")
	if err := os.WriteFile(outside, []byte(diagVitalsTestEntries()[0]+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "vitals-seg-000001.jsonl")); err != nil {
		t.Fatal(err)
	}
	got, err := readDiagVitalsTestDir(t, dir)
	if err != nil {
		t.Fatalf("readDiagVitalsSegments: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("symlinked segment was read: %+v", got)
	}
}

func TestReadDiagVitalsSegmentsHonorsFileByteCap(t *testing.T) {
	prev := diagVitalsMaxSegmentFileBytes
	diagVitalsMaxSegmentFileBytes = 64
	t.Cleanup(func() { diagVitalsMaxSegmentFileBytes = prev })
	dir := t.TempDir()
	writeDiagVitalsSegment(t, dir, "vitals-seg-000001.jsonl", diagVitalsTestEntries())
	got, err := readDiagVitalsTestDir(t, dir)
	if err != nil {
		t.Fatalf("readDiagVitalsSegments: %v", err)
	}
	// 64 bytes cannot hold one whole entry line, so nothing usable
	// may come back rather than a partial-file flood of entries.
	if len(got) != 0 {
		t.Fatalf("entries past the byte cap were read: %+v", got)
	}
}

func TestReadDiagVitalsSegmentsKeepsOnlyNewestFewSegments(t *testing.T) {
	dir := t.TempDir()
	for num := 1; num <= 8; num++ {
		entry := diagVitalsTestEntry(diagVitalsTestBase+int64(num)*3600, 1, 1, 1, 1, 1, 1, 0, 0, 0, 1, 1, 1, 1, 1, 1)
		writeDiagVitalsSegment(t, dir, fmt.Sprintf("vitals-seg-%06d.jsonl", num), []string{entry})
	}
	got, err := readDiagVitalsTestDir(t, dir)
	if err != nil {
		t.Fatalf("readDiagVitalsSegments: %v", err)
	}
	// The writer keeps only the newest four segments, so the reader
	// must not collect or open older planted segments either.
	want := []int64{8, 7, 6, 5}
	if len(got) != len(want) {
		t.Fatalf("entries = %+v, want only segments %v", got, want)
	}
	for i, num := range want {
		if got[i].Unix != diagVitalsTestBase+num*3600 {
			t.Fatalf("entry %d unix = %d, want segment %d first (newest first)", i, got[i].Unix, num)
		}
	}
}

func TestReadDiagVitalsSegmentsEmptyNewestConsumeOpenBudget(t *testing.T) {
	dir := t.TempDir()
	valid := diagVitalsTestEntry(diagVitalsTestBase, 1, 1, 1, 1, 1, 1, 0, 0, 0, 1, 1, 1, 1, 1, 1)
	writeDiagVitalsSegment(t, dir, "vitals-seg-000001.jsonl", []string{valid})
	for num := 2; num <= 5; num++ {
		writeDiagVitalsSegment(t, dir, fmt.Sprintf("vitals-seg-%06d.jsonl", num), nil)
	}
	got, err := readDiagVitalsTestDir(t, dir)
	if err != nil {
		t.Fatalf("readDiagVitalsSegments: %v", err)
	}
	// Files opened is capped including empty ones: the newest four
	// candidates are the empty segments, so the older valid segment
	// is never opened to fill the gap.
	if len(got) != 0 {
		t.Fatalf("entries = %+v, want none past the opened-files cap", got)
	}
}

func TestReadDiagVitalsSegmentsScansDirectoryInChunks(t *testing.T) {
	prev := diagVitalsDirScanChunkSize
	diagVitalsDirScanChunkSize = 1
	t.Cleanup(func() { diagVitalsDirScanChunkSize = prev })
	dir := t.TempDir()
	for num := 1; num <= 5; num++ {
		entry := diagVitalsTestEntry(diagVitalsTestBase+int64(num)*3600, 1, 1, 1, 1, 1, 1, 0, 0, 0, 1, 1, 1, 1, 1, 1)
		writeDiagVitalsSegment(t, dir, fmt.Sprintf("vitals-seg-%06d.jsonl", num), []string{entry})
	}
	got, err := readDiagVitalsTestDir(t, dir)
	if err != nil {
		t.Fatalf("readDiagVitalsSegments: %v", err)
	}
	want := []int64{5, 4, 3, 2}
	if len(got) != len(want) {
		t.Fatalf("entries = %+v, want segments %v across chunks", got, want)
	}
	for i, num := range want {
		if got[i].Unix != diagVitalsTestBase+num*3600 {
			t.Fatalf("entry %d unix = %d, want segment %d", i, got[i].Unix, num)
		}
	}
}

func TestReadDiagVitalsSegmentsCapsDirEntriesScanned(t *testing.T) {
	prev := diagVitalsMaxScannedDirEntries
	diagVitalsMaxScannedDirEntries = 3
	t.Cleanup(func() { diagVitalsMaxScannedDirEntries = prev })
	dir := t.TempDir()
	for num := 1; num <= 6; num++ {
		entry := diagVitalsTestEntry(diagVitalsTestBase+int64(num)*3600, 1, 1, 1, 1, 1, 1, 0, 0, 0, 1, 1, 1, 1, 1, 1)
		writeDiagVitalsSegment(t, dir, fmt.Sprintf("vitals-seg-%06d.jsonl", num), []string{entry})
	}
	got, err := readDiagVitalsTestDir(t, dir)
	if err != nil {
		t.Fatalf("readDiagVitalsSegments: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("entries = %+v, want only the 3 scanned segments", got)
	}
}

func TestReadDiagVitalsSegmentsCapsFilesOpened(t *testing.T) {
	prev := diagVitalsMaxSegmentsToOpen
	diagVitalsMaxSegmentsToOpen = 2
	t.Cleanup(func() { diagVitalsMaxSegmentsToOpen = prev })
	dir := t.TempDir()
	for num := 1; num <= 4; num++ {
		entry := diagVitalsTestEntry(diagVitalsTestBase+int64(num)*3600, 1, 1, 1, 1, 1, 1, 0, 0, 0, 1, 1, 1, 1, 1, 1)
		writeDiagVitalsSegment(t, dir, fmt.Sprintf("vitals-seg-%06d.jsonl", num), []string{entry})
	}
	got, err := readDiagVitalsTestDir(t, dir)
	if err != nil {
		t.Fatalf("readDiagVitalsSegments: %v", err)
	}
	want := []int64{4, 3}
	if len(got) != len(want) {
		t.Fatalf("entries = %+v, want only segments %v opened", got, want)
	}
	for i, num := range want {
		if got[i].Unix != diagVitalsTestBase+num*3600 {
			t.Fatalf("entry %d unix = %d, want segment %d", i, got[i].Unix, num)
		}
	}
}

func TestDiagVitalsHistoryTextOversizeSocketFallsBackToSegments(t *testing.T) {
	prev := diagVitalsMaxSocketBytes
	diagVitalsMaxSocketBytes = 64
	t.Cleanup(func() { diagVitalsMaxSocketBytes = prev })
	bundle := makeDiagBundleDir(t)
	var cmds []string
	dir := fakeDiagVitalsProvider(t, bundle, strings.Join(diagVitalsTestEntries(), ","), &cmds)
	writeDiagVitalsSegment(t, dir, "vitals-seg-000001.jsonl", diagVitalsTestEntries())
	text, ok := diagVitalsHistoryText(Provider{StateDir: dir}, filepath.Join(dir, "provider.sock"), true)
	if !ok {
		t.Fatal("oversize socket reply did not fall back to the segment files")
	}
	if !strings.Contains(text, "segment files") {
		t.Errorf("fallback text lacks the segment source:\n%s", text)
	}
	assertDiagVitalsSection(t, "fallback text", text)
}

func TestDiagVitalsHistoryTextUnavailable(t *testing.T) {
	if text, ok := diagVitalsHistoryText(Provider{StateDir: t.TempDir()}, "", false); ok || text != "" {
		t.Errorf("no segments anywhere summarised as %q, ok=%v", text, ok)
	}
}
