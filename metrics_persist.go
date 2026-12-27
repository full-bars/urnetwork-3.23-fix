package connect

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Cumulative /metrics counters are process-lifetime by construction: they are
// plain atomics seeded at zero. A restart of the provider (rolling upgrade,
// reboot, crash, hotswap) therefore reset every urnet_*_total series to zero,
// which loses the per-node traffic history a restart-surviving 24h
// attribution needs. This file gives them back: the totals are written to a
// versioned JSON store under ~/.urnetwork, and at startup the stored value is
// ADDED into each atomic before the /metrics listener serves, so every series
// continues from where the previous process stopped instead of stepping back
// to zero.
//
// The store is deliberately separate from lifetime_metrics.json. That file is
// the all-time accounting ledger (sessions, contract transitions, billable
// bytes) with its own delta-based collectors; mixing the raw counters into it
// would double count what those collectors already add up.
//
// What is NOT persisted, and why: gauges (they describe the current process),
// Go runtime counters (GC cycles belong to this process), and the per-proxy
// client/session gauges. Only monotonic totals are stored.

const (
	// metricsCountersVersion is bumped when the on-disk shape changes in a way
	// an older reader would misinterpret. A file written by a NEWER version is
	// ignored rather than guessed at; a file written by an older one is read,
	// because every field is additive and absent fields simply stay zero.
	metricsCountersVersion = 1

	// DefaultMetricsCountersFlushInterval is how often the store is rewritten.
	// The interval bounds what a SIGKILL can lose; 45s keeps that small without
	// turning a quiet node's state file into a write-rate item.
	DefaultMetricsCountersFlushInterval = 45 * time.Second

	// metricsProxyRetention drops per-proxy entries that have not been live or
	// flushed for this long. A proxy absent for a month is not coming back with
	// the same identity in any way that its old byte count should follow.
	metricsProxyRetention = 30 * 24 * time.Hour

	// metricsProxyMaxEntries caps the per-proxy map even inside the retention
	// window. A node churning URL-sourced proxies can see thousands of
	// addresses; the oldest non-live entries are dropped first, so a live proxy
	// is never pruned by the cap.
	metricsProxyMaxEntries = 2048

	// metricsUnchangedRewriteAge is how stale the store may grow while nothing
	// changes. An idle node skips the write entirely (every write is an fsync
	// and a directory fsync, which is what wears an SD card), but the proxy
	// retention clock reads LastSeen and the file's saved_at is what an
	// operator checks for liveness, so an unchanged store is still refreshed
	// this often.
	metricsUnchangedRewriteAge = 24 * time.Hour

	// metricsCounterFinalLockWait bounds how long a save with no later attempt
	// waits for the other process to release the store. A periodic save has a
	// later tick to retry; the shutdown and hotswap saves do not.
	metricsCounterFinalLockWait = 250 * time.Millisecond
	metricsCounterFinalLockStep = 10 * time.Millisecond
)

// modeCounters is one transport mode's cumulative totals. The lifecycle fields
// stay zero for H1, which has no connect-attempt accounting of its own.
type modeCounters struct {
	FramesTx        uint64 `json:"frames_tx"`
	FramesRx        uint64 `json:"frames_rx"`
	BytesTx         uint64 `json:"bytes_tx"`
	BytesRx         uint64 `json:"bytes_rx"`
	Attempts        uint64 `json:"attempts,omitempty"`
	Connects        uint64 `json:"connects,omitempty"`
	ConnectFailures uint64 `json:"connect_failures,omitempty"`
	Drops           uint64 `json:"drops,omitempty"`
}

// datagramCounters is the H3 DATAGRAM block.
type datagramCounters struct {
	Offered          uint64 `json:"offered"`
	Accepted         uint64 `json:"accepted"`
	RxDrops          uint64 `json:"rx_drops"`
	RxMessages       uint64 `json:"rx_messages"`
	RxBytes          uint64 `json:"rx_bytes"`
	RxMalformed      uint64 `json:"rx_malformed"`
	RxDuplicate      uint64 `json:"rx_duplicate"`
	RxChecksum       uint64 `json:"rx_checksum"`
	TxMessages       uint64 `json:"tx_messages"`
	TxBytes          uint64 `json:"tx_bytes"`
	TxStreamMessages uint64 `json:"tx_stream_messages"`
	TxErrors         uint64 `json:"tx_errors"`
	Blackholes       uint64 `json:"blackholes"`
}

type metricsCounterTotals struct {
	H1 modeCounters `json:"h1"`
	// H1WebSocket and H1Plus are the carrier split of H1. A store written
	// before this build has H1 alone: the halves cannot be recovered, so the
	// stored total is raised into the websocket bucket.
	H1WebSocket modeCounters     `json:"h1_websocket"`
	H1Plus      modeCounters     `json:"h1_plus"`
	H1Direct    modeCounters     `json:"h1_direct"`
	H3          modeCounters     `json:"h3"`
	H3Dns       modeCounters     `json:"h3_dns"`
	H3DnsPump   modeCounters     `json:"h3_dns_pump"`
	H3Datagram  datagramCounters `json:"h3_datagram"`

	Errors            map[string]uint64 `json:"errors,omitempty"`
	ContractsAcquired uint64            `json:"contracts_acquired"`
	ContractsDenied   uint64            `json:"contracts_denied"`
	DohFailures       uint64            `json:"doh_failures"`
	DohPlainFallbacks uint64            `json:"doh_plain_dns_fallbacks"`
}

// metricsProxyCounters is one proxy identity's cumulative byte totals.
type metricsProxyCounters struct {
	TotalRx    uint64 `json:"total_rx"`
	TotalTx    uint64 `json:"total_tx"`
	BillableRx uint64 `json:"billable_rx"`
	BillableTx uint64 `json:"billable_tx"`
	// The IPv6 part of the four totals above.
	TotalRxV6    uint64 `json:"total_rx_v6,omitempty"`
	TotalTxV6    uint64 `json:"total_tx_v6,omitempty"`
	BillableRxV6 uint64 `json:"billable_rx_v6,omitempty"`
	BillableTxV6 uint64 `json:"billable_tx_v6,omitempty"`
	LastSeen     int64  `json:"last_seen_unix"`
}

// metricsCountersFile is the on-disk shape. PID and ProcessStartUnix are
// written for operators and for diagnosing a concurrent-writer merge; they
// never decide whether a value is valid.
type metricsCountersFile struct {
	Version          int                             `json:"version"`
	SavedAt          time.Time                       `json:"saved_at"`
	PID              int                             `json:"pid"`
	ProcessStartUnix int64                           `json:"process_start_unix"`
	Counters         metricsCounterTotals            `json:"counters"`
	Proxies          map[string]metricsProxyCounters `json:"proxies,omitempty"`
	Extras           map[string]map[string]uint64    `json:"extras,omitempty"`
}

// PersistentCounterSource lets a package that is not connect (the provider)
// include its own cumulative counters in the same store. Snapshot returns the
// current totals; Restore is called once with the values found on disk, which
// the source adds into its own atomics. Restore may arrive before or after
// registration: values for an unregistered source are held until it appears.
type PersistentCounterSource struct {
	Name     string
	Snapshot func() map[string]uint64
	Restore  func(map[string]uint64)
	// Add is the catch-up counterpart of Restore: it adds the counts another
	// process stored after this one restored, and never replaces what this
	// process has already counted. Optional but strongly preferred: a source
	// without it falls back to Raise, which cannot keep both sides of a drain
	// window.
	Add func(map[string]uint64)
	// Raise takes the source's counters to at least the given values. Used as
	// the catch-up fallback for a source without Add.
	Raise func(map[string]uint64)
}

var (
	metricsPersistMu sync.Mutex
	// metricsFlushMu serialises flushes inside this process, so the periodic
	// writer and a shutdown (or catch-up) flush cannot interleave their
	// read-merge-write sequences.
	metricsFlushMu sync.Mutex
	// metricsPersistPath is the store path in use; "" until a restore or start.
	metricsPersistPath string
	// metricsProxyBase holds the pre-process totals per proxy identity. It is
	// the seed for a freshly registered ProxyBandwidth and the value kept for
	// an identity that is no longer live.
	metricsProxyBase = map[string]metricsProxyCounters{}
	// Local increments queued for the next successful write.
	metricsProxyPending    = map[string]metricsProxyCounters{}
	metricsProxyGeneration = map[string]uint64{}
	metricsProxyInFlight   *proxyFlushSample
	// metricsCountersApplied and metricsExtrasApplied are the same baseline
	// for the process-global counters and for the registered sources.
	metricsCountersApplied metricsCounterTotals
	metricsExtrasApplied   = map[string]map[string]uint64{}
	// metricsExtrasTouched names the sources whose applied baseline changed
	// while a flush was in flight. It is nil between flushes.
	metricsExtrasTouched map[string]struct{}
	// metricsFlushAfterBaselineHook runs in a flush after the applied baselines
	// were copied and before the sources are snapshotted. Tests use it to
	// register a source at that point. It is nil in production.
	metricsFlushAfterBaselineHook func()
	// metricsRestored makes Restore idempotent: the totals are added into the
	// process atomics, so a second call would double them.
	metricsRestored bool
	// metricsUsageReady is true once a restore found a store or confirmed none
	// exists, so usage history knows the saved totals it carries.
	metricsUsageReady bool
	// metricsUsageSavedTotal and metricsUsageSavedDirect are the traffic of
	// other processes: what restore found on disk plus what another writer (a
	// draining HotSwap parent) stored since. They only grow.
	metricsUsageSavedTotal, metricsUsageSavedDirect ProxyUsageCounters
	// metricsUsageSeenTotal and metricsUsageSeenDirect are the sums of the
	// store as this process last read or wrote it. Growth beyond them is
	// another writer's; this process's own bytes and prunes never add here.
	metricsUsageSeenTotal, metricsUsageSeenDirect ProxyUsageCounters

	metricsFlushStop chan struct{}
	metricsFlushDone chan struct{}

	persistentSourcesMu sync.Mutex
	persistentSources   = map[string]PersistentCounterSource{}
	// pendingSourceTotals holds counters loaded before their source registered.
	pendingSourceTotals = map[string]map[string]uint64{}
	// pendingSourceAdds holds catch-up deltas that arrived before their source
	// registered. They are added on registration, after any pending restore,
	// so a late registration loses neither side.
	pendingSourceAdds = map[string]map[string]uint64{}
	// sourceInitializing names the sources whose registration is still
	// applying a pending restore. The source is visible to a catch-up from
	// the start of its registration, so a delta that arrives in that window
	// is queued for the source instead of reaching it ahead of the restore,
	// which would overwrite the delta.
	sourceInitializing = map[string]struct{}{}

	// metricsPersistWrite and metricsPersistWait are the store's write and
	// pause. Tests replace them to inject a write failure and to avoid a real
	// sleep in the bounded final wait.
	metricsPersistWrite = writeFileAtomicFsync
	metricsPersistWait  = time.Sleep
	metricsPersistNow   = time.Now
)

