package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/urnetwork/connect/internal/durablesync"
)

// lifetimeMetrics persists all-time counters across provider restarts.
//
// Everything here already exists as an in-memory counter somewhere (PQE
// opens, contracts acquired/denied, proxy recovered/lost transitions,
// cumulative billable); the problem was purely that process death erased
// them. This store holds the ALL-TIME totals: loaded once at startup as
// the pre-restart base, incremented by DELTA observations from the periodic
// collectors (never absolute assignments — a counter reset between ticks
// must not corrupt history), and flushed to disk throttled.
//
// File format is JSON under ~/.urnetwork/ (same home for fast_auth and
// pressure_status). Writes are serialized across processes with an exclusive
// file lock, merge only uncommitted deltas from this process, and use an
// atomic temp-file + fsync + rename so a crash mid-write or overlapping
// hotswap parent/successor pair can never corrupt or clobber counters.
type lifetimeMetrics struct {
	mu sync.Mutex

	// Serializes sampling with reset and protects the baseline callback.
	trafficMu            sync.Mutex
	resetTrafficBaseline func()
	// tlsOnlyBaseline is the pqeTotalCounts TLSOnlyLifetime last sampled into
	// this store. Guarded by trafficMu; the collector and the exit sample
	// share it so each increment is added once.
	tlsOnlyBaseline uint64

	// Persistent totals (the authoritative numbers).
	PQEOpens      uint64 `json:"pqe_opens"`
	ClasOpens     uint64 `json:"clas_opens"`
	ContractsUp   uint64 `json:"contracts_acquired"`
	ContractsDeny uint64 `json:"contracts_denied"`
	ProxiesRecov  uint64 `json:"proxies_recovered"`
	ProxiesLost   uint64 `json:"proxies_lost"`
	BillableBytes uint64 `json:"billable_bytes"`
	MovedBytes    uint64 `json:"moved_bytes"`
	// TLSOnlyPeers counts peers, not sessions: peers served and gone without
	// end to end encryption.
	TLSOnlyPeers uint64 `json:"tls_only_peers"`

	// Since is when these totals began accumulating, so a log line can say
	// what "all-time" actually covers. It is written once, when the store is
	// created, and never rewritten afterwards.
	//
	// SinceApprox marks a store that predates this field: its totals really
	// do start somewhere earlier, but nothing recorded where, so the start is
	// pinned to the first load that understood the field.
	Since       time.Time `json:"since,omitempty"`
	SinceApprox bool      `json:"since_approx,omitempty"`

	// TrafficSince dates the traffic totals alone. A traffic reset restarts
	// them while the counters above keep counting, so they need their own
	// start rather than borrowing Since.
	TrafficSince       time.Time `json:"traffic_since,omitempty"`
	TrafficSinceApprox bool      `json:"traffic_since_approx,omitempty"`

	// MovedSince dates the moved total alone. Billable was saved long
	// before moved bytes were, so the moved total needs its own start or
	// it reads as covering the same history as billable. It is exact when
	// the counter started under a build that records it, and approximate
	// (pinned to the first load that understood the field) when the store
	// already carried moved bytes with no recorded start. A traffic reset
	// restarts it with the traffic totals.
	MovedSince       time.Time `json:"moved_since,omitempty"`
	MovedSinceApprox bool      `json:"moved_since_approx,omitempty"`

	// UniqueClients is the number of clients served since ClientsSince. The
	// count is all the store keeps about clients: their IDs stay in memory, in
	// clientIdentityTracker. A client reset restarts both fields.
	UniqueClients uint64    `json:"unique_clients"`
	ClientsSince  time.Time `json:"clients_since,omitempty"`

	path            string
	dirty           bool
	committed       [9]uint64
	trafficEpoch    uint64
	lastFlush       time.Time
	lastSavedAt     time.Time // saved_at of this process's last committed state
	flushEvery      time.Duration
	lastDiskHash    [32]byte
	hasDiskHash     bool
	uncertainCommit bool // rename succeeded but the directory sync failed

	clientsEpoch     uint64 // generation of the last observed client reset
	clientsCommitted uint64 // UniqueClients as of this process's last write
	clientsSeen      uint64 // the tracker reading already added to UniqueClients
}

type persistedLifetimeMetrics struct {
	PQEOpens      uint64 `json:"pqe_opens"`
	ClasOpens     uint64 `json:"clas_opens"`
	ContractsUp   uint64 `json:"contracts_acquired"`
	ContractsDeny uint64 `json:"contracts_denied"`
	ProxiesRecov  uint64 `json:"proxies_recovered"`
	ProxiesLost   uint64 `json:"proxies_lost"`
	BillableBytes uint64 `json:"billable_bytes"`
	// Absent in a record from an older build; the committed floor keeps it.
	TLSOnlyPeers uint64 `json:"tls_only_peers,omitempty"`
	// The traffic fields arrived after this store was already in the field,
	// so they are optional: a record written before them, or by an older
	// process that re-serializes without what it does not model, must read
	// as "unknown" rather than zero. A present zero is still a real reset.
	MovedBytes    *uint64 `json:"moved_bytes,omitempty"`
	TrafficEpoch  *uint64 `json:"traffic_epoch,omitempty"`
	SavedAt       string  `json:"saved_at"`
	Since         string  `json:"since,omitempty"`
	SinceApprox   bool    `json:"since_approx,omitempty"`
	TrafficSince  string  `json:"traffic_since,omitempty"`
	TrafficApprox bool    `json:"traffic_since_approx,omitempty"`
	// The moved start came after the traffic fields, so an older process
	// drops it the same way and an absent value reads as unknown.
	MovedSince       string `json:"moved_since,omitempty"`
	MovedSinceApprox bool   `json:"moved_since_approx,omitempty"`
	// The client fields came later still, and an older process drops them in
	// the same way, so an absent count also reads as unknown.
	UniqueClients *uint64 `json:"unique_clients,omitempty"`
	ClientsEpoch  *uint64 `json:"clients_epoch,omitempty"`
	ClientsSince  string  `json:"clients_since,omitempty"`
}

