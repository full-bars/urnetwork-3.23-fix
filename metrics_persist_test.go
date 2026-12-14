package connect

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// saveCounters snapshots the cumulative counters this package persists and
// restores them when the test ends, so one test's traffic never leaks into
// another's assertions. The atomics are Stored, never assigned: copying an
// atomic value trips the copylocks vet check and races concurrent readers.
func saveCounters(t *testing.T) {
	t.Helper()
	type modeSnap struct{ tx, rx, btx, brx uint64 }
	saveMode := func(s *transportModeStats) modeSnap {
		return modeSnap{s.framesTx.Load(), s.framesRx.Load(), s.bytesTx.Load(), s.bytesRx.Load()}
	}
	restoreMode := func(s *transportModeStats, m modeSnap) {
		s.framesTx.Store(m.tx)
		s.framesRx.Store(m.rx)
		s.bytesTx.Store(m.btx)
		s.bytesRx.Store(m.brx)
	}
	type h3Snap struct {
		modeSnap
		attempts, connects, failures, drops uint64
	}
	saveH3 := func(c *h3FamilyCounters) h3Snap {
		return h3Snap{
			modeSnap: saveMode(&c.transportModeStats),
			attempts: c.attempts.Load(),
			connects: c.connects.Load(),
			failures: c.connectFailures.Load(),
			drops:    c.drops.Load(),
		}
	}
	restoreH3 := func(c *h3FamilyCounters, s h3Snap) {
		restoreMode(&c.transportModeStats, s.modeSnap)
		c.attempts.Store(s.attempts)
		c.connects.Store(s.connects)
		c.connectFailures.Store(s.failures)
		c.drops.Store(s.drops)
	}

	h1ws := saveMode(&h1ModeStats.webSocket)
	h1plus := saveMode(&h1ModeStats.h1Plus)
	h1d := saveMode(&h1DirectStats)
	h3 := saveH3(&h3Counters)
	h3dns := saveH3(&h3DnsCounters)
	h3pump := saveH3(&h3DnsPumpCounters)
	dg := snapshotDatagramCounters()

	globalProm.initErrors()
	errs := map[string]int64{}
	for cat, c := range globalProm.errorsTotal {
		errs[string(cat)] = c.Load()
	}
	contractsIn, contractsOut := globalProm.contractsIn.Load(), globalProm.contractsOut.Load()
	doh := dohFailureTotal.Load()
	dohInterval := dohFailureCount.Load()

	// The fixture is a clean slate, not just a restore point: these counters
	// are process globals, and tests that ran earlier in the package (the
	// error tracking tests leave every category at 5) otherwise inflate the
	// absolute values the persistence tests assert.
	zeroCounters(t)

	t.Cleanup(func() {
		restoreMode(&h1ModeStats.webSocket, h1ws)
		restoreMode(&h1ModeStats.h1Plus, h1plus)
		restoreMode(&h1DirectStats, h1d)
		restoreH3(&h3Counters, h3)
		restoreH3(&h3DnsCounters, h3dns)
		restoreH3(&h3DnsPumpCounters, h3pump)
		zeroDatagramCounters()
		seedDatagramCounters(dg)
		for cat, c := range globalProm.errorsTotal {
			c.Store(errs[string(cat)])
		}
		globalProm.contractsIn.Store(contractsIn)
		globalProm.contractsOut.Store(contractsOut)
		dohFailureTotal.Store(doh)
		dohFailureCount.Store(dohInterval)
	})
}

// zeroCounters clears every persisted counter so a simulated restart starts
// from zero, exactly as a fresh process does.
func zeroCounters(t *testing.T) {
	t.Helper()
	for _, s := range []*transportModeStats{&h1ModeStats.webSocket, &h1ModeStats.h1Plus, &h1DirectStats} {
		s.framesTx.Store(0)
		s.framesRx.Store(0)
		s.bytesTx.Store(0)
		s.bytesRx.Store(0)
	}
	for _, c := range []*h3FamilyCounters{&h3Counters, &h3DnsCounters, &h3DnsPumpCounters} {
		c.framesTx.Store(0)
		c.framesRx.Store(0)
		c.bytesTx.Store(0)
		c.bytesRx.Store(0)
		c.attempts.Store(0)
		c.connects.Store(0)
		c.connectFailures.Store(0)
		c.drops.Store(0)
	}
	zeroDatagramCounters()
	globalProm.initErrors()
	for _, c := range globalProm.errorsTotal {
		c.Store(0)
	}
	globalProm.contractsIn.Store(0)
	globalProm.contractsOut.Store(0)
	dohFailureTotal.Store(0)
	dohFailureCount.Store(0)
}

func zeroDatagramCounters() {
	h3DatagramOffered.Store(0)
	h3DatagramAccepted.Store(0)
	h3DatagramDrops.Store(0)
	h3DatagramBlackholes.Store(0)
	h3DatagramStats.receivedMessageCount.Store(0)
	h3DatagramStats.receivedMessageByteCount.Store(0)
	h3DatagramStats.malformedFragmentCount.Store(0)
	h3DatagramStats.duplicateFragmentCount.Store(0)
	h3DatagramStats.checksumFailureCount.Store(0)
	h3DatagramStats.sentMessageCount.Store(0)
	h3DatagramStats.sentMessageByteCount.Store(0)
	h3DatagramStats.streamSentMessageCount.Store(0)
	h3DatagramStats.sendErrorCount.Store(0)
}

// resetMetricsPersist clears the in-memory half of the store so a test can run
// RestoreMetricsCounters more than once in one process, the way separate
// provider processes would.
func resetMetricsPersist(t *testing.T) {
	t.Helper()
	StopMetricsCounters()
	metricsPersistMu.Lock()
	metricsPersistPath = ""
	metricsRestored = false
	metricsProxyBase = map[string]metricsProxyCounters{}
	metricsProxyPending = map[string]metricsProxyCounters{}
	metricsProxyGeneration = map[string]uint64{}
	metricsProxyInFlight = nil
	metricsCountersApplied = metricsCounterTotals{}
	metricsExtrasApplied = map[string]map[string]uint64{}
	metricsPersistMu.Unlock()
	persistentSourcesMu.Lock()
	persistentSources = map[string]PersistentCounterSource{}
	pendingSourceTotals = map[string]map[string]uint64{}
	pendingSourceAdds = map[string]map[string]uint64{}
	sourceInitializing = map[string]struct{}{}
	persistentSourcesMu.Unlock()
}

func testStorePath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "metrics_counters.json")
}

// registerTestProxyWithTraffic registers a proxy and returns its bandwidth
// record, unregistering it when the test ends. The unregister also folds the
// final totals into the store, which is what a real churn does.
func registerTestProxyWithTraffic(t *testing.T, index int, key string, rx, billableTx uint64) *ProxyBandwidth {
	t.Helper()
	RegisterProxy(index, key, key)
	bw := RegisterProxyBandwidth(index)
	bw.TotalRx.Add(rx)
	bw.BillableTx.Add(billableTx)
	t.Cleanup(func() { UnregisterProxy(index) })
	return bw
}