// ProxyCounterStoredKeys returns the proxy identity keys that currently have
// a stored counter total, meaning a returning proxy of that identity would be
// seeded from it by seedProxyBandwidthLocked. A key leaves this set when
// retention pruning drops it from metricsProxyBase, or when its pending bytes
// are zero and it has no base entry. The returned set is a snapshot.
func ProxyCounterStoredKeys() map[string]struct{} {
	metricsPersistMu.Lock()
	defer metricsPersistMu.Unlock()
	keys := make(map[string]struct{}, len(metricsProxyBase))
	for key := range metricsProxyBase {
		keys[key] = struct{}{}
	}
	for key, pending := range metricsProxyPending {
		if pending != (metricsProxyCounters{}) {
			keys[key] = struct{}{}
		}
	}
	return keys
}

// SavedProxyUsage returns the byte totals from earlier processes that usage
// history carries as its saved part: the persisted per-identity totals plus
// what a draining HotSwap parent stored later. direct is the part belonging to
// the direct identity. Both are zero until a store is restored or found absent.
func SavedProxyUsage() (total, direct ProxyUsageCounters) {
	metricsPersistMu.Lock()
	defer metricsPersistMu.Unlock()
	return metricsUsageSavedTotal, metricsUsageSavedDirect
}

// ProxyUsageHistoryReady reports whether saved totals are known, so usage
// history can write rows that continue the series.
func ProxyUsageHistoryReady() bool {
	metricsPersistMu.Lock()
	defer metricsPersistMu.Unlock()
	return metricsUsageReady
}

// savedUsageFromProxyCounters sums stored per-identity totals the way usage
// history counts them, with the direct identity counted separately.
func savedUsageFromProxyCounters(proxies map[string]metricsProxyCounters) (total, direct ProxyUsageCounters) {
	add := func(sum *ProxyUsageCounters, c metricsProxyCounters) {
		sum.TotalRx = saturatingAddUint64(sum.TotalRx, c.TotalRx)
		sum.TotalTx = saturatingAddUint64(sum.TotalTx, c.TotalTx)
		sum.BillableRx = saturatingAddUint64(sum.BillableRx, c.BillableRx)
		sum.BillableTx = saturatingAddUint64(sum.BillableTx, c.BillableTx)
	}
	for _, c := range proxies {
		add(&total, c)
	}
	if c, ok := proxies["direct"]; ok {
		add(&direct, c)
	}
	return total, direct
}

// creditSavedProxyUsageLocked adds what another writer stored since the last
// read or write of the store. It does nothing before a successful restore:
// history then has no saved part, and adding one later would read as new
// traffic. Caller holds metricsPersistMu.
func creditSavedProxyUsageLocked(proxies map[string]metricsProxyCounters) {
	if !metricsUsageReady {
		return
	}
	total, direct := savedUsageFromProxyCounters(proxies)
	metricsUsageSavedTotal = proxyUsageAdd(metricsUsageSavedTotal, proxyUsageSub(total, metricsUsageSeenTotal))
	metricsUsageSavedDirect = proxyUsageAdd(metricsUsageSavedDirect, proxyUsageSub(direct, metricsUsageSeenDirect))
	metricsUsageSeenTotal, metricsUsageSeenDirect = total, direct
}

// creditSavedProxyUsage credits another writer's growth in the store.
func creditSavedProxyUsage(proxies map[string]metricsProxyCounters) {
	metricsPersistMu.Lock()
	defer metricsPersistMu.Unlock()
	creditSavedProxyUsageLocked(proxies)
}

// ResetMetricsPersistForTesting clears the in-memory persistence state so tests
// in other packages can exercise RestoreMetricsCounters and CatchUpMetricsCounters
// across multiple simulated process starts.
func ResetMetricsPersistForTesting() {
	StopMetricsCounters()
	metricsPersistMu.Lock()
	metricsPersistPath = ""
	metricsRestored = false
	metricsUsageReady = false
	metricsUsageSavedTotal = ProxyUsageCounters{}
	metricsUsageSavedDirect = ProxyUsageCounters{}
	metricsUsageSeenTotal = ProxyUsageCounters{}
	metricsUsageSeenDirect = ProxyUsageCounters{}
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

// RestoreMetricsCounters reads path and adds the stored totals into the
// process counters. A missing, unreadable, corrupt, or newer-versioned file is
// not an error: the provider starts from zero exactly as it did before this
// feature existed, and the reason is reported on stderr. It must be called
// before the /metrics listener serves so the first scrape already sees the
// continued series.
func RestoreMetricsCounters(path string) error {
	if path == "" {
		return fmt.Errorf("metrics counters: empty path")
	}
	metricsPersistMu.Lock()
	if metricsRestored {
		metricsPersistMu.Unlock()
		return fmt.Errorf("metrics counters: already restored")
	}
	metricsRestored = true
	metricsPersistPath = path
	metricsPersistMu.Unlock()

	file, err := readMetricsCountersFile(path)
	if err != nil {
		missing := errors.Is(err, fs.ErrNotExist)
		if missing || errors.Is(err, errMetricsCountersInvalid) {
			// No store yet, or a damaged one that the next flush replaces: the
			// series starts from zero, so history can write. A store that a
			// flush leaves alone (a newer version, a read error) can still
			// bring its totals back, and history waits for those.
			metricsPersistMu.Lock()
			metricsUsageReady = true
			metricsUsageSavedTotal = ProxyUsageCounters{}
			metricsUsageSavedDirect = ProxyUsageCounters{}
			metricsUsageSeenTotal = ProxyUsageCounters{}
			metricsUsageSeenDirect = ProxyUsageCounters{}
			metricsPersistMu.Unlock()
		}
		if !missing {
			fmt.Fprintf(os.Stderr, "[metrics] counters not restored from %s: %v (starting from zero)\n", path, err)
		}
		return nil
	}

	seedMetricsCounters(file.Counters)
	seedProxyBases(file.Proxies)
	restoreSourceTotals(file.Extras)
	savedTotal, savedDirect := savedUsageFromProxyCounters(file.Proxies)
	// The stored totals have just been added to this process's counters, so
	// they are the baseline a flush adds above and a catch-up imports above.
	// Recording it here keeps a restart from counting its own seed again.
	metricsPersistMu.Lock()
	metricsCountersApplied = maxCounterTotals(metricsCountersApplied, counterSeedValues(file.Counters))
	metricsUsageSavedTotal, metricsUsageSavedDirect = savedTotal, savedDirect
	metricsUsageSeenTotal, metricsUsageSeenDirect = savedTotal, savedDirect
	metricsUsageReady = true
	metricsPersistMu.Unlock()
	return nil
}

// CatchUpMetricsCounters adds whatever another process has written to the
// store since this one restored, and seeds any proxy identity the store knows
// about whose record this process created without a base.
//
// A promoted HotSwap child restores at spawn time, before the parent's final
// flush, so its in-memory totals can sit below what the parent wrote during
// the drain. Calling this at takeover closes that gap without discarding the
// counts this process made in between: only the difference between the store
// and this process's applied baseline is added, so catching up twice is
// harmless.
func CatchUpMetricsCounters() error {
	metricsFlushMu.Lock()
	defer metricsFlushMu.Unlock()

	metricsPersistMu.Lock()
	path := metricsPersistPath
	appliedCounters := metricsCountersApplied
	appliedExtras := cloneExtraSources(metricsExtrasApplied)
	metricsPersistMu.Unlock()
	if path == "" {
		return nil
	}
	release, err := tryMetricsStoreLock(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if _, dirErr := os.Stat(filepath.Dir(path)); errors.Is(dirErr, fs.ErrNotExist) {
				return nil
			}
		}
		return err
	}
	defer release()

	file, err := readMetricsCountersFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}

	// Add only the part of the store this process has not folded in yet. A
	// raise to the stored value would drop the counts this process made
	// between its restore and the takeover.
	seedMetricsCounters(subCounterTotals(counterSeedValues(file.Counters), appliedCounters))

	// Refresh the pre-process base as well: a proxy that has not registered yet
	// in this process seeds from this map when it does, and the parent may have
	// advanced its totals after this process restored at spawn time.
	seedProxyBases(file.Proxies)
	for key, want := range file.Proxies {
		catchUpProxyBandwidth(key, want)
	}
	creditSavedProxyUsage(file.Proxies)
	applySourceDeltas(subExtraSources(file.Extras, appliedExtras))

	metricsPersistMu.Lock()
	metricsCountersApplied = maxCounterTotals(metricsCountersApplied, counterSeedValues(file.Counters))
	metricsPersistMu.Unlock()
	return nil
}

// IsMetricsCountersBusy reports transient contention on the counter store.
func IsMetricsCountersBusy(err error) bool { return errors.Is(err, errMetricsCountersBusy) }