// clientsGeneration counts the client resets in the record. A record without
// one has seen no reset.
func (p persistedLifetimeMetrics) clientsGeneration() uint64 {
	if p.ClientsEpoch == nil {
		return 0
	}
	return *p.ClientsEpoch
}

// clientCount returns the saved client count and its start, or the caller's
// own values for the fields the record does not carry.
func (p persistedLifetimeMetrics) clientCount(fallback uint64, fallbackSince time.Time) (uint64, time.Time) {
	count, since := fallback, fallbackSince
	if p.UniqueClients != nil {
		count = *p.UniqueClients
	}
	if parsed, err := time.Parse(time.RFC3339, p.ClientsSince); err == nil && !parsed.IsZero() {
		since = parsed
	}
	return count, since
}

// mergeTotals returns the persisted totals, substituting the caller's
// committed values for traffic fields the record does not carry. An absent
// field means the writer did not know it, not that the counter is zero: taking
// the zero would drop a handed-off moved total and roll the epoch back.
func (p persistedLifetimeMetrics) mergeTotals(movedFallback, epochFallback uint64) ([9]uint64, uint64) {
	moved, epoch := movedFallback, epochFallback
	if p.MovedBytes != nil {
		moved = *p.MovedBytes
	}
	if p.TrafficEpoch != nil {
		epoch = *p.TrafficEpoch
	}
	return [9]uint64{
		p.PQEOpens, p.ClasOpens, p.ContractsUp, p.ContractsDeny,
		p.ProxiesRecov, p.ProxiesLost, p.BillableBytes, moved, p.TLSOnlyPeers,
	}, epoch
}

func readLifetimeMetricsFile(path string) (persisted persistedLifetimeMetrics, hash [32]byte, exists bool, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return persistedLifetimeMetrics{}, [32]byte{}, false, nil
		}
		return persistedLifetimeMetrics{}, [32]byte{}, false, err
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return persistedLifetimeMetrics{}, [32]byte{}, false, nil
	}
	if json.Unmarshal(data, &persisted) != nil {
		// Corrupt JSON is treated as absent so the store recovers on next flush.
		return persistedLifetimeMetrics{}, [32]byte{}, false, nil
	}
	return persisted, sha256.Sum256(data), true, nil
}

// lifetimeRecordPrecedes reports whether the persisted record is dated at or
// before at, the saved_at of this process's last committed state. A record
// carrying the traffic fields that predates our own write is explicit state (a
// legacy or restored file, or an edited copy that keeps our date) and keeps the
// contract that a present value, even zero, is authoritative. A record dated
// after it was written by a live process with an older view, which is the stale
// handoff flush the committed floor exists to reject. Older builds keep whole
// seconds, so such a date inside the second of a finer one cannot be ordered and
// counts as that writer. A record with no parseable saved_at has unknown
// provenance, so it is not trusted to roll anything back.
func lifetimeRecordPrecedes(p persistedLifetimeMetrics, at time.Time) bool {
	if at.IsZero() {
		return false
	}
	savedAt, err := time.Parse(time.RFC3339, p.SavedAt)
	if err != nil || savedAt.IsZero() {
		return false
	}
	if savedAt.Equal(at) {
		return true
	}
	if savedAt.Nanosecond() == 0 && savedAt.Equal(at.Truncate(time.Second)) {
		return false
	}
	return savedAt.Before(at)
}

// lifetimeTimeMatches compares a persisted RFC3339 field with an in-memory
// time at the precision the format keeps.
func lifetimeTimeMatches(persisted string, at time.Time) bool {
	if persisted == "" {
		return at.IsZero()
	}
	parsed, err := time.Parse(time.RFC3339, persisted)
	if err != nil {
		return false
	}
	return parsed.UTC().Truncate(time.Second).Equal(at.UTC().Truncate(time.Second))
}

// holdsMerged reports whether the record on disk already carries exactly the
// totals and dates a flush would write. Such a flush skips the write, so an
// uncertain-commit retry a peer already completed costs one directory sync.
func (p persistedLifetimeMetrics) holdsMerged(merged [9]uint64, epoch uint64, since time.Time, sinceApprox bool, trafficSince time.Time, trafficApprox bool, movedSince time.Time, movedApprox bool, clients uint64, clientsSince time.Time) bool {
	if p.MovedBytes == nil || *p.MovedBytes != merged[7] || p.TrafficEpoch == nil || *p.TrafficEpoch != epoch {
		return false
	}
	if p.UniqueClients == nil || *p.UniqueClients != clients || !lifetimeTimeMatches(p.ClientsSince, clientsSince) {
		return false
	}
	if p.PQEOpens != merged[0] || p.ClasOpens != merged[1] || p.ContractsUp != merged[2] || p.ContractsDeny != merged[3] ||
		p.ProxiesRecov != merged[4] || p.ProxiesLost != merged[5] || p.BillableBytes != merged[6] ||
		p.TLSOnlyPeers != merged[8] {
		return false
	}
	return p.SinceApprox == sinceApprox && lifetimeTimeMatches(p.Since, since) &&
		p.TrafficApprox == trafficApprox && lifetimeTimeMatches(p.TrafficSince, trafficSince) &&
		p.MovedSinceApprox == movedApprox && lifetimeTimeMatches(p.MovedSince, movedSince)
}