func TestMetricsCountersSurviveRestart(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore on a missing file: %v", err)
	}

	IncrError(ErrorTransport)
	IncrError(ErrorTransport)
	IncrError(ErrorProxy)
	IncrContractAcquired()
	IncrContractAcquired()
	IncrContractDenied()
	h1ModeStats.webSocket.framesTx.Add(3)
	h1ModeStats.webSocket.bytesTx.Add(300)
	h3Counters.attempts.Add(2)
	h3Counters.connects.Add(1)
	h3DatagramOffered.Add(4)
	h3DatagramStats.sentMessageCount.Add(9)
	h3DatagramStats.sentMessageByteCount.Add(900)
	dohFailureTotal.Add(2)

	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	before, _ := metricsCountersSnapshot()

	// Simulated restart: every atomic is gone, so only the file can carry the
	// totals forward.
	zeroCounters(t)
	resetMetricsPersist(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	after, _ := metricsCountersSnapshot()

	if after.H1.FramesTx != before.H1.FramesTx || after.H1.FramesTx != 3 {
		t.Errorf("h1 frames tx = %d, want 3", after.H1.FramesTx)
	}
	if after.H1.BytesTx != 300 {
		t.Errorf("h1 bytes tx = %d, want 300", after.H1.BytesTx)
	}
	if after.H1WebSocket.FramesTx != 3 || after.H1WebSocket.BytesTx != 300 {
		t.Errorf("h1 websocket = %+v, want frames 3 bytes 300", after.H1WebSocket)
	}
	if after.H1Plus != (modeCounters{}) {
		t.Errorf("h1+ = %+v, want zero", after.H1Plus)
	}
	if after.H3.Attempts != 2 || after.H3.Connects != 1 {
		t.Errorf("h3 attempts/connects = %d/%d, want 2/1", after.H3.Attempts, after.H3.Connects)
	}
	if after.H3Datagram.Offered != 4 || after.H3Datagram.TxMessages != 9 || after.H3Datagram.TxBytes != 900 {
		t.Errorf("h3 datagram = %+v", after.H3Datagram)
	}
	if after.ContractsAcquired != 2 || after.ContractsDenied != 1 {
		t.Errorf("contracts = %d/%d, want 2/1", after.ContractsAcquired, after.ContractsDenied)
	}
	if after.DohFailures != 2 {
		t.Errorf("doh failures = %d, want 2", after.DohFailures)
	}
	if after.Errors[string(ErrorTransport)] != 2 || after.Errors[string(ErrorProxy)] != 1 {
		t.Errorf("errors = %v", after.Errors)
	}
}

// TestMetricsCountersRestoreLegacyH1AsWebSocket covers a store written before
// the carrier split: it carries the H1 total and no halves. The total is
// restored into the websocket bucket, so the reported H1 total is still the sum
// of the two kinds instead of stepping backwards or inventing an H1+ share.
func TestMetricsCountersRestoreLegacyH1AsWebSocket(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	file := metricsCountersFile{
		Version: metricsCountersVersion,
		SavedAt: time.Now().UTC(),
		Counters: metricsCounterTotals{
			H1: modeCounters{FramesTx: 7, FramesRx: 3, BytesTx: 700, BytesRx: 300},
		},
	}
	blob, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	got := TransportModeStats()
	if got.H1WebSocketFramesTx != 7 || got.H1WebSocketBytesTx != 700 ||
		got.H1WebSocketFramesRx != 3 || got.H1WebSocketBytesRx != 300 {
		t.Fatalf("legacy total must land in the websocket bucket: %+v", got)
	}
	if got.H1PlusFramesTx != 0 || got.H1PlusBytesTx != 0 {
		t.Fatalf("h1+ must stay zero: %+v", got)
	}
	if got.H1FramesTx != got.H1WebSocketFramesTx+got.H1PlusFramesTx ||
		got.H1BytesRx != got.H1WebSocketBytesRx+got.H1PlusBytesRx {
		t.Fatalf("h1 total is not the sum of the kinds: %+v", got)
	}
}

// TestMetricsCountersRestoreH1CarrierSplit covers a store written by this build:
// both halves come back, and the H1 total is their sum.
func TestMetricsCountersRestoreH1CarrierSplit(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	file := metricsCountersFile{
		Version: metricsCountersVersion,
		SavedAt: time.Now().UTC(),
		Counters: metricsCounterTotals{
			H1:          modeCounters{FramesTx: 5, BytesTx: 500},
			H1WebSocket: modeCounters{FramesTx: 2, BytesTx: 200},
			H1Plus:      modeCounters{FramesTx: 3, BytesTx: 300},
		},
	}
	blob, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	got := TransportModeStats()
	if got.H1WebSocketFramesTx != 2 || got.H1WebSocketBytesTx != 200 {
		t.Fatalf("h1 websocket = %+v", got)
	}
	if got.H1PlusFramesTx != 3 || got.H1PlusBytesTx != 300 {
		t.Fatalf("h1+ = %+v", got)
	}
	if got.H1FramesTx != 5 || got.H1BytesTx != 500 {
		t.Fatalf("h1 total = %+v", got)
	}
}