// StartMetricsCounters starts the periodic flush. interval <= 0 selects
// DefaultMetricsCountersFlushInterval. Calling it twice is a no-op, so a
// process that restores and then takes over a hotswap cannot start two writers.
func StartMetricsCounters(path string, interval time.Duration) {
	if path == "" {
		return
	}
	if interval <= 0 {
		interval = DefaultMetricsCountersFlushInterval
	}
	metricsPersistMu.Lock()
	if metricsFlushStop != nil {
		metricsPersistMu.Unlock()
		return
	}
	metricsPersistPath = path
	stop := make(chan struct{})
	done := make(chan struct{})
	metricsFlushStop, metricsFlushDone = stop, done
	metricsPersistMu.Unlock()

	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		var lastErr string
		for {
			select {
			case <-ticker.C:
				err := flushMetricsCounters()
				if err == nil {
					lastErr = ""
					continue
				}
				// A state directory that cannot be written fails every tick.
				// Report the first failure and then only a CHANGE, so a
				// read-only home does not fill the log with one line per
				// interval.
				if msg := err.Error(); msg != lastErr {
					fmt.Fprintf(os.Stderr, "[metrics] counter flush failed: %v\n", err)
					lastErr = msg
				}
			case <-stop:
				return
			}
		}
	}()
}

// StopMetricsCounters stops the periodic flush and waits for the writer to
// exit. It does not write; the shutdown path calls FlushMetricsCounters after
// this so the final values are on disk before the process exits.
func StopMetricsCounters() {
	metricsPersistMu.Lock()
	stop, done := metricsFlushStop, metricsFlushDone
	metricsFlushStop, metricsFlushDone = nil, nil
	metricsPersistMu.Unlock()
	if stop == nil {
		return
	}
	close(stop)
	<-done
}

// FlushMetricsCounters writes the current totals to the store atomically. It
// is the save used at shutdown and at a HotSwap exit, where no later attempt
// follows, so it waits a bounded time for the other process to release the
// store and reports errMetricsCountersBusy when that time runs out.
//
// A flush adds this process's unsaved increments to the latest durable totals
// instead of maxing whole series: during a hotswap the draining parent and the
// promoted child both write to one path, each counting its own traffic, and a
// max would drop whichever side was smaller.
func FlushMetricsCounters() error {
	deadline := metricsPersistNow().Add(metricsCounterFinalLockWait)
	for {
		err := flushMetricsCounters()
		if !errors.Is(err, errMetricsCountersBusy) {
			return err
		}
		remaining := deadline.Sub(metricsPersistNow())
		if remaining <= 0 {
			return err
		}
		metricsPersistWait(min(metricsCounterFinalLockStep, remaining))
	}
}

// flushMetricsCounters writes the totals once. It returns
// errMetricsCountersBusy straight away when another process holds the store,
// so the periodic writer skips its tick rather than queueing behind it.
func flushMetricsCounters() error {
	metricsFlushMu.Lock()
	defer metricsFlushMu.Unlock()

	metricsPersistMu.Lock()
	path := metricsPersistPath
	metricsPersistMu.Unlock()
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	release, err := tryMetricsStoreLock(path)
	if err != nil {
		return err
	}
	defer release()

	// The registry and its baselines must describe the same publication.
	now := time.Now()
	proxyHealthMu.Lock()
	records := proxyBandwidthRecordsByKeyLocked()
	totals, live := snapshotMetricsCounters(records)
	metricsPersistMu.Lock()
	for key, bw := range records {
		queueProxyCounters(key, bw, live[key])
	}
	base := cloneProxyCounters(metricsProxyBase)
	sample := &proxyFlushSample{
		pending: cloneProxyCounters(metricsProxyPending),
		carried: make(map[*ProxyBandwidth]map[string]metricsProxyCounters),
	}
	for _, health := range proxyHealthByIndex {
		if bw := health.bw; bw != nil {
			for key, credit := range bw.persisted {
				sample.record(bw, key, credit.pending)
			}
		}
	}
	metricsProxyInFlight = sample
	metricsProxyGeneration = make(map[string]uint64)
	metricsExtrasTouched = make(map[string]struct{})
	defer func() {
		metricsPersistMu.Lock()
		metricsProxyInFlight = nil
		metricsProxyGeneration = make(map[string]uint64)
		metricsExtrasTouched = nil
		metricsPersistMu.Unlock()
	}()
	generation := make(map[string]uint64, len(metricsProxyGeneration))
	for key, value := range metricsProxyGeneration {
		generation[key] = value
	}
	appliedCounters := metricsCountersApplied
	appliedExtras := cloneExtraSources(metricsExtrasApplied)
	metricsPersistMu.Unlock()
	proxyHealthMu.Unlock()
	if hook := metricsFlushAfterBaselineHook; hook != nil {
		hook()
	}
	extras := snapshotPersistentSources()
	// A source that registered or caught up after the baselines were copied
	// can be in the snapshot, so its increment needs the baseline that belongs
	// to the sample.
	metricsPersistMu.Lock()
	for name := range metricsExtrasTouched {
		if live, ok := metricsExtrasApplied[name]; ok {
			appliedExtras[name] = mergeExtraCounters(nil, live)
		} else {
			delete(appliedExtras, name)
		}
	}
	metricsPersistMu.Unlock()

	prior, priorErr := readMetricsCountersFile(path)
	if priorErr != nil && errors.Is(priorErr, errMetricsCountersNewer) {
		// A newer build wrote this store. Its fields are unknown to us, so
		// rewriting it in this build's schema would destroy them; leave it
		// alone and keep running from zero rather than corrupt the newer state.
		return priorErr
	}
	if priorErr != nil && !errors.Is(priorErr, fs.ErrNotExist) && !errors.Is(priorErr, errMetricsCountersInvalid) {
		// An unreadable store is not an absent one: overwriting it would lose
		// whatever the previous writer put there.
		return priorErr
	}
	priorExists := priorErr == nil
	if priorExists {
		creditSavedProxyUsage(prior.Proxies)
	}

	merged := make(map[string]metricsProxyCounters, len(prior.Proxies)+len(live)+len(base))
	if priorExists {
		for key, counters := range prior.Proxies {
			merged[key] = counters
		}
	}
	for key := range live {
		var prev metricsProxyCounters
		if stored, ok := merged[key]; ok {
			// Keep the durable total even if the file briefly sat below this
			// process's stored base (an older writer, a restored backup).
			// The applied live offset can include an earlier identity.
			prev = mergeProxyCounters2(stored, base[key])
		} else {
			// The file has no entry for this identity. Start from its stored
			// base, not from the live baseline: after a slot changes identity
			// the baseline carries the previous identity's bytes, which must
			// not be written under the new key.
			prev = base[key]
		}
		prev.LastSeen = max(prev.LastSeen, now.Unix())
		merged[key] = prev
	}
	// A folded identity is no longer live, so its final totals still have to
	// reach the file. max, not add: the fold is this process's one
	// contribution, and another writer may already hold it.
	for key, counters := range base {
		if _, ok := live[key]; ok {
			continue
		}
		merged[key] = mergeProxyCounters2(merged[key], counters)
	}
	for key, pending := range sample.pending {
		value := addProxyCounters(merged[key], pending)
		value.LastSeen = max(merged[key].LastSeen, base[key].LastSeen)
		merged[key] = value
	}
	proxies := pruneProxyCounters(merged, live, now)
	// The store this flush leaves behind is the baseline the next credit of
	// another writer's bytes is measured from.
	writtenUsageTotal, writtenUsageDirect := savedUsageFromProxyCounters(proxies)

	countersOut := totals
	if priorExists {
		countersOut = addCounterTotals(
			maxCounterTotals(counterSeedValues(prior.Counters), appliedCounters),
			subCounterTotals(totals, appliedCounters))
	}
	countersOut.H1 = countersOut.H1WebSocket
	countersOut.H1.FramesTx += countersOut.H1Plus.FramesTx
	countersOut.H1.FramesRx += countersOut.H1Plus.FramesRx
	countersOut.H1.BytesTx += countersOut.H1Plus.BytesTx
	countersOut.H1.BytesRx += countersOut.H1Plus.BytesRx
	countersOut.Errors = mergeCounterErrors(totals.Errors, countersOut.Errors)

	extrasOut := map[string]map[string]uint64{}
	if priorExists {
		for name, vals := range prior.Extras {
			extrasOut[name] = mergeExtraCounters(nil, vals)
		}
	}
	for name, vals := range extras {
		if prev, ok := extrasOut[name]; ok {
			extrasOut[name] = addExtraCounters(
				mergeExtraCounters(prev, appliedExtras[name]),
				subExtraCounters(vals, appliedExtras[name]))
			continue
		}
		// The file has no entry for this source: this process's value is the
		// continuation, including whatever it restored before the file moved.
		extrasOut[name] = mergeExtraCounters(nil, vals)
	}

	file := metricsCountersFile{
		Version:          metricsCountersVersion,
		SavedAt:          now.UTC(),
		PID:              os.Getpid(),
		ProcessStartUnix: globalProm.startTime.Unix(),
		Counters:         countersOut,
		Proxies:          proxies,
		Extras:           extrasOut,
	}
	if !priorExists || !countersFileUnchanged(file, prior, now) {
		blob, err := json.MarshalIndent(file, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal: %w", err)
		}
		if err := metricsPersistWrite(path, append(blob, '\n'), 0o600); err != nil {
			// The sample remains pending for the next attempt.
			return err
		}
	}

	// Record only the counts this process sampled. Any part of the merged
	// store beyond these baselines still needs to reach a live counter at
	// catch-up.
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	currentRecords := proxyBandwidthRecordsByKeyLocked()
	metricsPersistMu.Lock()
	// A generation change puts an identity's old base back into the store
	// below, so that base still belongs to a live identity. Its credit has
	// to survive, or a later catch-up reads the slot's own bytes as another
	// process's and adds them a second time.
	preserved := make(map[string]struct{}, len(metricsProxyGeneration))
	for key, current := range metricsProxyGeneration {
		if current == generation[key] {
			continue
		}
		if _, ok := metricsProxyBase[key]; ok {
			preserved[key] = struct{}{}
		}
	}
	for _, health := range proxyHealthByIndex {
		if health.bw == nil {
			continue
		}
		for key, credit := range health.bw.persisted {
			if _, kept := proxies[key]; kept {
				continue
			}
			if _, kept := preserved[key]; kept {
				continue
			}
			credit.known = metricsProxyCounters{}
			health.bw.persisted[key] = credit
		}
	}
	for key, saved := range sample.pending {
		if _, kept := proxies[key]; !kept && currentRecords[key] != nil {
			// The identity returned during the write. Retry its pending
			// bytes now that retention will keep the live identity.
			continue
		}
		remaining := subProxyCounters(metricsProxyPending[key], saved)
		if remaining == (metricsProxyCounters{}) {
			delete(metricsProxyPending, key)
		} else {
			metricsProxyPending[key] = remaining
		}
	}
	for bw, identities := range sample.carried {
		for key, saved := range identities {
			_, kept := proxies[key]
			if !kept && currentRecords[key] != nil {
				continue
			}
			credit := bw.persisted[key]
			credit.pending = subProxyCounters(credit.pending, saved)
			if kept {
				credit.known = addProxyCounters(credit.known, saved)
			}
			bw.persisted[key] = credit
		}
	}
	metricsProxyInFlight = nil
	if proxies == nil {
		proxies = make(map[string]metricsProxyCounters)
	}
	for key, current := range metricsProxyBase {
		if metricsProxyGeneration[key] != generation[key] {
			proxies[key] = mergeProxyCounters2(proxies[key], current)
		}
	}
	metricsProxyBase = proxies
	metricsCountersApplied = maxCounterTotals(appliedCounters, totals)
	metricsUsageSeenTotal, metricsUsageSeenDirect = writtenUsageTotal, writtenUsageDirect
	mergedExtras := mergeExtraSources(appliedExtras, extras)
	// A source whose baseline changed during the flush keeps the live value.
	// The copy taken at the start would bring back a baseline that a late
	// registration just cleared.
	for name := range metricsExtrasTouched {
		live := mergeExtraCounters(metricsExtrasApplied[name], extras[name])
		if len(live) == 0 {
			delete(mergedExtras, name)
		} else {
			mergedExtras[name] = live
		}
	}
	metricsExtrasApplied = mergedExtras
	metricsPersistMu.Unlock()
	return nil
}