type lifetimeDirectorySyncError struct{ err error }

func (e *lifetimeDirectorySyncError) Error() string { return e.err.Error() }
func (e *lifetimeDirectorySyncError) Unwrap() error { return e.err }

func writeLifetimeMetricsFile(path string, blob []byte) ([32]byte, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return [32]byte{}, err
	}
	f, err := os.CreateTemp(dir, ".lifetime-metrics-*")
	if err != nil {
		return [32]byte{}, err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := f.Write(blob); err != nil {
		f.Close()
		return [32]byte{}, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return [32]byte{}, err
	}
	if err := f.Close(); err != nil {
		return [32]byte{}, err
	}
	if err := os.Rename(name, path); err != nil {
		return [32]byte{}, err
	}
	if err := lifetimeMetricsSyncDir(dir); err != nil {
		return sha256.Sum256(blob), &lifetimeDirectorySyncError{err}
	}
	return sha256.Sum256(blob), nil
}

var lifetimeMetricsSyncDir = syncLifetimeDir

// syncLifetimeDir flushes the directory entry after a rename. It defers to
// durablesync so Windows, which has no directory flush, does not fail every
// write after a successful rename, while genuine I/O errors still surface.
func syncLifetimeDir(dir string) error {
	return durablesync.SyncDir(dir)
}

// lifetimeMetricsPath returns ~/.urnetwork/lifetime_metrics.json (created on
// first save).
func lifetimeMetricsPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".urnetwork", "lifetime_metrics.json")
}

// loadLifetimeMetrics reads the persisted store (empty store when absent or
// unreadable — a corrupt file resets counters rather than blocking the
// provider; these are operator-visible stats, not consensus state).
func loadLifetimeMetrics(path string) *lifetimeMetrics {
	now := time.Now()
	lm := &lifetimeMetrics{path: path, flushEvery: 30 * time.Second, lastFlush: now, Since: now, TrafficSince: now, MovedSince: now, ClientsSince: now}
	if path == "" {
		return lm
	}
	persisted, hash, exists, err := readLifetimeMetricsFile(path)
	if err != nil || !exists {
		return lm // first boot or unreadable: start fresh, so "since" is now
	}
	lm.PQEOpens = persisted.PQEOpens
	lm.ClasOpens = persisted.ClasOpens
	lm.ContractsUp = persisted.ContractsUp
	lm.ContractsDeny = persisted.ContractsDeny
	lm.ProxiesRecov = persisted.ProxiesRecov
	lm.ProxiesLost = persisted.ProxiesLost
	lm.BillableBytes = persisted.BillableBytes
	lm.TLSOnlyPeers = persisted.TLSOnlyPeers
	// A record without the traffic fields predates them (or was rewritten by
	// an older process); there is no persisted value to recover, so start at
	// zero and let the next merge re-establish the totals.
	if persisted.MovedBytes != nil {
		lm.MovedBytes = *persisted.MovedBytes
	}
	if persisted.TrafficEpoch != nil {
		lm.trafficEpoch = *persisted.TrafficEpoch
	}
	lm.committed = lm.totalsLocked()
	lm.lastDiskHash = hash
	lm.hasDiskHash = true
	// A store written before the field existed keeps its real totals but has
	// no recorded start: pin the start to now and say so, rather than
	// claiming a date the numbers do not cover.
	if since, perr := time.Parse(time.RFC3339, persisted.Since); perr == nil && !since.IsZero() {
		lm.Since = since
		lm.SinceApprox = persisted.SinceApprox
	} else {
		lm.SinceApprox = true
		// Persist the pinned start even if no counter ever moves: otherwise an
		// idle node never flushes, and every restart re-pins a slightly later
		// date while the totals stay put.
		lm.dirty = true
	}
	// Traffic totals have their own start, which a traffic reset moves. A
	// store written before the field existed has them starting with the rest.
	if trafficSince, perr := time.Parse(time.RFC3339, persisted.TrafficSince); perr == nil && !trafficSince.IsZero() {
		lm.TrafficSince, lm.TrafficSinceApprox = trafficSince, persisted.TrafficApprox
	} else {
		lm.TrafficSince, lm.TrafficSinceApprox = lm.Since, lm.SinceApprox
	}
	// The moved total has its own start. A record that carries one keeps
	// it. A record with moved bytes but no start predates the field (or an
	// older build rewrote it away): the total includes history from before
	// any date this build can name, so pin the start to now and say so.
	// A record with no moved bytes has no moved history, so its counter
	// starts fresh here, exactly. Persist the pin even if no counter
	// moves, as for Since above.
	if movedSince, perr := time.Parse(time.RFC3339, persisted.MovedSince); perr == nil && !movedSince.IsZero() {
		lm.MovedSince, lm.MovedSinceApprox = movedSince, persisted.MovedSinceApprox
	} else {
		lm.MovedSinceApprox = persisted.MovedBytes != nil
		lm.dirty = true
	}
	// A store from before the client count has no client history, so the count
	// starts now. Save that start even if no client comes, as for Since above.
	lm.UniqueClients, lm.ClientsSince = persisted.clientCount(0, lm.ClientsSince)
	lm.clientsCommitted = lm.UniqueClients
	if persisted.ClientsEpoch != nil {
		lm.clientsEpoch = *persisted.ClientsEpoch
	}
	if persisted.ClientsSince == "" {
		lm.dirty = true
	}
	// Anchor the flush throttle to the last real save (not boot time), so a
	// quick restart doesn't delay the first persistence of new deltas by a
	// full throttle window after an already-stale file.
	if savedAt, perr := time.Parse(time.RFC3339, persisted.SavedAt); perr == nil {
		lm.lastFlush = savedAt
		lm.lastSavedAt = savedAt
	}
	return lm
}