// TestMetricsCountersNoNegativeStep is the acceptance property: a value read
// after a restart is never below the value read before it.
func TestMetricsCountersNoNegativeStep(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	IncrError(ErrorIP)
	h1DirectStats.framesRx.Add(17)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	before := scrapeValue(t, "urnet_errors_total{category=\"ip\"}")
	beforeFrames := scrapeValue(t, "urnet_transport_direct_h1_frames_total{dir=\"rx\"}")

	zeroCounters(t)
	resetMetricsPersist(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if got := scrapeValue(t, "urnet_errors_total{category=\"ip\"}"); got < before {
		t.Errorf("errors_total fell across restart: %v -> %v", before, got)
	}
	if got := scrapeValue(t, "urnet_transport_direct_h1_frames_total{dir=\"rx\"}"); got < beforeFrames {
		t.Errorf("direct h1 frames fell across restart: %v -> %v", beforeFrames, got)
	}
}

// scrapeValue returns the numeric sample for one exact series line in the
// /metrics exposition.
func scrapeValue(t *testing.T, series string) float64 {
	t.Helper()
	_, body := scrape(t, "gzip")
	for _, line := range strings.Split(body, "\n") {
		rest, ok := strings.CutPrefix(line, series+" ")
		if !ok {
			continue
		}
		var v float64
		if _, err := fmt.Sscanf(rest, "%g", &v); err != nil {
			t.Fatalf("parse %q: %v", line, err)
		}
		return v
	}
	t.Fatalf("series %q not found in exposition", series)
	return 0
}

func TestMetricsCountersRestoreRejectsBadFiles(t *testing.T) {
	saveCounters(t)

	cases := []struct {
		name string
		body string
	}{
		{"garbage", "{not json"},
		{"no version", `{"counters":{"contracts_acquired":5}}`},
		{"future version", `{"version":99,"counters":{"contracts_acquired":5}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			zeroCounters(t)
			resetMetricsPersist(t)
			path := testStorePath(t)
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := RestoreMetricsCounters(path); err != nil {
				t.Fatalf("restore must not fail on a bad file: %v", err)
			}
			if got := globalProm.contractsIn.Load(); got != 0 {
				t.Errorf("contracts = %d, want 0 (bad file must be ignored)", got)
			}
		})
	}
}

func TestMetricsCountersAtomicWriteKeepsPreviousFile(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	IncrContractAcquired()
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// A writer killed mid-write leaves a temp file behind and never touches
	// the live file, so the previous good snapshot must still parse and load.
	dir := filepath.Dir(path)
	stray := filepath.Join(dir, ".metrics-counters-dead.tmp")
	if err := os.WriteFile(stray, []byte("{partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	zeroCounters(t)
	resetMetricsPersist(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore with a stray temp file: %v", err)
	}
	if got := globalProm.contractsIn.Load(); got != 1 {
		t.Fatalf("contracts = %d, want 1 from the intact file", got)
	}
	if err := os.Remove(stray); err != nil {
		t.Fatal(err)
	}

	// A completed flush leaves no temp file behind.
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("second flush: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".metrics-counters-") {
			t.Errorf("flush left a temp file behind: %s", entry.Name())
		}
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file metricsCountersFile
	if err := json.Unmarshal(after, &file); err != nil {
		t.Fatalf("rewritten store does not parse: %v", err)
	}
	if file.PID != os.Getpid() {
		t.Errorf("store pid = %d, want %d", file.PID, os.Getpid())
	}
	if len(good) == 0 {
		t.Fatal("first store was empty")
	}
}

// TestMetricsCountersFlushMergesHigherOnDiskValue covers the concurrent-writer
// guard: a process that loaded an older snapshot can never lower a series that
// another process already advanced.
func TestMetricsCountersFlushMergesHigherOnDiskValue(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)

	higher := metricsCountersFile{
		Version: metricsCountersVersion,
		SavedAt: time.Now().UTC(),
		Counters: metricsCounterTotals{
			ContractsAcquired: 500,
			H1:                modeCounters{FramesTx: 1000},
			Errors:            map[string]uint64{"transport": 7},
		},
		Proxies: map[string]metricsProxyCounters{
			"10.9.9.9:1080": {TotalRx: 9000, LastSeen: time.Now().Unix()},
		},
		Extras: map[string]map[string]uint64{"provider": {"control_commands.get": 12}},
	}
	blob, err := json.Marshal(higher)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	// This process only knows a lower value; the flush must keep the higher one.
	IncrContractAcquired()
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if file.Counters.ContractsAcquired < 501 {
		t.Errorf("contracts = %d, want >= 501", file.Counters.ContractsAcquired)
	}
	if file.Counters.H1.FramesTx < 1000 {
		t.Errorf("h1 frames = %d, want >= 1000", file.Counters.H1.FramesTx)
	}
	if file.Counters.Errors["transport"] < 7 {
		t.Errorf("transport errors = %d, want >= 7", file.Counters.Errors["transport"])
	}
	if got := file.Proxies["10.9.9.9:1080"].TotalRx; got < 9000 {
		t.Errorf("proxy rx = %d, want >= 9000", got)
	}
	if got := file.Extras["provider"]["control_commands.get"]; got < 12 {
		t.Errorf("extras counter = %d, want >= 12", got)
	}
}

func TestMetricsCountersProxyTotalsSurviveChurn(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	key := "10.42.42.42:1080"

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	bw := registerTestProxyWithTraffic(t, 910042, key, 1000, 40)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	// Traffic after the last flush must survive the proxy leaving the pool.
	bw.TotalRx.Add(500)
	bw.BillableTx.Add(10)
	UnregisterProxy(910042)
	// The fold at unregister only reaches disk on the next flush; do it here so
	// the simulated restart sees everything the process knew.
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush after unregister: %v", err)
	}

	zeroCounters(t)
	resetMetricsPersist(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	RegisterProxy(910043, key, key)
	reborn := RegisterProxyBandwidth(910043)
	t.Cleanup(func() { UnregisterProxy(910043) })

	if got := reborn.TotalRx.Load(); got != 1500 {
		t.Errorf("restored total rx = %d, want 1500 (1000 flushed + 500 folded at unregister)", got)
	}
	if got := reborn.BillableTx.Load(); got != 50 {
		t.Errorf("restored billable tx = %d, want 50", got)
	}

	cells := ProxyCells(time.Unix(1000, 0))
	var cell *ProxyCellRaw
	for i := range cells {
		if cells[i].Index == 910043 {
			cell = &cells[i]
			break
		}
	}
	if cell == nil || !cell.HasBandwidth || cell.TotalRx != 1500 || cell.BillableTx != 50 {
		t.Fatalf("restored cell: %+v", cell)
	}
	reborn.TotalRx.Add(25)
	for _, current := range ProxyCells(time.Unix(1001, 0)) {
		if current.Index == 910043 && current.TotalRx != 1525 {
			t.Fatalf("continued total = %d, want 1525", current.TotalRx)
		}
	}

	// The /metrics exposition must carry the continued per-proxy series.
	_, body := scrape(t, "gzip")
	if !strings.Contains(body, `urnet_proxy_bytes_total{proxy="proxy[910043] (10.42.42.42:1080)",direction="in"} 1525`) {
		t.Errorf("per-proxy series not continued in exposition:\n%s", grepSeries(body, "urnet_proxy_bytes_total"))
	}
}

func TestMetricsCountersProxySeededAfterLateKey(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	key := "10.55.55.55:1080"

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	registerTestProxyWithTraffic(t, 910055, key, 700, 0)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	zeroCounters(t)
	resetMetricsPersist(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	// The bandwidth record exists before the identity is known, which is the
	// order RegisterProxyBandwidth/RegisterProxy can arrive in for the direct
	// identity. Seeding must still happen once the key is registered.
	bw := RegisterProxyBandwidth(910056)
	t.Cleanup(func() { UnregisterProxy(910056) })
	if got := bw.TotalRx.Load(); got != 0 {
		t.Fatalf("seeded before the key was known: rx = %d, want 0", got)
	}
	RegisterProxy(910056, key, key)
	if got := bw.TotalRx.Load(); got != 700 {
		t.Errorf("rx = %d after the key was registered, want 700", got)
	}
}

// TestUnregisterAfterEmptyFlushDoesNotPanic covers the base map going empty:
// a flush with no proxies prunes the base to nil, and the next unregister folds
// into it. CI caught this as "assignment to entry in nil map".
func TestUnregisterAfterEmptyFlushDoesNotPanic(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	key := "10.88.88.88:1080"

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	// No proxies registered: this flush leaves the in-memory base empty.
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("empty flush: %v", err)
	}

	RegisterProxy(910088, key, key)
	RegisterProxyBandwidth(910088).TotalRx.Add(5)
	UnregisterProxy(910088) // must not panic on a nil base map

	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush after unregister: %v", err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got := file.Proxies[key].TotalRx; got != 5 {
		t.Errorf("folded total rx = %d, want 5", got)
	}
}

func TestMetricsCountersProxyPruneAndCap(t *testing.T) {
	now := time.Now()
	old := now.Add(-metricsProxyRetention - time.Hour).Unix()
	live := map[string]metricsProxyCounters{"live": {TotalRx: 1, LastSeen: now.Unix()}}
	all := map[string]metricsProxyCounters{
		"live":  {TotalRx: 1, LastSeen: now.Unix()},
		"stale": {TotalRx: 2, LastSeen: old},
		"fresh": {TotalRx: 3, LastSeen: now.Unix()},
	}
	kept := pruneProxyCounters(all, live, now)
	if _, ok := kept["stale"]; ok {
		t.Error("entry older than the retention window was kept")
	}
	if len(kept) != 2 {
		t.Errorf("kept %d entries, want 2", len(kept))
	}

	// The cap drops dead entries first, oldest last-seen first, and never
	// drops a live one.
	big := map[string]metricsProxyCounters{}
	for i := 0; i < metricsProxyMaxEntries+10; i++ {
		big["dead-"+strconv.Itoa(i)] = metricsProxyCounters{
			LastSeen: now.Add(-time.Duration(i) * time.Second).Unix(),
		}
	}
	big["live"] = metricsProxyCounters{LastSeen: now.Unix()}
	capped := pruneProxyCounters(big, live, now)
	if len(capped) != metricsProxyMaxEntries {
		t.Errorf("capped map has %d entries, want %d", len(capped), metricsProxyMaxEntries)
	}
	if _, ok := capped["live"]; !ok {
		t.Error("the live entry was dropped by the cap")
	}

	// A live set larger than the cap keeps every live proxy: the cap bounds
	// churn, it never deletes what the node is serving.
	wideLive := map[string]metricsProxyCounters{}
	wideAll := map[string]metricsProxyCounters{}
	for i := 0; i < metricsProxyMaxEntries+5; i++ {
		key := "live-" + strconv.Itoa(i)
		wideLive[key] = metricsProxyCounters{LastSeen: now.Unix()}
		wideAll[key] = metricsProxyCounters{LastSeen: now.Unix()}
	}
	wide := pruneProxyCounters(wideAll, wideLive, now)
	if len(wide) != len(wideLive) {
		t.Errorf("pruned a live set of %d down to %d", len(wideLive), len(wide))
	}
}

func TestMetricsCountersPersistentSourceRoundTrip(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)

	calls := map[string]uint64{}
	RegisterPersistentCounterSource(PersistentCounterSource{
		Name:     "test",
		Snapshot: func() map[string]uint64 { return map[string]uint64{"thing": 4} },
		Restore:  func(vals map[string]uint64) { calls["restored"] = vals["thing"] },
	})
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got := file.Extras["test"]["thing"]; got != 4 {
		t.Fatalf("stored extras = %d, want 4", got)
	}

	// A fresh process: the source is registered before the restore runs.
	resetMetricsPersist(t)
	RegisterPersistentCounterSource(PersistentCounterSource{
		Name:     "test",
		Snapshot: func() map[string]uint64 { return map[string]uint64{"thing": 4} },
		Restore:  func(vals map[string]uint64) { calls["restored"] = vals["thing"] },
	})
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("second restore: %v", err)
	}
	if calls["restored"] != 4 {
		t.Errorf("source restore got %d, want 4", calls["restored"])
	}
}

// TestMetricsCountersPendingSourceRestore covers a source that registers AFTER
// the store was restored (the provider registers early, but the contract is
// order-independent).
func TestMetricsCountersPendingSourceRestore(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)

	file := metricsCountersFile{
		Version: metricsCountersVersion,
		SavedAt: time.Now().UTC(),
		Extras:  map[string]map[string]uint64{"late": {"x": 3}},
	}
	blob, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	var got uint64
	RegisterPersistentCounterSource(PersistentCounterSource{
		Name:     "late",
		Snapshot: func() map[string]uint64 { return map[string]uint64{"x": got} },
		Restore:  func(vals map[string]uint64) { got = vals["x"] },
	})
	if got != 3 {
		t.Errorf("late source got %d, want 3", got)
	}
}

func TestMetricsCountersSourceWithoutRestore(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(strconv.FormatBool(late), func(t *testing.T) {
			saveCounters(t)
			resetMetricsPersist(t)
			path := testStorePath(t)
			blob, err := json.Marshal(metricsCountersFile{Version: metricsCountersVersion, Extras: map[string]map[string]uint64{"source": {"x": 10}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, blob, 0o600); err != nil {
				t.Fatal(err)
			}
			var value uint64
			register := func() {
				RegisterPersistentCounterSource(PersistentCounterSource{
					Name: "source", Snapshot: func() map[string]uint64 { return map[string]uint64{"x": value} },
					Add: func(v map[string]uint64) { value += v["x"] },
				})
			}
			if !late {
				register()
			}
			if err := RestoreMetricsCounters(path); err != nil {
				t.Fatal(err)
			}
			if late {
				register()
			}
			value += 3
			if err := FlushMetricsCounters(); err != nil {
				t.Fatal(err)
			}
			file, err := readMetricsCountersFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := file.Extras["source"]["x"]; got != 13 {
				t.Fatalf("stored = %d, want 13", got)
			}
		})
	}
}

func TestMetricsCountersLateSourceWithoutCallbacksKeepsLocalCounts(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	write := func(value uint64) {
		t.Helper()
		blob, err := json.Marshal(metricsCountersFile{Version: metricsCountersVersion, Extras: map[string]map[string]uint64{"source": {"x": value}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, blob, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(4)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	write(9)
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	value := uint64(3)
	RegisterPersistentCounterSource(PersistentCounterSource{Name: "source", Snapshot: func() map[string]uint64 { return map[string]uint64{"x": value} }})
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Extras["source"]["x"]; got != 12 {
		t.Fatalf("stored = %d, want 12", got)
	}
}

func TestMetricsCountersLateSourceRegisteredDuringFlushKeepsLocalCounts(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	write := func(value uint64) {
		t.Helper()
		blob, err := json.Marshal(metricsCountersFile{Version: metricsCountersVersion, Extras: map[string]map[string]uint64{"source": {"x": value}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, blob, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(4)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	write(9)
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	value := uint64(3)
	registered := false
	// The flush has already copied the applied baselines when it snapshots
	// the sources, so registering here lands in the middle of the flush.
	RegisterPersistentCounterSource(PersistentCounterSource{Name: "trigger", Snapshot: func() map[string]uint64 {
		if !registered {
			registered = true
			RegisterPersistentCounterSource(PersistentCounterSource{Name: "source", Snapshot: func() map[string]uint64 { return map[string]uint64{"x": value} }})
		}
		return map[string]uint64{}
	}})
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Extras["source"]["x"]; got != 12 {
		t.Fatalf("stored = %d, want 12", got)
	}
}

func TestMetricsCountersSourceRegisteredBeforeSnapshotUsesItsOwnBaseline(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	write := func(value uint64) {
		t.Helper()
		blob, err := json.Marshal(metricsCountersFile{Version: metricsCountersVersion, Extras: map[string]map[string]uint64{"source": {"x": value}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, blob, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(4)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	write(9)
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	value := uint64(3)
	// The registration lands after the flush copied its baselines and before
	// it snapshots the sources, so the snapshot includes the new source.
	metricsFlushAfterBaselineHook = func() {
		metricsFlushAfterBaselineHook = nil
		RegisterPersistentCounterSource(PersistentCounterSource{Name: "source", Snapshot: func() map[string]uint64 { return map[string]uint64{"x": value} }})
	}
	t.Cleanup(func() { metricsFlushAfterBaselineHook = nil })
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := file.Extras["source"]["x"]; got != 12 {
		t.Fatalf("stored = %d, want 12", got)
	}
}

func TestProcessStartTimeGaugeExported(t *testing.T) {
	_, body := scrape(t, "")
	want := globalProm.startTime.Unix()
	if !strings.Contains(body, "urnet_process_start_time_seconds ") {
		t.Fatal("urnet_process_start_time_seconds missing from exposition")
	}
	if got := scrapeValue(t, "urnet_process_start_time_seconds"); int64(got) != want {
		t.Errorf("process start = %d, want %d", int64(got), want)
	}
	if !strings.Contains(body, "# TYPE urnet_process_start_time_seconds gauge") {
		t.Error("process start time must be a gauge")
	}
}

func TestDohFailureTotalIsCumulative(t *testing.T) {
	saveCounters(t)
	zeroCounters(t)
	dohFailureCount.Add(3)
	dohFailureTotal.Add(3)
	if got := GetDohFailureTotal(); got != 3 {
		t.Fatalf("first total read = %d, want 3", got)
	}
	if got := GetDohFailureTotal(); got != 3 {
		t.Fatalf("second total read = %d, want 3 (a counter must not reset on read)", got)
	}
	// The interval counter the health heartbeat consumes keeps its delta
	// contract: first read takes the 3, the next read is 0.
	if got := GetDohFailureCount(); got != 3 {
		t.Fatalf("interval read = %d, want 3", got)
	}
	if got := GetDohFailureCount(); got != 0 {
		t.Fatalf("interval read after drain = %d, want 0", got)
	}
	if got := GetDohFailureTotal(); got != 3 {
		t.Fatalf("cumulative read after an interval drain = %d, want 3", got)
	}
}

// TestMetricsCountersFlushRefusesNewerSchema: a store written by a newer build
// must never be overwritten in this build's schema, or its unknown fields are
// lost on a downgrade.
func TestMetricsCountersFlushRefusesNewerSchema(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)

	newer := []byte(`{"version":99,"future_field":{"x":1},"counters":{"contracts_acquired":{"total":7}},"saved_at":"2026-10-20T00:00:00Z"}`)
	if err := os.WriteFile(path, newer, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore must not fail on a newer store: %v", err)
	}
	IncrContractAcquired()
	err := FlushMetricsCounters()
	if !errors.Is(err, errMetricsCountersNewer) {
		t.Fatalf("flush error = %v, want errMetricsCountersNewer", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(newer) {
		t.Errorf("the newer store was modified:\n%s", after)
	}
}

// TestAddInt64CounterSaturates: a stored total near MaxInt64 must clamp, not
// wrap the counter negative (which the scrape would read as zero).
func TestAddInt64CounterSaturates(t *testing.T) {
	var c atomic.Int64
	c.Store(math.MaxInt64 - 5)
	addInt64Counter(&c, 10)
	if got := c.Load(); got != math.MaxInt64 {
		t.Fatalf("saturated value = %d, want %d", got, int64(math.MaxInt64))
	}
	var d atomic.Int64
	d.Store(3)
	addInt64Counter(&d, math.MaxInt64)
	if got := d.Load(); got != math.MaxInt64 {
		t.Fatalf("saturated value = %d, want %d", got, int64(math.MaxInt64))
	}
}

// TestCatchUpMetricsCounters covers a promoted HotSwap child: its own counters
// sit below what the parent wrote after the child restored, and catch-up raises
// it to the stored totals without lowering anything.
func TestCatchUpMetricsCounters(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	key := "10.66.66.66:1080"

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	// This process has counted a little; the store has counted more.
	IncrContractAcquired()
	h1ModeStats.webSocket.framesTx.Add(4)
	file := metricsCountersFile{
		Version: metricsCountersVersion,
		SavedAt: time.Now().UTC(),
		Counters: metricsCounterTotals{
			ContractsAcquired: 50,
			H1:                modeCounters{FramesTx: 900, BytesTx: 9000},
		},
		Proxies: map[string]metricsProxyCounters{
			key:                {TotalRx: 1234, BillableTx: 12, LastSeen: time.Now().Unix()},
			"10.77.77.77:1080": {TotalRx: 500, LastSeen: time.Now().Unix()},
		},
		Extras: map[string]map[string]uint64{"raise_test": {"thing": 9}},
	}
	blob, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}

	bw := registerTestProxyWithTraffic(t, 910066, key, 10, 1)
	var raised map[string]uint64
	RegisterPersistentCounterSource(PersistentCounterSource{
		Name:     "raise_test",
		Snapshot: func() map[string]uint64 { return map[string]uint64{"thing": 1} },
		Raise:    func(vals map[string]uint64) { raised = vals },
	})
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatalf("catch up: %v", err)
	}
	// Catch-up adds the store's part to this process's own counts: the one
	// contract and four frames counted here, plus the stored 50 and 900. A
	// raise to the stored value would drop the local counts.
	if got := globalProm.contractsIn.Load(); got != 51 {
		t.Errorf("contracts = %d, want 51 (1 local plus 50 stored)", got)
	}
	if got := h1ModeStats.webSocket.framesTx.Load(); got != 904 {
		t.Errorf("h1 frames = %d, want 904 (4 local plus 900 stored)", got)
	}
	if got := h1ModeStats.webSocket.bytesTx.Load(); got != 9000 {
		t.Errorf("h1 bytes = %d, want 9000", got)
	}
	if got := bw.TotalRx.Load(); got != 1244 {
		t.Errorf("proxy rx = %d, want 1244 (10 local plus 1234 stored)", got)
	}
	if got := bw.BillableTx.Load(); got != 13 {
		t.Errorf("proxy billable tx = %d, want 13 (1 local plus 12 stored)", got)
	}
	// The source has only Raise, so it is given the absolute target it would
	// reach: its own 1 plus the stored 9.
	if raised["thing"] != 10 {
		t.Errorf("source raise got %v, want thing=10", raised)
	}
	// A stored identity that has not registered yet must still reach the base:
	// the proxy seeds from it when the staggered launch gets there.
	RegisterProxy(910077, "10.77.77.77:1080", "10.77.77.77:1080")
	late := RegisterProxyBandwidth(910077)
	t.Cleanup(func() { UnregisterProxy(910077) })
	if got := late.TotalRx.Load(); got != 500 {
		t.Errorf("late-registered proxy rx = %d, want 500 from the store", got)
	}

	// Catch-up never lowers, and a second call with the same store adds
	// nothing: the baseline already covers the stored totals.
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatalf("second catch up: %v", err)
	}
	if got := bw.TotalRx.Load(); got != 1244 {
		t.Errorf("proxy rx after a second catch-up = %d, want 1244", got)
	}
}

func grepSeries(body, prefix string) string {
	var out []string
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, prefix) {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// The re-exec phases below exercise the real restart path: two separate OS
// processes, the first writing the store before it exits and the second
// loading it. That covers what an in-process simulated restart cannot — a
// genuinely empty address space and a fresh package init.
const (
	metricsPersistPhaseEnv = "METRICS_PERSIST_PHASE"
	metricsPersistPathEnv  = "METRICS_PERSIST_PATH"
	metricsProbePrefix     = "PROBE "
)

func TestMetricsCountersSurviveProcessRestart(t *testing.T) {
	switch os.Getenv(metricsPersistPhaseEnv) {
	case "write":
		metricsPersistChildWrite()
		return
	case "read":
		metricsPersistChildRead()
		return
	}

	path := filepath.Join(t.TempDir(), "metrics_counters.json")
	runMetricsPersistChild(t, path, "write")
	out := runMetricsPersistChild(t, path, "read")

	for _, want := range []string{
		`urnet_errors_total{category="transport"} 2`,
		`urnet_contracts_total{result="acquired"} 1`,
		`urnet_proxy_bytes_total{proxy="proxy[1] (10.7.7.7:1080)",direction="in"} 4096`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("second process did not continue %q\n%s", want, out)
		}
	}
}

func metricsPersistChildWrite() {
	path := os.Getenv(metricsPersistPathEnv)
	if err := RestoreMetricsCounters(path); err != nil {
		fmt.Printf("%schild restore: %v\n", metricsProbePrefix, err)
		os.Exit(1)
	}
	IncrError(ErrorTransport)
	IncrError(ErrorTransport)
	IncrContractAcquired()
	RegisterProxy(1, "10.7.7.7:1080", "10.7.7.7:1080")
	RegisterProxyBandwidth(1).TotalRx.Add(4096)
	if err := FlushMetricsCounters(); err != nil {
		fmt.Printf("%sflush: %v\n", metricsProbePrefix, err)
		os.Exit(1)
	}
	fmt.Printf("%swritten\n", metricsProbePrefix)
}

func metricsPersistChildRead() {
	path := os.Getenv(metricsPersistPathEnv)
	if err := RestoreMetricsCounters(path); err != nil {
		fmt.Printf("%schild restore: %v\n", metricsProbePrefix, err)
		os.Exit(1)
	}
	RegisterProxy(1, "10.7.7.7:1080", "10.7.7.7:1080")
	RegisterProxyBandwidth(1)
	req := httptest.NewRequest("GET", "/metrics", nil)
	rec := httptest.NewRecorder()
	PrometheusHandler().ServeHTTP(rec, req)
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if strings.HasPrefix(line, "urnet_errors_total") ||
			strings.HasPrefix(line, "urnet_contracts_total") ||
			strings.HasPrefix(line, "urnet_proxy_bytes_total") {
			fmt.Printf("%s%s\n", metricsProbePrefix, line)
		}
	}
}

func runMetricsPersistChild(t *testing.T, path, phase string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("test executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestMetricsCountersSurviveProcessRestart$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		metricsPersistPhaseEnv+"="+phase,
		metricsPersistPathEnv+"="+path,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child process (%s): %v\n%s", phase, err, out)
	}
	return string(out)
}

// backdateStore rewrites the store with mutate applied and an old mtime, so a
// later flush that leaves the file alone is distinguishable from one that
// rewrites it (a rewrite renames a fresh file over it).
func backdateStore(t *testing.T, path string, mutate func(*metricsCountersFile)) time.Time {
	t.Helper()
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatalf("read store: %v", err)
	}
	if mutate != nil {
		mutate(&file)
	}
	blob, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatalf("write store: %v", err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	return old
}

func storeModTime(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat store: %v", err)
	}
	return info.ModTime()
}

// An idle node must not rewrite the store: every write is an fsync plus a
// directory fsync, which is what wears an SD card.
func TestMetricsCountersFlushSkipsUnchangedStore(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	IncrContractAcquired()
	registerTestProxyWithTraffic(t, 41, "198.51.100.41:1080", 100, 50)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	// The live proxy's last_seen is restamped on every flush; a stale value on
	// disk must not make an otherwise identical store look changed.
	old := backdateStore(t, path, func(f *metricsCountersFile) {
		for k, v := range f.Proxies {
			v.LastSeen = 1
			f.Proxies[k] = v
		}
	})
	for i := 0; i < 3; i++ {
		if err := FlushMetricsCounters(); err != nil {
			t.Fatalf("idle flush %d: %v", i, err)
		}
	}
	if got := storeModTime(t, path); !got.Equal(old) {
		t.Fatalf("an idle flush rewrote the store (mtime %v, want the untouched %v)", got, old)
	}
}

func TestMetricsCountersFlushRewritesWhenCountersMove(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	IncrContractAcquired()
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	old := backdateStore(t, path, nil)

	IncrContractAcquired()
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if got := storeModTime(t, path); !got.After(old) {
		t.Fatalf("a changed counter was not written (mtime %v, backdated %v)", got, old)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if file.Counters.ContractsAcquired != 2 {
		t.Errorf("contracts acquired = %d, want 2", file.Counters.ContractsAcquired)
	}
}

// An unchanged store is still refreshed once it is a day old, so saved_at and
// the proxy retention stamps do not go stale on a node that is idle for weeks.
func TestMetricsCountersFlushRefreshesAStaleStore(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	IncrContractAcquired()
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	old := backdateStore(t, path, func(f *metricsCountersFile) {
		f.SavedAt = time.Now().Add(-(metricsUnchangedRewriteAge + time.Hour)).UTC()
	})

	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if got := storeModTime(t, path); !got.After(old) {
		t.Fatalf("a day-old unchanged store was not refreshed (mtime %v)", got)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if time.Since(file.SavedAt) > time.Minute {
		t.Errorf("saved_at = %v, want a fresh stamp", file.SavedAt)
	}
}

// A deleted or unreadable store is not "unchanged": it is recreated.
func TestMetricsCountersFlushRecreatesAMissingStore(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	IncrContractAcquired()
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("store was not recreated: %v", err)
	}
}

// --- multi-writer and inter-process lock regressions ---

func TestMetricsCountersMergedH1MatchesCarriers(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	write := func(c metricsCounterTotals) {
		t.Helper()
		blob, err := json.Marshal(metricsCountersFile{Version: metricsCountersVersion, Counters: c})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, blob, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(metricsCounterTotals{H1: modeCounters{FramesTx: 100}, H1WebSocket: modeCounters{FramesTx: 100}})
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	h1ModeStats.webSocket.framesTx.Add(5)
	write(metricsCounterTotals{H1: modeCounters{FramesTx: 60}, H1Plus: modeCounters{FramesTx: 60}})
	if err := FlushMetricsCounters(); err != nil {
		t.Fatal(err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := file.Counters.H1.FramesTx, file.Counters.H1WebSocket.FramesTx+file.Counters.H1Plus.FramesTx; got != want {
		t.Fatalf("H1 frames = %d, carrier sum = %d", got, want)
	}
}

// Two processes that restored the same store each counted their own traffic.
// A flush must add both sides: a max merge would keep only the larger one and
// quietly lose the other process's counts.
func TestMetricsCountersConcurrentWriterKeepsBoth(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	key := "203.0.113.9:1080"

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	bw := registerTestProxyWithTraffic(t, 910991, key, 0, 0)
	bw.TotalRx.Add(5)
	for range 5 {
		IncrContractAcquired()
	}
	extra := map[string]uint64{"x": 5}
	RegisterPersistentCounterSource(PersistentCounterSource{
		Name:     "race_test",
		Snapshot: func() map[string]uint64 { return map[string]uint64{"x": extra["x"]} },
		Restore:  func(vals map[string]uint64) { extra["x"] += vals["x"] },
		Add:      func(vals map[string]uint64) { extra["x"] += vals["x"] },
	})

	// The other process wrote its own totals first.
	foreign := metricsCountersFile{
		Version:  metricsCountersVersion,
		SavedAt:  time.Now().UTC(),
		Counters: metricsCounterTotals{ContractsAcquired: 10},
		Proxies: map[string]metricsProxyCounters{
			key: {TotalRx: 10, LastSeen: time.Now().Unix()},
		},
		Extras: map[string]map[string]uint64{"race_test": {"x": 10}},
	}
	blob, err := json.Marshal(foreign)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got := file.Proxies[key].TotalRx; got != 15 {
		t.Errorf("proxy rx = %d, want 15 (10 from the other writer plus this process's 5)", got)
	}
	if got := file.Counters.ContractsAcquired; got != 15 {
		t.Errorf("contracts = %d, want 15 (10 from the other writer plus this process's 5)", got)
	}
	if got := file.Extras["race_test"]["x"]; got != 15 {
		t.Errorf("extras = %d, want 15 (10 from the other writer plus this process's 5)", got)
	}
	// A flush writes; it does not import the other side into live counters.
	if extra["x"] != 5 {
		t.Errorf("flush moved the other writer's bytes into the live source: x = %d, want 5", extra["x"])
	}
}

// A catch-up adds only the stored part this process has not folded in yet. A
// raise to the absolute stored value would drop the counts this process made
// between its restore and the takeover.
func TestMetricsCountersCatchUpKeepsOwnIncrements(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	key := "203.0.113.10:1080"

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	bw := registerTestProxyWithTraffic(t, 910992, key, 0, 0)
	bw.TotalRx.Add(3)
	for range 3 {
		IncrContractAcquired()
	}
	extra := map[string]uint64{"x": 3}
	RegisterPersistentCounterSource(PersistentCounterSource{
		Name:     "catchup_test",
		Snapshot: func() map[string]uint64 { return map[string]uint64{"x": extra["x"]} },
		Restore:  func(vals map[string]uint64) { extra["x"] += vals["x"] },
		Add:      func(vals map[string]uint64) { extra["x"] += vals["x"] },
	})

	foreign := metricsCountersFile{
		Version:  metricsCountersVersion,
		SavedAt:  time.Now().UTC(),
		Counters: metricsCounterTotals{ContractsAcquired: 10},
		Proxies: map[string]metricsProxyCounters{
			key: {TotalRx: 10, LastSeen: time.Now().Unix()},
		},
		Extras: map[string]map[string]uint64{"catchup_test": {"x": 10}},
	}
	blob, err := json.Marshal(foreign)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatalf("catch up: %v", err)
	}
	if got := bw.TotalRx.Load(); got != 13 {
		t.Errorf("proxy rx after catch-up = %d, want 13 (10 stored plus this process's 3)", got)
	}
	if got := globalProm.contractsIn.Load(); got != 13 {
		t.Errorf("contracts after catch-up = %d, want 13", got)
	}
	if extra["x"] != 13 {
		t.Errorf("source after catch-up = %d, want 13", extra["x"])
	}
}

// The drain window is the case that matters: this process restored 10 and
// counted 3 more, and the parent wrote 15 after the restore. The catch-up must
// add the parent's five, not replace the 13 with 15.
func TestMetricsCountersCatchUpImportsTheDrainWindow(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	key := "203.0.113.13:1080"

	seed := metricsCountersFile{
		Version:  metricsCountersVersion,
		SavedAt:  time.Now().UTC(),
		Counters: metricsCounterTotals{ContractsAcquired: 10},
		Proxies: map[string]metricsProxyCounters{
			key: {TotalRx: 10, LastSeen: time.Now().Unix()},
		},
	}
	blob, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	bw := registerTestProxyWithTraffic(t, 910993, key, 0, 0)
	if got := bw.TotalRx.Load(); got != 10 {
		t.Fatalf("seeded rx = %d, want 10", got)
	}
	bw.TotalRx.Add(3)
	for range 3 {
		IncrContractAcquired()
	}

	// The parent's final flush, after this process restored.
	drained := metricsCountersFile{
		Version:  metricsCountersVersion,
		SavedAt:  time.Now().UTC(),
		Counters: metricsCounterTotals{ContractsAcquired: 15},
		Proxies: map[string]metricsProxyCounters{
			key: {TotalRx: 15, LastSeen: time.Now().Unix()},
		},
	}
	blob, err = json.Marshal(drained)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatalf("catch up: %v", err)
	}
	if got := bw.TotalRx.Load(); got != 18 {
		t.Errorf("proxy rx = %d, want 18 (15 stored plus this process's 3)", got)
	}
	if got := globalProm.contractsIn.Load(); got != 18 {
		t.Errorf("contracts = %d, want 18", got)
	}
	// The imported five are another process's traffic, not this slot's, so
	// the provider's delta accounting must not report them as local bytes:
	// the seed's 10 and the imported 5 are both marked inherited.
	if got := bw.inheritedMovedRx; got != 15 {
		t.Errorf("inherited rx = %d, want 15 (seed 10 plus imported 5)", got)
	}
}

// A flush must skip its attempt while another process holds the store, and the
// final save waits only a bounded time before giving up.
func TestMetricsCountersFlushBusyWhileAnotherProcessWrites(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	IncrContractAcquired()

	release, err := tryMetricsStoreLock(path)
	if err != nil {
		t.Fatalf("hold lock: %v", err)
	}
	defer release()

	waits := 0
	now := time.Time{}
	metricsPersistNow = func() time.Time { return now }
	metricsPersistWait = func(d time.Duration) { waits++; now = now.Add(d) }
	t.Cleanup(func() { metricsPersistWait = time.Sleep; metricsPersistNow = time.Now })

	if err := FlushMetricsCounters(); !errors.Is(err, errMetricsCountersBusy) {
		t.Fatalf("flush error = %v, want errMetricsCountersBusy", err)
	}
	if want := int(metricsCounterFinalLockWait / metricsCounterFinalLockStep); waits != want {
		t.Errorf("final save waited %d steps, want %d", waits, want)
	}
	if err := CatchUpMetricsCounters(); !errors.Is(err, errMetricsCountersBusy) {
		t.Fatalf("catch-up error = %v, want errMetricsCountersBusy", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a blocked flush wrote the store anyway: %v", err)
	}
}

// A final save retries, so a short write by the other process does not cost
// the shutdown its counts.
func TestMetricsCountersFinalFlushWaitsForTheLock(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	IncrContractAcquired()

	release, err := tryMetricsStoreLock(path)
	if err != nil {
		t.Fatalf("hold lock: %v", err)
	}
	var releaseOnce sync.Once
	releaseLock := func() { releaseOnce.Do(release) }
	t.Cleanup(releaseLock)
	waits := 0
	now := time.Time{}
	previousNow, previousWait := metricsPersistNow, metricsPersistWait
	metricsPersistNow = func() time.Time { return now }
	metricsPersistWait = func(delay time.Duration) {
		now = now.Add(delay)
		waits++
		if waits == 2 {
			releaseLock()
		}
	}
	t.Cleanup(func() { metricsPersistNow, metricsPersistWait = previousNow, previousWait })

	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("final flush: %v", err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if file.Counters.ContractsAcquired != 1 || waits != 2 {
		t.Fatalf("waits = %d, stored contracts = %d, want 2 and 1", waits, file.Counters.ContractsAcquired)
	}
}

// A failed write must leave the increments unrecorded, so the next attempt
// adds them again instead of treating them as saved.
func TestMetricsCountersFailedWriteKeepsDelta(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	key := "203.0.113.14:1080"

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	bw := registerTestProxyWithTraffic(t, 910994, key, 0, 0)
	bw.TotalRx.Add(5)
	for range 5 {
		IncrContractAcquired()
	}
	foreign := metricsCountersFile{
		Version:  metricsCountersVersion,
		SavedAt:  time.Now().UTC(),
		Counters: metricsCounterTotals{ContractsAcquired: 10},
		Proxies: map[string]metricsProxyCounters{
			key: {TotalRx: 10, LastSeen: time.Now().Unix()},
		},
	}
	blob, err := json.Marshal(foreign)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatal(err)
	}

	write := metricsPersistWrite
	failed := errors.New("injected write failure")
	metricsPersistWrite = func(string, []byte, os.FileMode) error { return failed }
	t.Cleanup(func() { metricsPersistWrite = write })
	if err := FlushMetricsCounters(); !errors.Is(err, failed) {
		t.Fatalf("flush error = %v, want %v", err, failed)
	}
	metricsPersistWrite = write

	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("retry flush: %v", err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got := file.Proxies[key].TotalRx; got != 15 {
		t.Errorf("proxy rx = %d, want 15 after the retry", got)
	}
	if got := file.Counters.ContractsAcquired; got != 15 {
		t.Errorf("contracts = %d, want 15 after the retry", got)
	}
}

// An unreadable store is not an absent one: the flush must report the read
// error and leave the file alone, not rebuild it from this process's partial
// counters.
func TestMetricsCountersUnreadableStoreIsKept(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	IncrContractAcquired()
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("first flush: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read store: %v", err)
	}
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatalf("chmod store: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 {
		t.Skip("a 0000 file is still readable here (running as root)")
	}

	err = FlushMetricsCounters()
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("flush over an unreadable store = %v, want a permission error", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod back: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read store after flush: %v", err)
	}
	if string(before) != string(after) {
		t.Error("an unreadable store was overwritten")
	}
}

// A catch-up after this process wrote its own flush must not add its own
// bytes back.
func TestMetricsCountersCatchUpAfterOwnFlushDoesNotDouble(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	key := "203.0.113.15:1080"

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	bw := registerTestProxyWithTraffic(t, 910995, key, 5, 0)
	for range 5 {
		IncrContractAcquired()
	}
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatalf("catch up: %v", err)
	}
	if got := bw.TotalRx.Load(); got != 5 {
		t.Errorf("proxy rx after catch-up = %d, want 5", got)
	}
	if got := globalProm.contractsIn.Load(); got != 5 {
		t.Errorf("contracts after catch-up = %d, want 5", got)
	}
}

// A slot that changes identity keeps its counters. The identity that leaves
// must keep its bytes in the store, and the new identity must not count the
// bytes already on the slot a second time.
func TestMetricsCountersProxyRekeyKeepsBothIdentities(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	oldKey, newKey := "203.0.113.16:1080", "203.0.113.17:1080"

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	bw := registerTestProxyWithTraffic(t, 910996, oldKey, 10, 0)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("first flush: %v", err)
	}

	RegisterProxy(910996, newKey, newKey)
	bw.TotalRx.Add(5)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("second flush: %v", err)
	}
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got := file.Proxies[oldKey].TotalRx; got != 10 {
		t.Errorf("old identity rx = %d, want 10", got)
	}
	if got := file.Proxies[newKey].TotalRx; got != 5 {
		t.Errorf("new identity rx = %d, want 5 (the bytes counted after the rotation, not the slot's 15)", got)
	}
}

// A source that registers after the restore and after a catch-up must receive
// both: the stored totals held from the restore, then the delta the catch-up
// saw. Applying only the first would lose the other process's part.
func TestMetricsCountersPendingSourceGetsRestoreAndCatchUp(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)

	writeExtras := func(x uint64) {
		t.Helper()
		file := metricsCountersFile{
			Version: metricsCountersVersion,
			SavedAt: time.Now().UTC(),
			Extras:  map[string]map[string]uint64{"late": {"x": x}},
		}
		blob, err := json.Marshal(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, blob, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeExtras(4)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	writeExtras(9)
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatalf("catch up: %v", err)
	}

	var got uint64
	RegisterPersistentCounterSource(PersistentCounterSource{
		Name:     "late",
		Snapshot: func() map[string]uint64 { return map[string]uint64{"x": got} },
		Restore:  func(vals map[string]uint64) { got += vals["x"] },
		Add:      func(vals map[string]uint64) { got += vals["x"] },
	})
	if got != 9 {
		t.Fatalf("late source = %d, want 9 (4 restored plus the 5 the catch-up saw)", got)
	}
}

// A slot that returns to an identity retention just pruned keeps its credit.
// Reconciliation puts the base back for the live identity, so a catch-up
// against that store must not read the slot's own bytes as another process's.
func TestMetricsCountersPrunedBaseKeepsCredit(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	a, b := "203.0.113.71:1080", "203.0.113.72:1080"

	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	bw := registerTestProxyWithTraffic(t, 911001, a, 100, 0)
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("first flush: %v", err)
	}

	// The slot moves on, and the identity it left is old enough to prune:
	// both the stored entry and the in-memory base must look stale, because
	// the merge takes the newer of the two timestamps.
	RegisterProxy(911001, b, b)
	file, err := readMetricsCountersFile(path)
	if err != nil {
		t.Fatalf("read store: %v", err)
	}
	old := file.Proxies[a]
	old.LastSeen = 1
	file.Proxies[a] = old
	blob, err := json.Marshal(file)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatalf("write store: %v", err)
	}
	metricsPersistMu.Lock()
	stale := metricsProxyBase[a]
	stale.LastSeen = 1
	metricsProxyBase[a] = stale
	metricsPersistMu.Unlock()

	write := metricsPersistWrite
	metricsPersistWrite = func(name string, data []byte, mode os.FileMode) error {
		// The same slot returns to the pruned identity during the write.
		RegisterProxy(911001, a, a)
		metricsPersistWrite = write
		return write(name, data, mode)
	}
	t.Cleanup(func() { metricsPersistWrite = write })
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("second flush: %v", err)
	}
	if file, err = readMetricsCountersFile(path); err != nil {
		t.Fatalf("read store: %v", err)
	}
	if _, ok := file.Proxies[a]; ok {
		t.Fatal("the stale identity was not pruned")
	}

	// The base that came back with the identity is written for live A.
	if err := FlushMetricsCounters(); err != nil {
		t.Fatalf("third flush: %v", err)
	}
	file, err = readMetricsCountersFile(path)
	if err != nil {
		t.Fatalf("read store: %v", err)
	}
	if got := file.Proxies[a].TotalRx; got != 100 {
		t.Fatalf("stored rx for the returned identity = %d, want 100", got)
	}

	// The slot's own 100 is still credited, so the catch-up has nothing to add.
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatalf("catch up: %v", err)
	}
	if got := bw.TotalRx.Load(); got != 100 {
		t.Fatalf("slot rx after catch-up = %d, want 100", got)
	}
}

// A pending restore must complete before a catch-up can reach the source.
// Registration publishes the source before it runs the restore, so a delta
// that arrives in that window would be overwritten by the assigned value and
// lost, while the applied baseline still counted it as delivered.
func TestMetricsCountersPendingRestoreCompletesBeforeCatchUp(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)

	writeExtras := func(x uint64) {
		t.Helper()
		file := metricsCountersFile{
			Version: metricsCountersVersion,
			SavedAt: time.Now().UTC(),
			Extras:  map[string]map[string]uint64{"late": {"x": x}},
		}
		blob, err := json.Marshal(file)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if err := os.WriteFile(path, blob, 0o600); err != nil {
			t.Fatalf("write store: %v", err)
		}
	}

	// Startup queues a restore of 4 for a source that has not registered,
	// and another process moves the store to 9 before registration.
	writeExtras(4)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatalf("restore: %v", err)
	}
	writeExtras(9)

	var got uint64
	restoring := make(chan struct{})
	release := make(chan struct{})
	registered := make(chan struct{})
	go func() {
		defer close(registered)
		RegisterPersistentCounterSource(PersistentCounterSource{
			Name:     "late",
			Snapshot: func() map[string]uint64 { return map[string]uint64{"x": got} },
			Restore: func(vals map[string]uint64) {
				close(restoring)
				<-release
				got = vals["x"]
			},
			Add: func(vals map[string]uint64) { got += vals["x"] },
		})
	}()
	<-restoring

	// The source is visible now, but its restore has not assigned yet.
	if err := CatchUpMetricsCounters(); err != nil {
		t.Fatalf("catch up: %v", err)
	}
	close(release)
	<-registered

	if got != 9 {
		t.Fatalf("source after the restore and the catch-up = %d, want 9 (4 restored, then the 5 the catch-up saw)", got)
	}
}

func TestStatsFindingFinalWaitUsesElapsedTime(t *testing.T) {
	saveCounters(t)
	resetMetricsPersist(t)
	path := testStorePath(t)
	if err := RestoreMetricsCounters(path); err != nil {
		t.Fatal(err)
	}
	release, err := tryMetricsStoreLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	now := time.Time{}
	waits := 0
	metricsPersistNow = func() time.Time { return now }
	metricsPersistWait = func(d time.Duration) { waits++; now = now.Add(metricsCounterFinalLockWait + d) }
	t.Cleanup(func() { metricsPersistNow = time.Now; metricsPersistWait = time.Sleep })
	if err := FlushMetricsCounters(); !errors.Is(err, errMetricsCountersBusy) {
		t.Fatalf("got %v, want busy", err)
	}
	if waits != 1 {
		t.Fatalf("waits = %d, want 1", waits)
	}
}