// countersFileUnchanged reports whether writing next would leave the store
// saying the same thing prior already does. saved_at, the writer's pid and
// every proxy's last_seen are stamped afresh on each flush, so they are left
// out of the comparison; a store older than metricsUnchangedRewriteAge is
// rewritten anyway so those stamps do not go stale on an idle node.
func countersFileUnchanged(next, prior metricsCountersFile, now time.Time) bool {
	if prior.SavedAt.IsZero() || now.Sub(prior.SavedAt) >= metricsUnchangedRewriteAge {
		return false
	}
	next.SavedAt, prior.SavedAt = time.Time{}, time.Time{}
	next.PID, prior.PID = 0, 0
	next.Proxies = withoutLastSeen(next.Proxies)
	prior.Proxies = withoutLastSeen(prior.Proxies)
	a, errA := json.Marshal(next)
	b, errB := json.Marshal(prior)
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

func withoutLastSeen(in map[string]metricsProxyCounters) map[string]metricsProxyCounters {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]metricsProxyCounters, len(in))
	for k, v := range in {
		v.LastSeen = 0
		out[k] = v
	}
	return out
}

// metricsCountersSnapshot returns the current totals and the live per-proxy
// totals keyed by proxy identity.
func metricsCountersSnapshot() (metricsCounterTotals, map[string]metricsProxyCounters) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	return snapshotMetricsCounters(proxyBandwidthRecordsByKeyLocked())
}

func snapshotMetricsCounters(records map[string]*ProxyBandwidth) (metricsCounterTotals, map[string]metricsProxyCounters) {
	totals := snapshotCounterTotals()
	proxies := make(map[string]metricsProxyCounters, len(records))
	for key, bw := range records {
		bw.trafficMu.Lock()
		proxies[key] = metricsProxyCounters{
			TotalRx:      bw.TotalRx.Load(),
			TotalTx:      bw.TotalTx.Load(),
			BillableRx:   bw.BillableRx.Load(),
			BillableTx:   bw.BillableTx.Load(),
			TotalRxV6:    bw.TotalRxV6.Load(),
			TotalTxV6:    bw.TotalTxV6.Load(),
			BillableRxV6: bw.BillableRxV6.Load(),
			BillableTxV6: bw.BillableTxV6.Load(),
			LastSeen:     time.Now().Unix(),
		}
		bw.trafficMu.Unlock()
	}
	return totals, proxies
}

// RegisterPersistentCounterSource adds a non-connect package's counters to the
// store. If a store was already restored, its values for this name are applied
// immediately; otherwise they are applied when RestoreMetricsCounters runs.
func RegisterPersistentCounterSource(src PersistentCounterSource) {
	if src.Name == "" || src.Snapshot == nil {
		return
	}
	persistentSourcesMu.Lock()
	persistentSources[src.Name] = src
	// The source is visible to a catch-up from here, but the pending restore
	// has not run yet. Mark it so a delta that arrives in that window is
	// queued instead of reaching the source ahead of the restore.
	sourceInitializing[src.Name] = struct{}{}
	pending, hasPending := pendingSourceTotals[src.Name]
	if hasPending {
		delete(pendingSourceTotals, src.Name)
	}
	pendingAdd, hasPendingAdd := pendingSourceAdds[src.Name]
	if hasPendingAdd {
		delete(pendingSourceAdds, src.Name)
	}
	if src.Add == nil && src.Raise == nil && (hasPending || hasPendingAdd) {
		metricsPersistMu.Lock()
		if src.Restore == nil {
			delete(metricsExtrasApplied, src.Name)
			noteExtrasTouched(src.Name)
		} else if hasPendingAdd {
			metricsExtrasApplied[src.Name] = subExtraCounters(metricsExtrasApplied[src.Name], pendingAdd)
			noteExtrasTouched(src.Name)
		}
		metricsPersistMu.Unlock()
	}
	persistentSourcesMu.Unlock()
	if hasPending {
		if src.Restore != nil {
			src.Restore(pending)
		} else {
			addSourceCounters(src, pending)
		}
	}
	if hasPendingAdd {
		addSourceCounters(src, pendingAdd)
	}
	// Apply, in order, the deltas a catch-up queued while the restore ran.
	// The queue and the initializing mark are cleared under one lock, so a
	// delta either lands in the queue before this loop sees it empty or is
	// applied directly after the mark is gone.
	for {
		persistentSourcesMu.Lock()
		queued, ok := pendingSourceAdds[src.Name]
		if !ok {
			delete(sourceInitializing, src.Name)
			persistentSourcesMu.Unlock()
			return
		}
		delete(pendingSourceAdds, src.Name)
		persistentSourcesMu.Unlock()
		if len(queued) != 0 {
			addSourceCounters(src, queued)
		}
	}
}

func snapshotPersistentSources() map[string]map[string]uint64 {
	persistentSourcesMu.Lock()
	sources := make([]PersistentCounterSource, 0, len(persistentSources))
	for _, src := range persistentSources {
		sources = append(sources, src)
	}
	persistentSourcesMu.Unlock()

	if len(sources) == 0 {
		return nil
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].Name < sources[j].Name })
	out := make(map[string]map[string]uint64, len(sources))
	for _, src := range sources {
		vals := src.Snapshot()
		if len(vals) == 0 {
			continue
		}
		out[src.Name] = mergeExtraCounters(out[src.Name], vals)
	}
	return out
}

func restoreSourceTotals(extras map[string]map[string]uint64) {
	if len(extras) == 0 {
		return
	}
	for name, vals := range extras {
		persistentSourcesMu.Lock()
		src, ok := persistentSources[name]
		if !ok {
			pendingSourceTotals[name] = vals
		}
		if !ok || src.Restore != nil || src.Add != nil || src.Raise != nil {
			metricsPersistMu.Lock()
			metricsExtrasApplied[name] = mergeExtraCounters(metricsExtrasApplied[name], vals)
			noteExtrasTouched(name)
			metricsPersistMu.Unlock()
		}
		persistentSourcesMu.Unlock()
		if ok && src.Restore != nil {
			src.Restore(vals)
		} else if ok && (src.Add != nil || src.Raise != nil) {
			addSourceCounters(src, vals)
		}
	}
}

// applySourceDeltas adds the part of the store each source has not folded in
// yet. A raise to the absolute stored value would drop the counts the source
// made between its restore and the takeover.
func applySourceDeltas(deltas map[string]map[string]uint64) {
	if len(deltas) == 0 {
		return
	}
	for name, vals := range deltas {
		persistentSourcesMu.Lock()
		src, ok := persistentSources[name]
		_, initializing := sourceInitializing[name]
		if !ok || initializing {
			// The source cannot take this yet: it has no registration, or
			// its pending restore is still running and would overwrite the
			// delta. Queue it, and let the registration apply it after the
			// restore, in the order the deltas arrived.
			pendingSourceAdds[name] = addExtraCounters(pendingSourceAdds[name], vals)
		}
		if !ok || src.Add != nil || src.Raise != nil {
			metricsPersistMu.Lock()
			metricsExtrasApplied[name] = addExtraCounters(metricsExtrasApplied[name], vals)
			noteExtrasTouched(name)
			metricsPersistMu.Unlock()
		}
		persistentSourcesMu.Unlock()
		if ok && !initializing && (src.Add != nil || src.Raise != nil) {
			addSourceCounters(src, vals)
		}
	}
}