// Started reports when the lifetime totals began and whether that start is
// approximate. A false approximation means the date is exact; true means the
// totals include history from before this build recorded one.
func (lm *lifetimeMetrics) Started() (since time.Time, approx bool) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return lm.Since, lm.SinceApprox
}

// TrafficStarted reports when the current traffic totals began. A traffic
// reset restarts it; the counters that the reset leaves alone keep Since.
func (lm *lifetimeMetrics) TrafficStarted() (since time.Time, approx bool) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return lm.TrafficSince, lm.TrafficSinceApprox
}

// MovedStarted reports when the moved total began and whether that start is
// approximate. A false approximation means the date is exact; true means the
// total includes bytes moved before this build recorded a start.
func (lm *lifetimeMetrics) MovedStarted() (since time.Time, approx bool) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return lm.MovedSince, lm.MovedSinceApprox
}

// sinceLabel renders a start time for an operator-facing log line, e.g.
// "since 2026-10-05 08:12 PDT". An approximate start says why it is one.
func sinceLabel(t time.Time, approx bool) string {
	if t.IsZero() {
		return "since unknown"
	}
	label := "since " + clockLabel(t)
	if approx {
		label += ", start approximate, totals include earlier history"
	}
	return label
}

// clockLabel renders an instant the way the operator-facing lines show it:
// local time with the zone, so "when did this start" needs no arithmetic.
func clockLabel(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	return t.Local().Format("2006-01-02 15:04 MST")
}

// Add applies positive deltas to named totals and marks the store dirty.
// Callers pass reset-guarded deltas; a fully-zero call is a cheap no-op
// that does NOT mark the store dirty (so idle nodes never rewrite the
// state file).
func (lm *lifetimeMetrics) Add(pqeOpens, clasOpens, contractsUp, contractsDeny, proxiesRecov, proxiesLost uint64, billableBytesDelta uint64) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	if pqeOpens|clasOpens|contractsUp|contractsDeny|proxiesRecov|proxiesLost|billableBytesDelta == 0 {
		return
	}
	lm.PQEOpens += pqeOpens
	lm.ClasOpens += clasOpens
	lm.ContractsUp += contractsUp
	lm.ContractsDeny += contractsDeny
	lm.ProxiesRecov += proxiesRecov
	lm.ProxiesLost += proxiesLost
	lm.BillableBytes += billableBytesDelta
	lm.dirty = true
}

// MaybeFlush writes the store to disk if it is dirty and the flush throttle
// has elapsed. Returns whether a write happened.
func (lm *lifetimeMetrics) MaybeFlush(now time.Time) bool {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	if !lm.dirty || lm.path == "" {
		return false
	}
	if !lm.lastFlush.IsZero() && now.Sub(lm.lastFlush) < lm.flushEvery {
		return false
	}
	if err := lm.writeLocked(); err != nil {
		return false // keep dirty; retry next tick
	}
	lm.dirty = false
	lm.lastFlush = now
	return true
}

// Flush forces a write (shutdown path).
func (lm *lifetimeMetrics) Flush() {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	lm.flushLocked(0)
}

// FlushTimeout forces a write while bounding the wait for the local metrics
// mutex, which may be held by a collector waiting on another process's store lock.
func (lm *lifetimeMetrics) FlushTimeout(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for !lm.mu.TryLock() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
	defer lm.mu.Unlock()
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return false
	}
	return lm.flushLocked(remaining)
}

func (lm *lifetimeMetrics) flushLocked(timeout time.Duration) bool {
	if !lm.dirty || lm.path == "" {
		return true
	}
	err := lm.writeMergedLockedTimeout(lifetimeResetNone, timeout)
	if err == nil {
		lm.dirty = false
		return true
	}
	return false
}

// writeLocked performs the atomic temp+rename write. Caller holds mu.
func (lm *lifetimeMetrics) writeLocked() error { return lm.writeMergedLocked(lifetimeResetNone) }

// lifetimeReset says which totals a write clears, if any.
type lifetimeReset int

const (
	lifetimeResetNone lifetimeReset = iota
	lifetimeResetTraffic
	lifetimeResetClients
)

func (lm *lifetimeMetrics) totalsLocked() [9]uint64 {
	return [9]uint64{lm.PQEOpens, lm.ClasOpens, lm.ContractsUp, lm.ContractsDeny, lm.ProxiesRecov, lm.ProxiesLost, lm.BillableBytes, lm.MovedBytes, lm.TLSOnlyPeers}
}