// addSourceCounters adds one catch-up delta to a source. A source with Add
// takes the delta directly; one with only Raise is given the absolute target
// the delta reaches, so the raise cannot lower anything either.
func addSourceCounters(src PersistentCounterSource, vals map[string]uint64) {
	if len(vals) == 0 {
		return
	}
	if src.Add != nil {
		src.Add(vals)
		return
	}
	if src.Raise != nil && src.Snapshot != nil {
		src.Raise(addExtraCounters(src.Snapshot(), vals))
	}
}

// --- seeding the connect-owned counters ---

func seedMetricsCounters(c metricsCounterTotals) {
	seedH1Carriers(&h1ModeStats, c.H1, c.H1WebSocket, c.H1Plus)
	seedModeCounters(&h1DirectStats, c.H1Direct)
	seedH3Family(&h3Counters, c.H3)
	seedH3Family(&h3DnsCounters, c.H3Dns)
	seedH3Family(&h3DnsPumpCounters, c.H3DnsPump)
	seedDatagramCounters(c.H3Datagram)

	globalProm.initErrors()
	for cat, v := range c.Errors {
		if dst, ok := globalProm.errorsTotal[ErrorCategory(cat)]; ok {
			addInt64Counter(dst, v)
		}
	}
	addInt64Counter(&globalProm.contractsIn, c.ContractsAcquired)
	addInt64Counter(&globalProm.contractsOut, c.ContractsDenied)
	addInt64Counter(&dohFailureTotal, c.DohFailures)
	addInt64Counter(&dohPlainFallbackTotal, c.DohPlainFallbacks)
}

func snapshotCounterTotals() metricsCounterTotals {
	globalProm.initErrors()
	h1WebSocket := snapshotModeCounters(&h1ModeStats.webSocket)
	h1Plus := snapshotModeCounters(&h1ModeStats.h1Plus)
	h1Total := h1WebSocket
	h1Total.FramesTx += h1Plus.FramesTx
	h1Total.FramesRx += h1Plus.FramesRx
	h1Total.BytesTx += h1Plus.BytesTx
	h1Total.BytesRx += h1Plus.BytesRx
	totals := metricsCounterTotals{
		H1:          h1Total,
		H1WebSocket: h1WebSocket,
		H1Plus:      h1Plus,
		H1Direct:    snapshotModeCounters(&h1DirectStats),
		H3:          snapshotH3Family(&h3Counters),
		H3Dns:       snapshotH3Family(&h3DnsCounters),
		H3DnsPump:   snapshotH3Family(&h3DnsPumpCounters),
		H3Datagram:  snapshotDatagramCounters(),
		Errors:      map[string]uint64{},
	}
	for cat, c := range globalProm.errorsTotal {
		totals.Errors[string(cat)] = uint64(max(c.Load(), 0))
	}
	if len(totals.Errors) == 0 {
		totals.Errors = nil
	}
	totals.ContractsAcquired = uint64(max(globalProm.contractsIn.Load(), 0))
	totals.ContractsDenied = uint64(max(globalProm.contractsOut.Load(), 0))
	totals.DohFailures = uint64(max(dohFailureTotal.Load(), 0))
	totals.DohPlainFallbacks = GetDohPlainDnsFallbackTotal()
	return totals
}

func snapshotModeCounters(s *transportModeStats) modeCounters {
	return modeCounters{
		FramesTx: s.framesTx.Load(),
		FramesRx: s.framesRx.Load(),
		BytesTx:  s.bytesTx.Load(),
		BytesRx:  s.bytesRx.Load(),
	}
}

func seedModeCounters(s *transportModeStats, c modeCounters) {
	s.framesTx.Add(c.FramesTx)
	s.framesRx.Add(c.FramesRx)
	s.bytesTx.Add(c.BytesTx)
	s.bytesRx.Add(c.BytesRx)
}

// seedH1Carriers adds the stored H1 counters into the split. A store written
// before the split has no halves, so its total goes into the websocket bucket:
// nothing recorded which carrier carried it, and leaving it out would make the
// H1 total step backwards across the restart.
func seedH1Carriers(s *h1CarrierCounters, total, webSocket, h1Plus modeCounters) {
	if webSocket == (modeCounters{}) && h1Plus == (modeCounters{}) {
		seedModeCounters(&s.webSocket, total)
		return
	}
	seedModeCounters(&s.webSocket, webSocket)
	seedModeCounters(&s.h1Plus, h1Plus)
}

func snapshotH3Family(c *h3FamilyCounters) modeCounters {
	m := snapshotModeCounters(&c.transportModeStats)
	m.Attempts = c.attempts.Load()
	m.Connects = c.connects.Load()
	m.ConnectFailures = c.connectFailures.Load()
	m.Drops = c.drops.Load()
	return m
}

func seedH3Family(c *h3FamilyCounters, m modeCounters) {
	seedModeCounters(&c.transportModeStats, m)
	c.attempts.Add(m.Attempts)
	c.connects.Add(m.Connects)
	c.connectFailures.Add(m.ConnectFailures)
	c.drops.Add(m.Drops)
}

func snapshotDatagramCounters() datagramCounters {
	return datagramCounters{
		Offered:          h3DatagramOffered.Load(),
		Accepted:         h3DatagramAccepted.Load(),
		RxDrops:          h3DatagramDrops.Load(),
		RxMessages:       h3DatagramStats.receivedMessageCount.Load(),
		RxBytes:          h3DatagramStats.receivedMessageByteCount.Load(),
		RxMalformed:      h3DatagramStats.malformedFragmentCount.Load(),
		RxDuplicate:      h3DatagramStats.duplicateFragmentCount.Load(),
		RxChecksum:       h3DatagramStats.checksumFailureCount.Load(),
		TxMessages:       h3DatagramStats.sentMessageCount.Load(),
		TxBytes:          h3DatagramStats.sentMessageByteCount.Load(),
		TxStreamMessages: h3DatagramStats.streamSentMessageCount.Load(),
		TxErrors:         h3DatagramStats.sendErrorCount.Load(),
		Blackholes:       h3DatagramBlackholes.Load(),
	}
}

func seedDatagramCounters(c datagramCounters) {
	h3DatagramOffered.Add(c.Offered)
	h3DatagramAccepted.Add(c.Accepted)
	h3DatagramDrops.Add(c.RxDrops)
	h3DatagramStats.receivedMessageCount.Add(c.RxMessages)
	h3DatagramStats.receivedMessageByteCount.Add(c.RxBytes)
	h3DatagramStats.malformedFragmentCount.Add(c.RxMalformed)
	h3DatagramStats.duplicateFragmentCount.Add(c.RxDuplicate)
	h3DatagramStats.checksumFailureCount.Add(c.RxChecksum)
	h3DatagramStats.sentMessageCount.Add(c.TxMessages)
	h3DatagramStats.sentMessageByteCount.Add(c.TxBytes)
	h3DatagramStats.streamSentMessageCount.Add(c.TxStreamMessages)
	h3DatagramStats.sendErrorCount.Add(c.TxErrors)
	h3DatagramBlackholes.Add(c.Blackholes)
}

// addInt64Counter adds a non-negative stored total to an int64 atomic, with
// saturation: a sum past MaxInt64 clamps there instead of wrapping negative,
// which would read as a counter at zero on the next scrape.
func addInt64Counter(dst *atomic.Int64, v uint64) {
	if v == 0 {
		return
	}
	for {
		cur := dst.Load()
		if cur >= math.MaxInt64 {
			return
		}
		next := int64(math.MaxInt64)
		if v <= uint64(math.MaxInt64-cur) {
			next = cur + int64(v)
		}
		if dst.CompareAndSwap(cur, next) {
			return
		}
	}
}

// raiseI64 is the raise helper for the signed counters. A value already at or
// above want is left alone; want above MaxInt64 saturates.
func raiseI64(dst *atomic.Int64, want uint64) {
	cur := dst.Load()
	if cur < 0 {
		dst.Store(0)
		cur = 0
	}
	if want <= uint64(cur) {
		return
	}
	if want > math.MaxInt64 {
		dst.Store(math.MaxInt64)
		return
	}
	dst.Add(int64(want - uint64(cur)))
}

// --- per-proxy seeding and folding ---

// Caller holds metricsPersistMu. Only changes during a flush need tracking.
// noteExtrasTouched records that a source's applied baseline changed. The
// caller holds metricsPersistMu.
func noteExtrasTouched(name string) {
	if metricsExtrasTouched != nil {
		metricsExtrasTouched[name] = struct{}{}
	}
}

func noteProxyGeneration(key string) {
	if metricsProxyInFlight != nil {
		metricsProxyGeneration[key]++
	}
}

// seedProxyBandwidthLocked gives a bandwidth record the totals persisted for
// its identity. Caller holds proxyHealthMu; the store lock is taken inside, so
// the lock order is always proxyHealthMu -> metricsPersistMu (no path takes
// them the other way round).
func seedProxyBandwidthLocked(key string, bw *ProxyBandwidth) {
	if bw == nil || bw.seeded || key == "" {
		return
	}
	// Only a record seeded against a real identity is marked done. A record
	// created before the key was registered stays unseeded, so the seeding
	// still happens once RegisterProxy supplies the identity.
	bw.seeded = true
	metricsPersistMu.Lock()
	known, ok := metricsProxyBase[key]
	pending := metricsProxyPending[key]
	base := addProxyCounters(known, pending)
	bw.persisted = map[string]proxyCounterCredit{key: {known: known, pending: pending}}
	if sample := metricsProxyInFlight; sample != nil {
		sample.record(bw, key, sample.pending[key])
	}
	// A replacement uses its own seed as its live baseline.
	bw.persistedBaseline = base
	noteProxyGeneration(key)
	metricsPersistMu.Unlock()
	if !ok && pending == (metricsProxyCounters{}) {
		return
	}
	bw.TotalRx.Add(base.TotalRx)
	bw.TotalTx.Add(base.TotalTx)
	bw.BillableRx.Add(base.BillableRx)
	bw.BillableTx.Add(base.BillableTx)
	bw.inheritedMovedRx = saturatingAddUint64(bw.inheritedMovedRx, base.TotalRx)
	bw.inheritedMovedTx = saturatingAddUint64(bw.inheritedMovedTx, base.TotalTx)
	bw.inheritedBillableRx = saturatingAddUint64(bw.inheritedBillableRx, base.BillableRx)
	bw.inheritedBillableTx = saturatingAddUint64(bw.inheritedBillableTx, base.BillableTx)
	bw.inheritV6(base)
}

// catchUpProxyBandwidth adds the part of the stored totals a live record has
// not folded in yet. Caller does not hold proxyHealthMu.
//
// The add, the inherited credit and the baseline advance happen under one
// registry lock, so a seed that lands at the same time cannot have its base
// added twice, and the bytes another process counted are not reported as this
// slot's own traffic.
func catchUpProxyBandwidth(key string, want metricsProxyCounters) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()
	h, ok := proxyHealthByKey[key]
	if !ok || h.bw == nil {
		return
	}
	metricsPersistMu.Lock()
	credit := h.bw.persisted[key]
	delta := subProxyCounters(want, credit.known)
	if delta != (metricsProxyCounters{}) {
		h.bw.TotalRx.Add(delta.TotalRx)
		h.bw.TotalTx.Add(delta.TotalTx)
		h.bw.BillableRx.Add(delta.BillableRx)
		h.bw.BillableTx.Add(delta.BillableTx)
		h.bw.inheritedMovedRx = saturatingAddUint64(h.bw.inheritedMovedRx, delta.TotalRx)
		h.bw.inheritedMovedTx = saturatingAddUint64(h.bw.inheritedMovedTx, delta.TotalTx)
		h.bw.inheritedBillableRx = saturatingAddUint64(h.bw.inheritedBillableRx, delta.BillableRx)
		h.bw.inheritedBillableTx = saturatingAddUint64(h.bw.inheritedBillableTx, delta.BillableTx)
		h.bw.inheritV6(delta)
	}
	h.bw.persistedBaseline = addProxyCounters(h.bw.persistedBaseline, delta)
	credit.known = mergeProxyCounters2(credit.known, want)
	h.bw.persisted[key] = credit
	metricsPersistMu.Unlock()
}

// rekeyProxyBandwidthLocked moves a slot's counters to a new identity. The
// identity that leaves keeps what it counted in its stored base, and the new
// identity's baseline starts at the counters the slot already holds, so the
// old identity's bytes are not counted a second time under the new one.
// Caller holds proxyHealthMu.
func rekeyProxyBandwidthLocked(oldKey, newKey string, bw *ProxyBandwidth) {
	if oldKey == "" || newKey == "" || oldKey == newKey || bw == nil {
		return
	}
	retireProxyUsageLocked(oldKey, bw)
	live := metricsProxyCounters{
		TotalRx:      bw.TotalRx.Load(),
		TotalTx:      bw.TotalTx.Load(),
		BillableRx:   bw.BillableRx.Load(),
		BillableTx:   bw.BillableTx.Load(),
		TotalRxV6:    bw.TotalRxV6.Load(),
		TotalTxV6:    bw.TotalTxV6.Load(),
		BillableRxV6: bw.BillableRxV6.Load(),
		BillableTxV6: bw.BillableTxV6.Load(),
	}
	metricsPersistMu.Lock()
	if metricsProxyBase == nil {
		metricsProxyBase = map[string]metricsProxyCounters{}
	}
	retired := metricsProxyBase[oldKey]
	retired.LastSeen = time.Now().Unix()
	metricsProxyBase[oldKey] = retired
	queueProxyCounters(oldKey, bw, live)
	noteProxyGeneration(oldKey)
	noteProxyGeneration(newKey)
	metricsPersistMu.Unlock()
}

// foldProxyBandwidthLocked records the final totals of a proxy that is being
// unregistered, so bytes moved since the last flush are not lost with the
// record. Caller holds proxyHealthMu.
func foldProxyBandwidthLocked(key string, bw *ProxyBandwidth) {
	if key == "" || bw == nil {
		return
	}
	live := metricsProxyCounters{
		TotalRx:      bw.TotalRx.Load(),
		TotalTx:      bw.TotalTx.Load(),
		BillableRx:   bw.BillableRx.Load(),
		BillableTx:   bw.BillableTx.Load(),
		TotalRxV6:    bw.TotalRxV6.Load(),
		TotalTxV6:    bw.TotalTxV6.Load(),
		BillableRxV6: bw.BillableRxV6.Load(),
		BillableTxV6: bw.BillableTxV6.Load(),
	}
	metricsPersistMu.Lock()
	if metricsProxyBase == nil {
		// The flush assigns a pruned map, and pruning an empty set returns
		// nil. A later fold would then write into a nil map.
		metricsProxyBase = map[string]metricsProxyCounters{}
	}
	base := metricsProxyBase[key]
	base.LastSeen = time.Now().Unix()
	metricsProxyBase[key] = base
	queueProxyCounters(key, bw, live)
	noteProxyGeneration(key)
	metricsPersistMu.Unlock()
}

func seedProxyBases(proxies map[string]metricsProxyCounters) {
	if len(proxies) == 0 {
		return
	}
	metricsPersistMu.Lock()
	defer metricsPersistMu.Unlock()
	if metricsProxyBase == nil {
		metricsProxyBase = map[string]metricsProxyCounters{}
	}
	for key, v := range proxies {
		metricsProxyBase[key] = mergeProxyCounters2(metricsProxyBase[key], v)
	}
}

// --- persistence helpers ---

// errMetricsCountersNewer reports a store written by a build with a newer
// schema. Reading stops there and the flush refuses to overwrite it.
var errMetricsCountersNewer = errors.New("metrics counters: store written by a newer build")

var (
	// errMetricsCountersInvalid reports a store that cannot be parsed or
	// carries no usable version. A flush may rebuild it from this process's
	// counters; a read error is different and preserves the file.
	errMetricsCountersInvalid = errors.New("metrics counters: invalid store")
	// errMetricsCountersBusy reports that another process holds the store's
	// lock, so the caller can retry or leave the write to a later attempt.
	errMetricsCountersBusy = errors.New("metrics counters: store is locked")
)

// readMetricsCountersFile reads and validates the store. A missing file is
// reported as fs.ErrNotExist, a newer schema as errMetricsCountersNewer and an
// unparsable one as errMetricsCountersInvalid, so callers can tell "nothing
// yet" and "rebuild this" from "do not touch this".
func readMetricsCountersFile(path string) (metricsCountersFile, error) {
	var file metricsCountersFile
	data, err := os.ReadFile(path)
	if err != nil {
		return file, err
	}
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return file, fmt.Errorf("%w: parse %s: %v", errMetricsCountersInvalid, path, err)
	}
	if header.Version <= 0 {
		return file, fmt.Errorf("%w: parse %s: missing schema version", errMetricsCountersInvalid, path)
	}
	if header.Version > metricsCountersVersion {
		return file, fmt.Errorf("%w (file version %d, this build understands %d)", errMetricsCountersNewer, header.Version, metricsCountersVersion)
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return file, fmt.Errorf("%w: parse %s: %v", errMetricsCountersInvalid, path, err)
	}
	return file, nil
}

// writeFileAtomicFsync replaces path with data without ever truncating the
// live file: the bytes go to a temp file in the same directory, are fsynced,
// renamed over the target, and the directory is fsynced so the rename itself
// survives a power loss. A SIGKILL mid-write leaves the previous file intact.
func writeFileAtomicFsync(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	removeStaleCounterTemps(dir)
	tmp, err := os.CreateTemp(dir, ".metrics-counters-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	// Close and remove on every return path: a panic between here and the
	// rename would otherwise leak the descriptor and, on Windows, leave the
	// temp file undeletable.
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()

	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// CreateTemp already opens at 0600, which is the mode this store wants. A
	// filesystem that cannot chmod (CIFS, FAT) must not fail the write.
	_ = os.Chmod(tmpPath, perm)
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	// Best effort: a directory fsync is what makes the rename durable, but the
	// call is unavailable or meaningless on some platforms. The data is
	// already fsynced; failing here would report a write that did happen.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// removeStaleCounterTemps deletes temp files a killed writer left behind. Only
// files older than ten minutes are touched, so a concurrent process's
// in-progress write is never removed under it.
func removeStaleCounterTemps(dir string) {
	stale, err := filepath.Glob(filepath.Join(dir, ".metrics-counters-*.tmp"))
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-10 * time.Minute)
	for _, path := range stale {
		if info, err := os.Stat(path); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(path)
		}
	}
}

// --- counter arithmetic ---

// subFloor returns hi-lo, floored at zero, for two monotonic totals.
func subFloor(hi, lo uint64) uint64 {
	if hi <= lo {
		return 0
	}
	return hi - lo
}

func cloneProxyCounters(in map[string]metricsProxyCounters) map[string]metricsProxyCounters {
	out := make(map[string]metricsProxyCounters, len(in))
	for key, counters := range in {
		out[key] = counters
	}
	return out
}

// proxyCounterCredit records which contributions for one identity a bandwidth
// record already carries. The live baseline separately includes traffic the
// same record carried for other identities.
type proxyCounterCredit struct {
	known   metricsProxyCounters
	pending metricsProxyCounters
}

// A flush saves one pending batch. Records seeded during the write inherit
// this batch along with any newer pending traffic.
type proxyFlushSample struct {
	pending map[string]metricsProxyCounters
	carried map[*ProxyBandwidth]map[string]metricsProxyCounters
}

func (s *proxyFlushSample) record(bw *ProxyBandwidth, key string, counts metricsProxyCounters) {
	if counts == (metricsProxyCounters{}) {
		return
	}
	if s.carried[bw] == nil {
		s.carried[bw] = make(map[string]metricsProxyCounters)
	}
	s.carried[bw][key] = counts
}