func (lm *lifetimeMetrics) applyTotalsLocked(t [9]uint64) {
	lm.PQEOpens, lm.ClasOpens, lm.ContractsUp, lm.ContractsDeny = t[0], t[1], t[2], t[3]
	lm.ProxiesRecov, lm.ProxiesLost, lm.BillableBytes, lm.MovedBytes = t[4], t[5], t[6], t[7]
	lm.TLSOnlyPeers = t[8]
}

// writeMergedLocked serializes writers across provider processes and merges only
// deltas not previously saved by this process. Reset generations prevent an
// older process from restoring counts cleared by a newer one.
func (lm *lifetimeMetrics) writeMergedLocked(reset lifetimeReset) error {
	return lm.writeMergedLockedTimeout(reset, 0)
}

func (lm *lifetimeMetrics) writeMergedLockedTimeout(reset lifetimeReset, lockTimeout time.Duration) error {
	if err := os.MkdirAll(filepath.Dir(lm.path), 0o700); err != nil {
		return err
	}
	var release func()
	var err error
	if lockTimeout > 0 {
		release, err = acquireJWTStoreLockTimeout(lm.path, lockTimeout)
	} else {
		release, err = acquireJWTStoreLock(lm.path)
	}
	if err != nil {
		return err
	}
	defer release()
	wasUncertain := lm.uncertainCommit
	if err := lm.syncUncertainLocked(); err != nil {
		return err
	}
	// The rename already committed these totals. A retry with no new local
	// observations only needs the directory sync if the published bytes are
	// still present. A replacement needs a merge against the committed floor.
	if wasUncertain && reset == lifetimeResetNone && lm.totalsLocked() == lm.committed && lm.UniqueClients == lm.clientsCommitted {
		if _, hash, exists, err := readLifetimeMetricsFile(lm.path); err == nil && exists && lm.hasDiskHash && hash == lm.lastDiskHash {
			return nil
		}
	}
	disk, diskHash, exists, err := readLifetimeMetricsFile(lm.path)
	if err != nil {
		return err
	}
	local := lm.totalsLocked()
	merged, diskEpoch := disk.mergeTotals(lm.committed[7], lm.trafficEpoch)
	if !exists {
		merged = lm.committed
		diskEpoch = lm.trafficEpoch
	}
	// A lower epoch is only overridden when it cannot be explicit older state.
	// A record dated at or before our own commit is a legacy or restored file;
	// one dated after it, or with no date at all, is a stale write by a live
	// process, and its traffic totals must not roll the committed ones back.
	staleTraffic := diskEpoch < lm.trafficEpoch && !lifetimeRecordPrecedes(disk, lm.lastSavedAt)
	for i := 0; i < 6; i++ {
		if merged[i] < lm.committed[i] {
			merged[i] = lm.committed[i]
		}
	}
	merged[8] = max(merged[8], lm.committed[8])
	if staleTraffic {
		merged[6], merged[7] = lm.committed[6], lm.committed[7]
		diskEpoch = lm.trafficEpoch
	} else if diskEpoch == lm.trafficEpoch {
		for i := 6; i < 8; i++ {
			if merged[i] < lm.committed[i] {
				merged[i] = lm.committed[i]
			}
		}
	}
	// Even across epochs, merge only this process's uncommitted bytes.
	// They cannot be split at a peer reset, so attribute them to the new epoch.
	resetTraffic := reset == lifetimeResetTraffic
	for i := range merged {
		// Untaken traffic cannot be split at a peer reset; keep it in the new epoch.
		if (i == 6 || i == 7) && resetTraffic {
			continue
		}
		if local[i] >= lm.committed[i] {
			merged[i] += local[i] - lm.committed[i]
		}
	}
	if resetTraffic {
		merged[6], merged[7] = 0, 0
		diskEpoch++
	}
	// Pending observations cannot be dated relative to a newer peer reset.
	// An older generation cannot supersede the local baseline.
	clients, clientsSince := lm.clientsCommitted, lm.ClientsSince
	clientEpoch := lm.clientsEpoch
	if exists {
		// A generation behind ours means an older writer dropped it after a
		// reset. Keep our own saved count then.
		if generation := disk.clientsGeneration(); generation >= lm.clientsEpoch {
			clientEpoch = generation
			clients, clientsSince = disk.clientCount(lm.clientsCommitted, lm.ClientsSince)
		}
	}
	if reset == lifetimeResetClients {
		if clientEpoch < lm.clientsEpoch {
			clientEpoch = lm.clientsEpoch
		}
		clientEpoch++
		clients, clientsSince = 0, lm.ClientsSince
	} else if clientEpoch == lm.clientsEpoch && lm.UniqueClients >= lm.clientsCommitted {
		clients += lm.UniqueClients - lm.clientsCommitted
	}
	// The tracker may also hold sightings the collector has not sampled yet.
	// They cannot be ordered against a peer reset either.
	clientBaseline := lm.clientsSeen
	if reset != lifetimeResetClients && clientEpoch > lm.clientsEpoch {
		if found := foundClients(); found > clientBaseline {
			clientBaseline = found
		}
	}
	// Preserve the existing recorded start date when another process created
	// the file, while keeping our pinned start for legacy files lacking one.
	// A reset keeps the traffic start this process just wrote: that is the
	// whole point of the reset.
	since, sinceApprox := lm.Since, lm.SinceApprox
	trafficSince, trafficApprox := lm.TrafficSince, lm.TrafficSinceApprox
	movedSince, movedApprox := lm.MovedSince, lm.MovedSinceApprox
	if exists {
		if parsedSince, perr := time.Parse(time.RFC3339, disk.Since); perr == nil && !parsedSince.IsZero() {
			since, sinceApprox = parsedSince, disk.SinceApprox
		}
		if !resetTraffic && !staleTraffic {
			if parsed, perr := time.Parse(time.RFC3339, disk.TrafficSince); perr == nil && !parsed.IsZero() {
				trafficSince, trafficApprox = parsed, disk.TrafficApprox
			}
			if parsed, perr := time.Parse(time.RFC3339, disk.MovedSince); perr == nil && !parsed.IsZero() {
				movedSince, movedApprox = parsed, disk.MovedSinceApprox
			}
		}
	}
	// A zero Since must stay empty: time.Time marshals its zero value as
	// year 1, which would come back as an exact start on the next load.
	sinceValue := ""
	if !since.IsZero() {
		sinceValue = since.UTC().Format(time.RFC3339)
	}
	trafficSinceValue := ""
	if !trafficSince.IsZero() {
		trafficSinceValue = trafficSince.UTC().Format(time.RFC3339)
	}
	movedSinceValue := ""
	if !movedSince.IsZero() {
		movedSinceValue = movedSince.UTC().Format(time.RFC3339)
	}
	clientsSinceValue := ""
	if !clientsSince.IsZero() {
		clientsSinceValue = clientsSince.UTC().Format(time.RFC3339)
	}
	movedBytes, trafficEpoch := merged[7], diskEpoch
	savedAt := time.Now().UTC()
	if exists && disk.ClientsEpoch != nil && *disk.ClientsEpoch == clientEpoch && disk.holdsMerged(merged, diskEpoch, since, sinceApprox, trafficSince, trafficApprox, movedSince, movedApprox, clients, clientsSince) {
		// The record on disk is already the merge. Rewriting it would only
		// duplicate the bytes, and an uncertain-commit retry that a peer
		// already completed keeps its single directory sync.
		lm.Since, lm.SinceApprox = since, sinceApprox
		lm.TrafficSince, lm.TrafficSinceApprox = trafficSince, trafficApprox
		lm.MovedSince, lm.MovedSinceApprox = movedSince, movedApprox
		lm.applyTotalsLocked(merged)
		lm.committed, lm.trafficEpoch = merged, diskEpoch
		lm.UniqueClients, lm.clientsCommitted, lm.ClientsSince = clients, clients, clientsSince
		lm.clientsEpoch = clientEpoch
		lm.clientsSeen = clientBaseline
		lm.lastDiskHash = diskHash
		lm.hasDiskHash = true
		// The skipped write leaves this process holding exactly the state the
		// disk carries, so the disk's timestamp dates that state. Keeping the
		// older local one would dismiss a restore filed between the two as a
		// stale write.
		if savedAt, perr := time.Parse(time.RFC3339, disk.SavedAt); perr == nil {
			lm.lastSavedAt = savedAt
		}
		return nil
	}
	blob, err := json.MarshalIndent(persistedLifetimeMetrics{
		PQEOpens:         merged[0],
		ClasOpens:        merged[1],
		ContractsUp:      merged[2],
		ContractsDeny:    merged[3],
		ProxiesRecov:     merged[4],
		ProxiesLost:      merged[5],
		BillableBytes:    merged[6],
		TLSOnlyPeers:     merged[8],
		MovedBytes:       &movedBytes,
		TrafficEpoch:     &trafficEpoch,
		SavedAt:          savedAt.Format(time.RFC3339Nano),
		Since:            sinceValue,
		SinceApprox:      sinceApprox,
		TrafficSince:     trafficSinceValue,
		TrafficApprox:    trafficApprox,
		MovedSince:       movedSinceValue,
		MovedSinceApprox: movedApprox,
		UniqueClients:    &clients,
		ClientsEpoch:     &clientEpoch,
		ClientsSince:     clientsSinceValue,
	}, "", " ")
	if err != nil {
		return err
	}
	writeHash, err := writeLifetimeMetricsFile(lm.path, blob)
	var syncErr *lifetimeDirectorySyncError
	if err != nil && !errors.As(err, &syncErr) {
		return err
	}
	if syncErr != nil {
		lm.uncertainCommit = true
	}
	lm.Since, lm.SinceApprox = since, sinceApprox
	lm.TrafficSince, lm.TrafficSinceApprox = trafficSince, trafficApprox
	lm.MovedSince, lm.MovedSinceApprox = movedSince, movedApprox
	lm.applyTotalsLocked(merged)
	lm.committed, lm.trafficEpoch = merged, diskEpoch
	lm.UniqueClients, lm.clientsCommitted, lm.ClientsSince = clients, clients, clientsSince
	lm.clientsEpoch = clientEpoch
	lm.clientsSeen = clientBaseline
	lm.lastDiskHash = writeHash
	lm.hasDiskHash = true
	lm.lastSavedAt = savedAt
	return err
}