// queueProxyCounters transfers uncounted live bytes to pending. Caller holds
// metricsPersistMu and proxyHealthMu.
func queueProxyCounters(key string, bw *ProxyBandwidth, live metricsProxyCounters) {
	delta := subProxyCounters(live, bw.persistedBaseline)
	bw.persistedBaseline = live
	if delta == (metricsProxyCounters{}) {
		return
	}
	metricsProxyPending[key] = addProxyCounters(metricsProxyPending[key], delta)
	credit := bw.persisted[key]
	credit.pending = addProxyCounters(credit.pending, delta)
	bw.persisted[key] = credit
}

func addProxyCounters(a, b metricsProxyCounters) metricsProxyCounters {
	return metricsProxyCounters{
		TotalRx:      saturatingAddUint64(a.TotalRx, b.TotalRx),
		TotalTx:      saturatingAddUint64(a.TotalTx, b.TotalTx),
		BillableRx:   saturatingAddUint64(a.BillableRx, b.BillableRx),
		BillableTx:   saturatingAddUint64(a.BillableTx, b.BillableTx),
		TotalRxV6:    saturatingAddUint64(a.TotalRxV6, b.TotalRxV6),
		TotalTxV6:    saturatingAddUint64(a.TotalTxV6, b.TotalTxV6),
		BillableRxV6: saturatingAddUint64(a.BillableRxV6, b.BillableRxV6),
		BillableTxV6: saturatingAddUint64(a.BillableTxV6, b.BillableTxV6),
	}
}

func subProxyCounters(hi, lo metricsProxyCounters) metricsProxyCounters {
	return metricsProxyCounters{
		TotalRx:      subFloor(hi.TotalRx, lo.TotalRx),
		TotalTx:      subFloor(hi.TotalTx, lo.TotalTx),
		BillableRx:   subFloor(hi.BillableRx, lo.BillableRx),
		BillableTx:   subFloor(hi.BillableTx, lo.BillableTx),
		TotalRxV6:    subFloor(hi.TotalRxV6, lo.TotalRxV6),
		TotalTxV6:    subFloor(hi.TotalTxV6, lo.TotalTxV6),
		BillableRxV6: subFloor(hi.BillableRxV6, lo.BillableRxV6),
		BillableTxV6: subFloor(hi.BillableTxV6, lo.BillableTxV6),
	}
}

func addModeCounters(a, b modeCounters) modeCounters {
	return modeCounters{
		FramesTx:        saturatingAddUint64(a.FramesTx, b.FramesTx),
		FramesRx:        saturatingAddUint64(a.FramesRx, b.FramesRx),
		BytesTx:         saturatingAddUint64(a.BytesTx, b.BytesTx),
		BytesRx:         saturatingAddUint64(a.BytesRx, b.BytesRx),
		Attempts:        saturatingAddUint64(a.Attempts, b.Attempts),
		Connects:        saturatingAddUint64(a.Connects, b.Connects),
		ConnectFailures: saturatingAddUint64(a.ConnectFailures, b.ConnectFailures),
		Drops:           saturatingAddUint64(a.Drops, b.Drops),
	}
}

func subModeCounters(hi, lo modeCounters) modeCounters {
	return modeCounters{
		FramesTx:        subFloor(hi.FramesTx, lo.FramesTx),
		FramesRx:        subFloor(hi.FramesRx, lo.FramesRx),
		BytesTx:         subFloor(hi.BytesTx, lo.BytesTx),
		BytesRx:         subFloor(hi.BytesRx, lo.BytesRx),
		Attempts:        subFloor(hi.Attempts, lo.Attempts),
		Connects:        subFloor(hi.Connects, lo.Connects),
		ConnectFailures: subFloor(hi.ConnectFailures, lo.ConnectFailures),
		Drops:           subFloor(hi.Drops, lo.Drops),
	}
}

func addDatagramCounters(a, b datagramCounters) datagramCounters {
	return datagramCounters{
		Offered:          saturatingAddUint64(a.Offered, b.Offered),
		Accepted:         saturatingAddUint64(a.Accepted, b.Accepted),
		RxDrops:          saturatingAddUint64(a.RxDrops, b.RxDrops),
		RxMessages:       saturatingAddUint64(a.RxMessages, b.RxMessages),
		RxBytes:          saturatingAddUint64(a.RxBytes, b.RxBytes),
		RxMalformed:      saturatingAddUint64(a.RxMalformed, b.RxMalformed),
		RxDuplicate:      saturatingAddUint64(a.RxDuplicate, b.RxDuplicate),
		RxChecksum:       saturatingAddUint64(a.RxChecksum, b.RxChecksum),
		TxMessages:       saturatingAddUint64(a.TxMessages, b.TxMessages),
		TxBytes:          saturatingAddUint64(a.TxBytes, b.TxBytes),
		TxStreamMessages: saturatingAddUint64(a.TxStreamMessages, b.TxStreamMessages),
		TxErrors:         saturatingAddUint64(a.TxErrors, b.TxErrors),
		Blackholes:       saturatingAddUint64(a.Blackholes, b.Blackholes),
	}
}

func subDatagramCounters(hi, lo datagramCounters) datagramCounters {
	return datagramCounters{
		Offered:          subFloor(hi.Offered, lo.Offered),
		Accepted:         subFloor(hi.Accepted, lo.Accepted),
		RxDrops:          subFloor(hi.RxDrops, lo.RxDrops),
		RxMessages:       subFloor(hi.RxMessages, lo.RxMessages),
		RxBytes:          subFloor(hi.RxBytes, lo.RxBytes),
		RxMalformed:      subFloor(hi.RxMalformed, lo.RxMalformed),
		RxDuplicate:      subFloor(hi.RxDuplicate, lo.RxDuplicate),
		RxChecksum:       subFloor(hi.RxChecksum, lo.RxChecksum),
		TxMessages:       subFloor(hi.TxMessages, lo.TxMessages),
		TxBytes:          subFloor(hi.TxBytes, lo.TxBytes),
		TxStreamMessages: subFloor(hi.TxStreamMessages, lo.TxStreamMessages),
		TxErrors:         subFloor(hi.TxErrors, lo.TxErrors),
		Blackholes:       subFloor(hi.Blackholes, lo.Blackholes),
	}
}

// counterSeedValues returns stored in the shape this process's counters take
// after a restore. A store written before the H1 carrier split puts its H1
// total in the websocket bucket, exactly as seedH1Carriers does, so the
// baseline matches what was actually added.
func counterSeedValues(stored metricsCounterTotals) metricsCounterTotals {
	webSocket, h1Plus := stored.H1WebSocket, stored.H1Plus
	if webSocket == (modeCounters{}) && h1Plus == (modeCounters{}) {
		webSocket = stored.H1
	}
	h1 := webSocket
	h1.FramesTx += h1Plus.FramesTx
	h1.FramesRx += h1Plus.FramesRx
	h1.BytesTx += h1Plus.BytesTx
	h1.BytesRx += h1Plus.BytesRx
	return metricsCounterTotals{
		H1:                h1,
		H1WebSocket:       webSocket,
		H1Plus:            h1Plus,
		H1Direct:          stored.H1Direct,
		H3:                stored.H3,
		H3Dns:             stored.H3Dns,
		H3DnsPump:         stored.H3DnsPump,
		H3Datagram:        stored.H3Datagram,
		Errors:            stored.Errors,
		ContractsAcquired: stored.ContractsAcquired,
		ContractsDenied:   stored.ContractsDenied,
		DohFailures:       stored.DohFailures,
		DohPlainFallbacks: stored.DohPlainFallbacks,
	}
}

func addCounterTotals(a, b metricsCounterTotals) metricsCounterTotals {
	return metricsCounterTotals{
		H1:                addModeCounters(a.H1, b.H1),
		H1WebSocket:       addModeCounters(a.H1WebSocket, b.H1WebSocket),
		H1Plus:            addModeCounters(a.H1Plus, b.H1Plus),
		H1Direct:          addModeCounters(a.H1Direct, b.H1Direct),
		H3:                addModeCounters(a.H3, b.H3),
		H3Dns:             addModeCounters(a.H3Dns, b.H3Dns),
		H3DnsPump:         addModeCounters(a.H3DnsPump, b.H3DnsPump),
		H3Datagram:        addDatagramCounters(a.H3Datagram, b.H3Datagram),
		Errors:            addExtraCounters(a.Errors, b.Errors),
		ContractsAcquired: saturatingAddUint64(a.ContractsAcquired, b.ContractsAcquired),
		ContractsDenied:   saturatingAddUint64(a.ContractsDenied, b.ContractsDenied),
		DohFailures:       saturatingAddUint64(a.DohFailures, b.DohFailures),
		DohPlainFallbacks: saturatingAddUint64(a.DohPlainFallbacks, b.DohPlainFallbacks),
	}
}

func subCounterTotals(hi, lo metricsCounterTotals) metricsCounterTotals {
	return metricsCounterTotals{
		H1:                subModeCounters(hi.H1, lo.H1),
		H1WebSocket:       subModeCounters(hi.H1WebSocket, lo.H1WebSocket),
		H1Plus:            subModeCounters(hi.H1Plus, lo.H1Plus),
		H1Direct:          subModeCounters(hi.H1Direct, lo.H1Direct),
		H3:                subModeCounters(hi.H3, lo.H3),
		H3Dns:             subModeCounters(hi.H3Dns, lo.H3Dns),
		H3DnsPump:         subModeCounters(hi.H3DnsPump, lo.H3DnsPump),
		H3Datagram:        subDatagramCounters(hi.H3Datagram, lo.H3Datagram),
		Errors:            subExtraCounters(hi.Errors, lo.Errors),
		ContractsAcquired: subFloor(hi.ContractsAcquired, lo.ContractsAcquired),
		ContractsDenied:   subFloor(hi.ContractsDenied, lo.ContractsDenied),
		DohFailures:       subFloor(hi.DohFailures, lo.DohFailures),
		DohPlainFallbacks: subFloor(hi.DohPlainFallbacks, lo.DohPlainFallbacks),
	}
}

// maxCounterTotals keeps the larger of each field, including the H1 carrier
// split. Unlike mergeCounterTotals it never drops the split, so a baseline
// built from it does not push the next restore back into the legacy bucket.
func maxCounterTotals(a, b metricsCounterTotals) metricsCounterTotals {
	return metricsCounterTotals{
		H1:                mergeModeCounters(a.H1, b.H1),
		H1WebSocket:       mergeModeCounters(a.H1WebSocket, b.H1WebSocket),
		H1Plus:            mergeModeCounters(a.H1Plus, b.H1Plus),
		H1Direct:          mergeModeCounters(a.H1Direct, b.H1Direct),
		H3:                mergeModeCounters(a.H3, b.H3),
		H3Dns:             mergeModeCounters(a.H3Dns, b.H3Dns),
		H3DnsPump:         mergeModeCounters(a.H3DnsPump, b.H3DnsPump),
		H3Datagram:        mergeDatagramCounters(a.H3Datagram, b.H3Datagram),
		Errors:            mergeExtraCounters(a.Errors, b.Errors),
		ContractsAcquired: max(a.ContractsAcquired, b.ContractsAcquired),
		ContractsDenied:   max(a.ContractsDenied, b.ContractsDenied),
		DohFailures:       max(a.DohFailures, b.DohFailures),
		DohPlainFallbacks: max(a.DohPlainFallbacks, b.DohPlainFallbacks),
	}
}

func cloneExtraSources(in map[string]map[string]uint64) map[string]map[string]uint64 {
	out := make(map[string]map[string]uint64, len(in))
	for name, vals := range in {
		if len(vals) == 0 {
			continue
		}
		copied := make(map[string]uint64, len(vals))
		for key, v := range vals {
			copied[key] = v
		}
		out[name] = copied
	}
	return out
}

func addExtraCounters(a, b map[string]uint64) map[string]uint64 {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := make(map[string]uint64, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = saturatingAddUint64(out[k], v)
	}
	return out
}

func subExtraCounters(hi, lo map[string]uint64) map[string]uint64 {
	var out map[string]uint64
	for key, v := range hi {
		d := subFloor(v, lo[key])
		if d == 0 {
			continue
		}
		if out == nil {
			out = map[string]uint64{}
		}
		out[key] = d
	}
	return out
}

// subExtraSources returns, per source, only the counts stored is ahead of
// applied on.
func subExtraSources(stored, applied map[string]map[string]uint64) map[string]map[string]uint64 {
	if len(stored) == 0 {
		return nil
	}
	var out map[string]map[string]uint64
	for name, vals := range stored {
		delta := subExtraCounters(vals, applied[name])
		if len(delta) == 0 {
			continue
		}
		if out == nil {
			out = map[string]map[string]uint64{}
		}
		out[name] = delta
	}
	return out
}

// mergeCounterTotals takes the larger of each pair. Every field is a monotonic
// total, so max() is the correct merge for two writers.
func mergeCounterTotals(a, b metricsCounterTotals) metricsCounterTotals {
	return metricsCounterTotals{
		H1:                mergeModeCounters(a.H1, b.H1),
		H1Direct:          mergeModeCounters(a.H1Direct, b.H1Direct),
		H3:                mergeModeCounters(a.H3, b.H3),
		H3Dns:             mergeModeCounters(a.H3Dns, b.H3Dns),
		H3DnsPump:         mergeModeCounters(a.H3DnsPump, b.H3DnsPump),
		H3Datagram:        mergeDatagramCounters(a.H3Datagram, b.H3Datagram),
		Errors:            mergeCounterErrors(a.Errors, b.Errors),
		ContractsAcquired: max(a.ContractsAcquired, b.ContractsAcquired),
		ContractsDenied:   max(a.ContractsDenied, b.ContractsDenied),
		DohFailures:       max(a.DohFailures, b.DohFailures),
		DohPlainFallbacks: max(a.DohPlainFallbacks, b.DohPlainFallbacks),
	}
}

func mergeModeCounters(a, b modeCounters) modeCounters {
	return modeCounters{
		FramesTx:        max(a.FramesTx, b.FramesTx),
		FramesRx:        max(a.FramesRx, b.FramesRx),
		BytesTx:         max(a.BytesTx, b.BytesTx),
		BytesRx:         max(a.BytesRx, b.BytesRx),
		Attempts:        max(a.Attempts, b.Attempts),
		Connects:        max(a.Connects, b.Connects),
		ConnectFailures: max(a.ConnectFailures, b.ConnectFailures),
		Drops:           max(a.Drops, b.Drops),
	}
}

func mergeDatagramCounters(a, b datagramCounters) datagramCounters {
	return datagramCounters{
		Offered:          max(a.Offered, b.Offered),
		Accepted:         max(a.Accepted, b.Accepted),
		RxDrops:          max(a.RxDrops, b.RxDrops),
		RxMessages:       max(a.RxMessages, b.RxMessages),
		RxBytes:          max(a.RxBytes, b.RxBytes),
		RxMalformed:      max(a.RxMalformed, b.RxMalformed),
		RxDuplicate:      max(a.RxDuplicate, b.RxDuplicate),
		RxChecksum:       max(a.RxChecksum, b.RxChecksum),
		TxMessages:       max(a.TxMessages, b.TxMessages),
		TxBytes:          max(a.TxBytes, b.TxBytes),
		TxStreamMessages: max(a.TxStreamMessages, b.TxStreamMessages),
		TxErrors:         max(a.TxErrors, b.TxErrors),
		Blackholes:       max(a.Blackholes, b.Blackholes),
	}
}

// mergeExtraCounters merges two keyed counters with the same max rule.
func mergeExtraCounters(a, b map[string]uint64) map[string]uint64 {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := make(map[string]uint64, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = max(out[k], v)
	}
	return out
}

// mergeCounterErrors merges the error categories this build knows, dropping
// any key the running code does not emit. A category that was removed in a
// newer build, or written by hand, would otherwise be re-serialized forever.
func mergeCounterErrors(known, stored map[string]uint64) map[string]uint64 {
	if len(known) == 0 {
		return mergeExtraCounters(nil, stored)
	}
	out := make(map[string]uint64, len(known))
	for k, v := range known {
		out[k] = v
	}
	for k, v := range stored {
		if _, ok := known[k]; !ok {
			continue
		}
		out[k] = max(out[k], v)
	}
	return out
}

// mergeExtraSources merges the per-source maps with the same max rule, so a
// source that has not registered yet in this process (a loop that has not been
// started, say) keeps the totals the previous process wrote for it instead of
// disappearing from the store.
func mergeExtraSources(a, b map[string]map[string]uint64) map[string]map[string]uint64 {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := make(map[string]map[string]uint64, len(a)+len(b))
	for name, vals := range a {
		out[name] = mergeExtraCounters(out[name], vals)
	}
	for name, vals := range b {
		out[name] = mergeExtraCounters(out[name], vals)
	}
	return out
}

func mergeProxyCounters2(a, b metricsProxyCounters) metricsProxyCounters {
	return metricsProxyCounters{
		TotalRx:      max(a.TotalRx, b.TotalRx),
		TotalTx:      max(a.TotalTx, b.TotalTx),
		BillableRx:   max(a.BillableRx, b.BillableRx),
		BillableTx:   max(a.BillableTx, b.BillableTx),
		TotalRxV6:    max(a.TotalRxV6, b.TotalRxV6),
		TotalTxV6:    max(a.TotalTxV6, b.TotalTxV6),
		BillableRxV6: max(a.BillableRxV6, b.BillableRxV6),
		BillableTxV6: max(a.BillableTxV6, b.BillableTxV6),
		LastSeen:     max(a.LastSeen, b.LastSeen),
	}
}

// mergeProxyMaps merges two per-identity maps with max-per-field. It does not
// touch LastSeen; the caller stamps the identities that are live right now.
func mergeProxyMaps(a, b map[string]metricsProxyCounters) map[string]metricsProxyCounters {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := make(map[string]metricsProxyCounters, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = mergeProxyCounters2(out[k], v)
	}
	return out
}

// pruneProxyCounters drops entries that have been absent longer than the
// retention window, then enforces the hard cap by last-seen order. live marks
// the identities the node is serving right now; those are never dropped, even
// when the live set alone exceeds the cap.
func pruneProxyCounters(all, live map[string]metricsProxyCounters, now time.Time) map[string]metricsProxyCounters {
	if len(all) == 0 {
		return nil
	}
	nowUnix := now.Unix()
	cutoff := now.Add(-metricsProxyRetention).Unix()
	out := make(map[string]metricsProxyCounters, len(all))
	for k, v := range all {
		// A timestamp in the future (clock jump, edited file) would otherwise
		// pin the entry permanently: it never ages past the cutoff and always
		// sorts last in the eviction queue.
		if v.LastSeen > nowUnix {
			v.LastSeen = nowUnix
		}
		if _, isLive := live[k]; isLive {
			out[k] = v
			continue
		}
		if v.LastSeen < cutoff {
			continue
		}
		out[k] = v
	}
	if len(out) <= metricsProxyMaxEntries {
		return out
	}
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		ki, kj := keys[i], keys[j]
		_, li := live[ki]
		_, lj := live[kj]
		if li != lj {
			return !li // dead entries sort first, so they are dropped first
		}
		return out[ki].LastSeen < out[kj].LastSeen
	})
	// Only drop dead entries. A live set larger than the cap keeps every live
	// proxy; the cap exists to bound churn, not to delete what the node serves.
	dead := len(out) - len(live)
	if dead < 0 {
		dead = 0
	}
	drop := len(out) - metricsProxyMaxEntries
	if drop > dead {
		drop = dead
	}
	for _, k := range keys[:drop] {
		delete(out, k)
	}
	return out
}