// syncUncertainLocked retries durability while the cross-process store lock is held.
func (lm *lifetimeMetrics) syncUncertainLocked() error {
	if !lm.uncertainCommit {
		return nil
	}
	if err := lifetimeMetricsSyncDir(filepath.Dir(lm.path)); err != nil {
		return err
	}
	lm.uncertainCommit = false
	return nil
}

// Snapshot returns a copy of the current totals for logging.
func (lm *lifetimeMetrics) Snapshot() (pqe, clas, up, deny, recov, lost, bytes uint64) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return lm.PQEOpens, lm.ClasOpens, lm.ContractsUp, lm.ContractsDeny,
		lm.ProxiesRecov, lm.ProxiesLost, lm.BillableBytes
}

// AddTLSOnly adds reset-guarded peers served without end to end encryption.
func (lm *lifetimeMetrics) AddTLSOnly(delta uint64) {
	if delta == 0 {
		return
	}
	lm.mu.Lock()
	defer lm.mu.Unlock()
	lm.TLSOnlyPeers += delta
	lm.dirty = true
}

// TLSOnlyTotal is the persisted count of TLS only peers.
func (lm *lifetimeMetrics) TLSOnlyTotal() uint64 {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return lm.TLSOnlyPeers
}

// SessionTotals returns the all-time persisted encryption totals in one
// snapshot: sessions opened with post-quantum and classical end to end
// sessions, and peers served and gone with no end to end session.
func (lm *lifetimeMetrics) SessionTotals() (pqe, clas, tlsOnly uint64) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return lm.PQEOpens, lm.ClasOpens, lm.TLSOnlyPeers
}

// AddMoved adds reset-guarded traffic deltas to the persistent total.
func (lm *lifetimeMetrics) AddMoved(delta uint64) {
	if delta == 0 {
		return
	}
	lm.mu.Lock()
	defer lm.mu.Unlock()
	lm.MovedBytes += delta
	lm.dirty = true
}

func (lm *lifetimeMetrics) TrafficTotals() (billable, moved uint64) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return lm.BillableBytes, lm.MovedBytes
}

// syncTrafficEpoch observes peer resets, flushes and saved client counts. The caller
// holds trafficMu, so the collector can sample bytes into the current epoch.
func (lm *lifetimeMetrics) syncTrafficEpoch() {
	if lm.path == "" {
		return
	}
	data, err := os.ReadFile(lm.path)
	if err != nil {
		return
	}
	diskHash := sha256.Sum256(data)

	lm.mu.Lock()
	defer lm.mu.Unlock()
	if !lm.hasDiskHash || diskHash != lm.lastDiskHash {
		if lm.dirty {
			if lm.writeMergedLocked(lifetimeResetNone) != nil {
				return
			}
			lm.dirty = false
			lm.lastFlush = time.Now()
		} else {
			release, lerr := acquireJWTStoreLock(lm.path)
			if lerr != nil {
				return
			}
			disk, hash, exists, rerr := readLifetimeMetricsFile(lm.path)
			release()
			if rerr != nil || !exists {
				return
			}
			totals, epoch := disk.mergeTotals(lm.committed[7], lm.trafficEpoch)
			staleTraffic := epoch < lm.trafficEpoch && !lifetimeRecordPrecedes(disk, lm.lastSavedAt)
			for i := 0; i < 6; i++ {
				if totals[i] < lm.committed[i] {
					totals[i] = lm.committed[i]
					lm.dirty = true
				}
			}
			if totals[8] < lm.committed[8] {
				totals[8] = lm.committed[8]
				lm.dirty = true
			}
			if staleTraffic {
				totals[6], totals[7], epoch = lm.committed[6], lm.committed[7], lm.trafficEpoch
				lm.dirty = true
			} else if epoch == lm.trafficEpoch {
				for i := 6; i < 8; i++ {
					if totals[i] < lm.committed[i] {
						totals[i] = lm.committed[i]
						lm.dirty = true
					}
				}
			}
			if disk.MovedBytes == nil || disk.TrafficEpoch == nil || disk.MovedSince == "" {
				lm.dirty = true
			}
			lm.applyTotalsLocked(totals)
			lm.committed = totals
			if epoch != lm.trafficEpoch {
				lm.trafficEpoch = epoch
			}
			if parsedSince, perr := time.Parse(time.RFC3339, disk.Since); perr == nil && !parsedSince.IsZero() {
				lm.Since, lm.SinceApprox = parsedSince, disk.SinceApprox
			}
			if parsed, perr := time.Parse(time.RFC3339, disk.TrafficSince); !staleTraffic && perr == nil && !parsed.IsZero() {
				lm.TrafficSince, lm.TrafficSinceApprox = parsed, disk.TrafficApprox
			}
			if parsed, perr := time.Parse(time.RFC3339, disk.MovedSince); !staleTraffic && perr == nil && !parsed.IsZero() {
				lm.MovedSince, lm.MovedSinceApprox = parsed, disk.MovedSinceApprox
			}
			// A clean process has no clients of its own left to add, so it
			// takes the saved count: a peer's clients, or its reset.
			if disk.clientsGeneration() > lm.clientsEpoch {
				if found := foundClients(); found > lm.clientsSeen {
					lm.clientsSeen = found
				}
			}
			if generation := disk.clientsGeneration(); generation >= lm.clientsEpoch {
				lm.UniqueClients, lm.ClientsSince = disk.clientCount(lm.clientsCommitted, lm.ClientsSince)
				lm.clientsCommitted = lm.UniqueClients
				lm.clientsEpoch = generation
			} else {
				lm.dirty = true
			}
			if disk.UniqueClients == nil {
				lm.dirty = true
			}
			lm.lastDiskHash = hash
			lm.hasDiskHash = true
			// Only a record whose traffic state was adopted dates that state.
			// A rejected stale record keeps the committed timestamp, or the
			// repair flush would accept the record this call just rejected.
			if !staleTraffic {
				if savedAt, perr := time.Parse(time.RFC3339, disk.SavedAt); perr == nil {
					lm.lastSavedAt = savedAt
				}
			}
		}
	}
}

// ResetTraffic persists the reset before returning, restoring memory on failure.
// Every request resets. A reset whose directory sync failed is durable after
// the retry's own sync, but the traffic that accrued since then is still
// traffic the caller asked to clear: acknowledging the earlier reset instead
// would report success and leave those totals untouched.
func (lm *lifetimeMetrics) ResetTraffic() error {
	lm.trafficMu.Lock()
	defer lm.trafficMu.Unlock()
	lm.mu.Lock()
	defer lm.mu.Unlock()
	if lm.path == "" {
		return os.ErrInvalid
	}
	// The traffic period starts over at the reset, so the log can date the
	// new totals. The other counters keep their own start.
	prevTrafficSince, prevTrafficApprox := lm.TrafficSince, lm.TrafficSinceApprox
	prevMovedSince, prevMovedApprox := lm.MovedSince, lm.MovedSinceApprox
	resetAt := time.Now().UTC()
	lm.TrafficSince, lm.TrafficSinceApprox = resetAt, false
	lm.MovedSince, lm.MovedSinceApprox = resetAt, false
	err := lm.writeMergedLocked(lifetimeResetTraffic)
	var syncErr *lifetimeDirectorySyncError
	if err != nil && !errors.As(err, &syncErr) {
		lm.TrafficSince, lm.TrafficSinceApprox = prevTrafficSince, prevTrafficApprox
		lm.MovedSince, lm.MovedSinceApprox = prevMovedSince, prevMovedApprox
		return err
	}
	lm.dirty = false
	lm.lastFlush = time.Now()
	if lm.resetTrafficBaseline != nil {
		lm.resetTrafficBaseline()
	}
	return err
}

// CountClients adds the clients found since the last count. found is the
// tracker's running total, which starts at zero with the process.
func (lm *lifetimeMetrics) CountClients(found uint64) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	lm.countClientsLocked(found)
}

// countClientsLocked is CountClients for a caller that holds mu.
func (lm *lifetimeMetrics) countClientsLocked(found uint64) {
	if found <= lm.clientsSeen {
		return
	}
	lm.UniqueClients += found - lm.clientsSeen
	lm.clientsSeen = found
	lm.dirty = true
}

// ClientTotal returns the client count, including the clients found since the
// last count, and when the count began. found is the tracker's running total.
func (lm *lifetimeMetrics) ClientTotal(found uint64) (total uint64, since time.Time) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	total = lm.UniqueClients
	if found > lm.clientsSeen {
		total += found - lm.clientsSeen
	}
	return total, lm.ClientsSince
}

// ResetClients saves a zero client count, dated now, before it returns. Once
// the zero is written, restart makes the tracker forget its clients and returns
// the tracker's running total, which the new count starts from. restart runs
// with the store locked, so no count can fall between the two. On failure
// nothing changes. As with ResetTraffic, a failed directory sync still leaves
// the reset in place, and the error is returned.
func (lm *lifetimeMetrics) ResetClients(restart func() uint64) error {
	lm.trafficMu.Lock()
	defer lm.trafficMu.Unlock()
	lm.mu.Lock()
	defer lm.mu.Unlock()
	if lm.path == "" {
		return os.ErrInvalid
	}
	prevClientsSince := lm.ClientsSince
	lm.ClientsSince = time.Now().UTC()
	err := lm.writeMergedLocked(lifetimeResetClients)
	var syncErr *lifetimeDirectorySyncError
	if err != nil && !errors.As(err, &syncErr) {
		lm.ClientsSince = prevClientsSince
		return err
	}
	lm.clientsSeen = restart()
	lm.dirty = syncErr != nil
	lm.lastFlush = time.Now()
	return err
}

// lifetimeLogState includes reset identity even when traffic returns to the
// same totals; a reset must be visible once the logging interval is due.
type lifetimeLogState struct {
	counters      [7]uint64
	tlsOnly       uint64
	trafficSince  time.Time
	trafficApprox bool
	epoch         uint64
}

func (s lifetimeLogState) shouldLog(previous lifetimeLogState, due bool) bool {
	reset := s.epoch != previous.epoch || !s.trafficSince.Equal(previous.trafficSince) || s.trafficApprox != previous.trafficApprox
	return due && (reset || ((s.counters != previous.counters || s.tlsOnly != previous.tlsOnly) && (s.counters != [7]uint64{} || s.tlsOnly != 0)))
}

func (lm *lifetimeMetrics) trafficLogState() (time.Time, bool, uint64) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return lm.TrafficSince, lm.TrafficSinceApprox, lm.trafficEpoch
}

// RollupSnapshot returns the displayed lifetime counters and their period
// labels from one mutex acquisition, so a reset cannot mix eras in one log line.
func (lm *lifetimeMetrics) RollupSnapshot() ([7]uint64, time.Time, bool, time.Time, bool, uint64) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	return [7]uint64{lm.PQEOpens, lm.ClasOpens, lm.ContractsUp, lm.ContractsDeny, lm.ProxiesRecov, lm.ProxiesLost, lm.BillableBytes}, lm.Since, lm.SinceApprox, lm.TrafficSince, lm.TrafficSinceApprox, lm.trafficEpoch
}
