package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/durablesync"
)

// clientIdentityTracker counts distinct NAT source IDs observed during NAT traffic.
// Digests and their latest observation persist; this grows with the
// number of distinct clients, and cannot recover history before tracking began.
//
// Concurrency design:
//   - salt is immutable after load, so Observe never acquires a global lock.
//   - Hot-path throttling uses per-shard keysMu + keys cache indexed by source ID
//     BEFORE hashing, so repeated packets for active clients do zero SHA-256 work,
//     zero heap allocations, and never contend with Snapshot, Flush, or Reset.
//   - Lifetime digests live in 256 shards as map[[32]byte]int64 (zero pointers for
//     GC), paired with a per-shard recent (24h window) map and dirty delta map.
//   - Snapshot caches the last computed counts for the same generation and
//     timestamp, and otherwise scans only the 24h recent map per shard (falling
//     back to clients only if asked for a historical timestamp before recentFloor).
//   - Flush drains only per-shard dirty deltas instead of copying the lifetime set.
//
// Reset generations: timestamps cannot order a reset against an observation,
// because the wall clock can step back. Every entry in the store file belongs
// to the file's reset_version. A process that finds a newer version drops all
// it collected under the older one, even what may have happened after the
// reset, since it cannot tell. That loses at most one sync interval, and a
// client that is still active is counted again. In memory, epoch does the same
// job for observations in flight across a reset.
const clientIdentityShardCount = 256

type clientIdentityShard struct {
	keysMu sync.Mutex
	keys   map[connect.Id]clientIdentityCacheEntry

	mu            sync.Mutex
	clients       map[[32]byte]int64
	recent        map[[32]byte]int64
	dirty         map[[32]byte]int64
	corrected     map[[32]byte]int64
	dirtyRevision map[[32]byte]uint64
	nextRevision  uint64
	recentFloor   int64
	epoch         uint64 // oldest observation epoch this shard accepts
	// While a Reset is writing the store, observations from stagingEpoch on are
	// also kept in staged, which replaces the shard if the reset succeeds.
	stagingEpoch uint64
	staged       map[[32]byte]int64
}

type clientIdentityPublished struct {
	generation uint64
	nowNano    int64
	counts     clientIdentityCounts
}

type clientIdentityTracker struct {
	flushMu sync.Mutex
	// promoteGate serializes a promotion from the pending flag through the
	// recording. A second caller that slipped in after the swap would find no
	// pending flag and return with the timestamps still unrecorded. It is a
	// channel, not a mutex, because testing/synctest does not treat a mutex
	// wait as durable: the regression test stops a promotion mid-flight and
	// needs the waiting caller to be a durable block.
	promoteGate     chan struct{}
	promoteTestHook func()
	path            string
	salt            [32]byte // immutable after load
	saltHex         string   // immutable after load
	sinceUnixNano   atomic.Int64
	resetVersion    atomic.Uint64
	epoch           atomic.Uint64
	generation      atomic.Uint64
	hasPendingCache atomic.Bool
	published       atomic.Pointer[clientIdentityPublished]
	shards          [clientIdentityShardCount]clientIdentityShard

	// Protected by flushMu: flush throttle state and hash of the last JSON
	// bytes loaded or written on disk.
	flushEvery   time.Duration
	lastFlush    time.Time
	lastDiskHash [32]byte
	hasDiskHash  bool
	// syncUncertain marks a write whose rename committed but whose directory
	// sync failed, so the next flush retries the sync instead of treating the
	// bytes as durable.
	syncUncertain bool
	hashBuf       [32 * 1024]byte
}

type clientIdentityCacheEntry struct {
	digest     [32]byte
	lastNano   int64
	latestNano int64
	epoch      uint64
}

type clientIdentityPending struct {
	digest [32]byte
	atNano int64
}

const (
	clientIdentityCacheLimit          = 16
	clientIdentityObservationInterval = time.Second
	clientIdentityFlushInterval       = 5 * time.Minute
	clientIdentitySyncInterval        = 10 * time.Second

	// clientIdentityClockSkew is how far a stored observation may sit ahead of
	// the clock before it is treated as the residue of a clock step back. A
	// stamp further ahead than this can never be real activity seen by this
	// process, and left alone it would keep a live client out of the rolling
	// windows until wall time caught up.
	clientIdentityClockSkew = time.Minute
)

// clientIdentityStampAhead reports whether storedNano is so far ahead of
// atNano that it must be stale rather than a real later observation.
func clientIdentityStampAhead(storedNano, atNano int64) bool {
	return storedNano-atNano > int64(clientIdentityClockSkew)
}

type clientIdentityData struct {
	Version      int                  `json:"version"`
	Salt         string               `json:"salt"`
	Since        time.Time            `json:"since"`
	ResetVersion uint64               `json:"reset_version"`
	Clients      map[string]time.Time `json:"clients"`
}

type parsedClientIdentityData struct {
	salt         [32]byte
	saltHex      string
	since        time.Time
	resetVersion uint64
	clients      map[[32]byte]int64
}

type clientIdentityCounts struct {
	Lifetime, Hour, Day int
	Since               time.Time
}

func freshClientIdentityData(now time.Time) (parsedClientIdentityData, error) {
	var salt [32]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return parsedClientIdentityData{}, err
	}
	return parsedClientIdentityData{
		salt:    salt,
		saltHex: hex.EncodeToString(salt[:]),
		since:   now.UTC(),
		clients: make(map[[32]byte]int64),
	}, nil
}

func parseClientIdentityBytes(b []byte) (parsedClientIdentityData, error) {
	var raw clientIdentityData
	if err := json.Unmarshal(b, &raw); err != nil {
		return parsedClientIdentityData{}, fmt.Errorf("client identity store: %w", err)
	}
	saltBytes, err := hex.DecodeString(raw.Salt)
	if err != nil || len(saltBytes) != 32 || raw.Version != 1 || raw.Clients == nil || raw.Since.IsZero() {
		return parsedClientIdentityData{}, fmt.Errorf("invalid client identity store")
	}
	var out parsedClientIdentityData
	copy(out.salt[:], saltBytes)
	out.saltHex = raw.Salt
	out.since = raw.Since.UTC()
	out.resetVersion = raw.ResetVersion
	out.clients = make(map[[32]byte]int64, len(raw.Clients))
	var digest [32]byte
	for key, at := range raw.Clients {
		if len(key) != sha256.Size*2 {
			return parsedClientIdentityData{}, fmt.Errorf("invalid client identity digest")
		}
		if _, err := hex.Decode(digest[:], []byte(key)); err != nil {
			return parsedClientIdentityData{}, fmt.Errorf("invalid client identity digest")
		}
		out.clients[digest] = at.UnixNano()
	}
	return out, nil
}

func readClientIdentityFile(path string) (parsedClientIdentityData, [32]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return parsedClientIdentityData{}, [32]byte{}, err
	}
	parsed, err := parseClientIdentityBytes(b)
	if err != nil {
		return parsedClientIdentityData{}, [32]byte{}, err
	}
	return parsed, sha256.Sum256(b), nil
}

// The sidecar is written before the store on reset. A newer sidecar invalidates
// every entry in an older store, including after an interrupted reset.
type clientIdentityGeneration struct {
	ResetVersion uint64    `json:"reset_version"`
	Since        time.Time `json:"since"`
}

func readClientIdentityGeneration(path string) (clientIdentityGeneration, error) {
	b, err := os.ReadFile(path + ".generation")
	if err != nil {
		return clientIdentityGeneration{}, err
	}
	var g clientIdentityGeneration
	if err = json.Unmarshal(b, &g); err != nil {
		return g, err
	}
	if g.ResetVersion == 0 || g.Since.IsZero() {
		return g, fmt.Errorf("invalid client identity generation")
	}
	return g, nil
}

func applyClientIdentityGeneration(d *parsedClientIdentityData, g clientIdentityGeneration) bool {
	if g.ResetVersion > d.resetVersion {
		d.resetVersion, d.since = g.ResetVersion, g.Since.UTC()
		clear(d.clients)
		return true
	}
	return false
}

func writeClientIdentityGeneration(path string, g clientIdentityGeneration) error {
	b, err := json.Marshal(g)
	if err != nil {
		return err
	}
	_, err = writeClientIdentityBytes(path+".generation", b)
	return err
}

func loadClientIdentityTracker(path string, now time.Time) (*clientIdentityTracker, error) {
	t := &clientIdentityTracker{
		path:        path,
		flushEvery:  clientIdentityFlushInterval,
		lastFlush:   now,
		promoteGate: make(chan struct{}, 1),
	}
	if path == "" {
		parsed, err := freshClientIdentityData(now)
		if err != nil {
			return nil, err
		}
		t.installInitial(parsed, now)
		return t, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	unlock, err := acquirePendingOverridesLock(path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	g, generationErr := readClientIdentityGeneration(path)
	if generationErr != nil && !os.IsNotExist(generationErr) {
		return nil, generationErr
	}
	parsed, hash, err := readClientIdentityFile(path)
	if os.IsNotExist(err) {
		parsed, err = freshClientIdentityData(now)
		if err == nil {
			if generationErr == nil {
				applyClientIdentityGeneration(&parsed, g)
			}
			hash, err = writeClientIdentityParsed(path, parsed)
		}
	} else if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			// A real read failure (permissions, I/O) is not corruption: moving
			// the file aside would lose data that is still there.
			return nil, err
		}
		// A corrupt store must not switch tracking off until the next
		// restart. Keep the bytes for diagnosis, say so once, and start over.
		corruptPath := path + ".corrupt"
		if renameErr := os.Rename(path, corruptPath); renameErr != nil {
			return nil, err
		}
		tlog("[clients] client identity store was corrupt; moved it to %s and started fresh\n", corruptPath)
		parsed, err = freshClientIdentityData(now)
		if err == nil {
			if generationErr == nil {
				applyClientIdentityGeneration(&parsed, g)
			}
			hash, err = writeClientIdentityParsed(path, parsed)
		}
	} else if generationErr == nil && applyClientIdentityGeneration(&parsed, g) {
		hash, err = writeClientIdentityParsed(path, parsed)
	}
	if err != nil {
		return nil, err
	}
	t.lastDiskHash = hash
	t.hasDiskHash = true
	t.installInitial(parsed, now)
	return t, nil
}

func (t *clientIdentityTracker) installInitial(parsed parsedClientIdentityData, now time.Time) {
	t.salt = parsed.salt
	t.saltHex = parsed.saltHex
	t.sinceUnixNano.Store(parsed.since.UnixNano())
	t.resetVersion.Store(parsed.resetVersion)
	recentFloor := now.Add(-24 * time.Hour).UnixNano()
	for i := range t.shards {
		t.shards[i].recentFloor = recentFloor
	}
	for digest, atNano := range parsed.clients {
		shard := &t.shards[digest[0]]
		if shard.clients == nil {
			shard.clients = make(map[[32]byte]int64)
		}
		shard.clients[digest] = atNano
		if atNano > recentFloor {
			if shard.recent == nil {
				shard.recent = make(map[[32]byte]int64)
			}
			shard.recent[digest] = atNano
		}
	}
}

func idCacheShardIndex(id connect.Id) byte {
	return id[0] ^ id[7] ^ id[15]
}

func (t *clientIdentityTracker) Observe(id connect.Id, at time.Time) {
	atNano := at.UnixNano()
	epoch := t.epoch.Load()
	idShard := &t.shards[idCacheShardIndex(id)]

	var evicted []clientIdentityPending
	idShard.keysMu.Lock()
	entry, ok := idShard.keys[id]
	// A stamp left far in the future by a clock step back is not evidence of
	// a later observation: it must be replaced by this one, or the client
	// stays out of the rolling windows until wall time catches up.
	stale := ok &&
		(clientIdentityStampAhead(entry.latestNano, atNano) || clientIdentityStampAhead(entry.lastNano, atNano))
	if ok && entry.epoch == epoch && !stale {
		if atNano <= entry.latestNano {
			idShard.keysMu.Unlock()
			return
		}
		if atNano-entry.lastNano < int64(clientIdentityObservationInterval) {
			entry.latestNano = atNano
			idShard.keys[id] = entry
			// A future stamp may have been imported from disk after this cache
			// entry was recorded. Correct it while holding keysMu so this live
			// observation is ordered against later observations for this ID.
			digestShard := &t.shards[entry.digest[0]]
			digestShard.mu.Lock()
			stored, exists := digestShard.clients[entry.digest]
			needsCorrection := exists && clientIdentityStampAhead(stored, atNano)
			digestShard.mu.Unlock()
			if needsCorrection {
				t.recordDigest(entry.digest, atNano, epoch, false, stored)
			}
			if !t.hasPendingCache.Load() {
				t.hasPendingCache.Store(true)
			}
			idShard.keysMu.Unlock()
			return
		}
	}
	var digest [32]byte
	if ok {
		digest = entry.digest
	} else {
		var buf [32 + len(id)]byte
		copy(buf[:32], t.salt[:])
		copy(buf[32:], id[:])
		digest = sha256.Sum256(buf[:])
		if idShard.keys == nil {
			idShard.keys = make(map[connect.Id]clientIdentityCacheEntry)
		} else if len(idShard.keys) >= clientIdentityCacheLimit {
			for _, old := range idShard.keys {
				if old.epoch == epoch && old.latestNano > old.lastNano {
					evicted = append(evicted, clientIdentityPending{
						digest: old.digest,
						atNano: old.latestNano,
					})
				}
			}
			clear(idShard.keys)
		}
		entry.digest = digest
	}
	if stale {
		entry.lastNano, entry.latestNano = atNano, atNano
		entry.epoch = epoch
	} else if entry.epoch != epoch || atNano > entry.lastNano {
		entry.lastNano = atNano
		if atNano > entry.latestNano {
			entry.latestNano = atNano
		}
		if entry.latestNano > entry.lastNano {
			t.hasPendingCache.Store(true)
		}
		entry.epoch = epoch
	}
	idShard.keys[id] = entry
	idShard.keysMu.Unlock()

	for _, item := range evicted {
		t.recordDigest(item.digest, item.atNano, epoch, true)
	}
	t.recordDigest(digest, atNano, epoch, false)
}

// recordDigest stores an observation that was made during epoch.
func (t *clientIdentityTracker) recordDigest(digest [32]byte, atNano int64, epoch uint64, promoted bool, expected ...int64) {
	shard := &t.shards[digest[0]]
	shard.mu.Lock()
	if epoch < shard.epoch {
		shard.mu.Unlock()
		return
	}
	if len(expected) != 0 {
		if current, ok := shard.clients[digest]; !ok || current != expected[0] {
			shard.mu.Unlock()
			return
		}
	}
	if shard.stagingEpoch != 0 && epoch >= shard.stagingEpoch {
		if shard.staged == nil {
			shard.staged = make(map[[32]byte]int64)
		}
		prev, ok := shard.staged[digest]
		if !ok || atNano > prev || (!promoted && clientIdentityStampAhead(prev, atNano)) {
			shard.staged[digest] = atNano
		}
	}
	if shard.clients == nil {
		shard.clients = make(map[[32]byte]int64)
	}
	prev, exists := shard.clients[digest]
	// A stamp far ahead of this observation is a clock step back, not a later
	// sighting: replace it so the client counts in the rolling windows again.
	stale := exists && !promoted && clientIdentityStampAhead(prev, atNano)
	if !exists || atNano > prev || stale {
		shard.clients[digest] = atNano
		if shard.dirty == nil {
			shard.dirty = make(map[[32]byte]int64)
		}
		shard.dirty[digest] = atNano
		if shard.dirtyRevision == nil {
			shard.dirtyRevision = make(map[[32]byte]uint64)
		}
		shard.nextRevision++
		shard.dirtyRevision[digest] = shard.nextRevision
		if stale {
			if shard.corrected == nil {
				shard.corrected = make(map[[32]byte]int64)
			}
			if _, ok := shard.corrected[digest]; !ok {
				shard.corrected[digest] = prev
			}
		}
		if atNano > shard.recentFloor {
			if shard.recent == nil {
				shard.recent = make(map[[32]byte]int64)
			}
			shard.recent[digest] = atNano
		} else if stale {
			// The corrected stamp is outside the window too, so the old
			// future entry must not linger there.
			delete(shard.recent, digest)
		}
		t.generation.Add(1)
	}
	shard.mu.Unlock()
}

func (t *clientIdentityTracker) promotePendingCache() {
	t.promoteGate <- struct{}{}
	defer func() { <-t.promoteGate }()
	if !t.hasPendingCache.Swap(false) {
		return
	}
	epoch := t.epoch.Load()
	var pending []clientIdentityPending
	for i := range t.shards {
		idShard := &t.shards[i]
		idShard.keysMu.Lock()
		for id, entry := range idShard.keys {
			if entry.epoch == epoch && entry.latestNano > entry.lastNano {
				pending = append(pending, clientIdentityPending{
					digest: entry.digest,
					atNano: entry.latestNano,
				})
				entry.lastNano = entry.latestNano
				idShard.keys[id] = entry
			}
		}
		idShard.keysMu.Unlock()
	}
	if len(pending) > 0 && t.promoteTestHook != nil {
		t.promoteTestHook()
	}
	for _, item := range pending {
		t.recordDigest(item.digest, item.atNano, epoch, true)
	}
}

func (t *clientIdentityTracker) Snapshot(now time.Time) clientIdentityCounts {
	t.promotePendingCache()
	nowNano := now.UnixNano()
	gen := t.generation.Load()
	if pub := t.published.Load(); pub != nil && pub.generation == gen && pub.nowNano == nowNano {
		return pub.counts
	}
	return t.computeAndPublishSnapshot(now, gen)
}

func (t *clientIdentityTracker) computeAndPublishSnapshot(now time.Time, gen uint64) clientIdentityCounts {
	nowNano := now.UnixNano()
	hourCutoff := now.Add(-time.Hour).UnixNano()
	dayCutoff := now.Add(-24 * time.Hour).UnixNano()
	out := clientIdentityCounts{Since: time.Unix(0, t.sinceUnixNano.Load()).UTC()}
	for i := range t.shards {
		shard := &t.shards[i]
		shard.mu.Lock()
		out.Lifetime += len(shard.clients)
		if dayCutoff >= shard.recentFloor {
			for key, at := range shard.recent {
				if at <= dayCutoff {
					delete(shard.recent, key)
					continue
				}
				if clientIdentityStampAhead(at, nowNano) {
					continue
				}
				out.Day++
				if at > hourCutoff {
					out.Hour++
				}
			}
			if dayCutoff > shard.recentFloor {
				shard.recentFloor = dayCutoff
			}
		} else {
			for _, at := range shard.clients {
				if clientIdentityStampAhead(at, nowNano) {
					continue
				}
				if at > dayCutoff {
					out.Day++
				}
				if at > hourCutoff {
					out.Hour++
				}
			}
		}
		shard.mu.Unlock()
	}
	if t.generation.Load() == gen {
		t.published.Store(&clientIdentityPublished{
			generation: gen,
			nowNano:    nowNano,
			counts:     out,
		})
	}
	return out
}

// collectDirty returns observations modified since the last successful flush.
// Only shards with pending dirty entries are copied.
type identityDirtySnapshot struct {
	at        int64
	revision  uint64
	corrected bool
	prior     int64
}

func (t *clientIdentityTracker) collectDirty() map[[32]byte]identityDirtySnapshot {
	t.promotePendingCache()
	var deltas map[[32]byte]identityDirtySnapshot
	for i := range t.shards {
		shard := &t.shards[i]
		shard.mu.Lock()
		if len(shard.dirty) > 0 {
			if deltas == nil {
				deltas = make(map[[32]byte]identityDirtySnapshot, len(shard.dirty))
			}
			for key, at := range shard.dirty {
				prior, corrected := shard.corrected[key]
				deltas[key] = identityDirtySnapshot{at, shard.dirtyRevision[key], corrected, prior}
			}
		}
		shard.mu.Unlock()
	}
	return deltas
}

func (t *clientIdentityTracker) clearFlushedDirty(deltas map[[32]byte]identityDirtySnapshot, committed map[[32]byte]int64, durable bool) {
	if len(deltas) == 0 {
		return
	}
	var byShard [clientIdentityShardCount][]struct {
		key      [32]byte
		at       int64
		revision uint64
	}
	for key, snapshot := range deltas {
		idx := key[0]
		byShard[idx] = append(byShard[idx], struct {
			key      [32]byte
			at       int64
			revision uint64
		}{key: key, at: snapshot.at, revision: snapshot.revision})
	}
	for i := range byShard {
		items := byShard[i]
		if len(items) == 0 {
			continue
		}
		shard := &t.shards[i]
		shard.mu.Lock()
		for _, item := range items {
			if cur, ok := shard.dirty[item.key]; ok && cur == item.at && shard.dirtyRevision[item.key] == item.revision {
				if durable {
					delete(shard.dirty, item.key)
					delete(shard.corrected, item.key)
					delete(shard.dirtyRevision, item.key)
				}
			} else if at, wrote := committed[item.key]; wrote {
				if _, corrected := shard.corrected[item.key]; corrected {
					shard.corrected[item.key] = at
				}
			}
		}
		shard.mu.Unlock()
	}
}

var clientIdentityStoreLockAttempt func()

func (t *clientIdentityTracker) Reset(now time.Time) error {
	t.flushMu.Lock()
	defer t.flushMu.Unlock()
	nowUTC := now.UTC()
	nowNano := nowUTC.UnixNano()
	nextResetVersion := t.resetVersion.Load() + 1

	// Keep throttled timestamps in case the reset fails.
	t.promotePendingCache()
	// Start the new epoch before the disk write, so activity during it is kept.
	// Staging is armed first: an observation that sees the new epoch must find it.
	next := t.epoch.Load() + 1
	t.setStaging(next)
	defer t.setStaging(0)
	t.epoch.Store(next)

	if t.path != "" {
		if hook := clientIdentityStoreLockAttempt; hook != nil {
			hook()
		}
		unlock, err := acquirePendingOverridesLock(t.path)
		if err != nil {
			return err
		}
		defer unlock()
		disk, _, err := readClientIdentityFile(t.path)
		if os.IsNotExist(err) {
			return fmt.Errorf("client identity store missing; cannot establish reset generation: %w", err)
		}
		if err != nil {
			return err
		}
		// A peer that quarantined a corrupt store rebuilt it under a new salt.
		// Clearing and rewriting that file here would report success and then
		// leave every later flush rejected by the salt check, so refuse before
		// touching it: this process holds an identity the new store cannot key.
		if disk.saltHex != t.saltHex {
			return fmt.Errorf("client identity store salt changed")
		}
		g, genErr := readClientIdentityGeneration(t.path)
		if genErr != nil && !os.IsNotExist(genErr) {
			return genErr
		}
		nextResetVersion = max(disk.resetVersion, t.resetVersion.Load(), g.ResetVersion) + 1
		if err := writeClientIdentityGeneration(t.path, clientIdentityGeneration{ResetVersion: nextResetVersion, Since: nowUTC}); err != nil {
			return err
		}
		disk.since = nowUTC
		disk.resetVersion = nextResetVersion
		// Everything already committed predates this reset.
		clear(disk.clients)
		hash, err := clientIdentityResetWrite(t.path, disk)
		if err != nil {
			// The generation sidecar is already durable. Finish the in-memory
			// reset so staged observations survive and the next flush can rebuild
			// the data file under the published generation.
			t.sinceUnixNano.Store(nowNano)
			t.resetVersion.Store(nextResetVersion)
			t.startShardEpoch(next)
			t.generation.Add(1)
			t.published.Store(nil)
			// The rename committed the cleared store; only its directory entry
			// is unflushed. Arm the sync retry the same way a flush does, or the
			// next flush finds no delta to merge and calls the bytes durable.
			var syncErr *clientIdentityDirectorySyncError
			if errors.As(err, &syncErr) {
				t.lastDiskHash = hash
				t.hasDiskHash = true
				t.syncUncertain = true
			} else {
				t.hasDiskHash = false
			}
			return err
		}
		t.lastDiskHash = hash
		t.hasDiskHash = true
	}
	t.sinceUnixNano.Store(nowNano)
	t.resetVersion.Store(nextResetVersion)
	t.startShardEpoch(next)
	t.generation.Add(1)
	t.published.Store(nil)
	return nil
}

// setStaging arms every shard to collect observations from epoch on, or
// disarms it when epoch is zero.
func (t *clientIdentityTracker) setStaging(epoch uint64) {
	for i := range t.shards {
		shard := &t.shards[i]
		shard.mu.Lock()
		shard.stagingEpoch = epoch
		shard.staged = nil
		shard.mu.Unlock()
	}
}

// startShardEpoch drops everything collected before epoch, keeping only what
// was staged for it; captured epochs reject delayed observations.
func (t *clientIdentityTracker) startShardEpoch(epoch uint64) {
	for i := range t.shards {
		shard := &t.shards[i]
		shard.mu.Lock()
		shard.epoch = epoch
		shard.clients = shard.staged
		shard.recent = maps.Clone(shard.staged)
		shard.dirty = maps.Clone(shard.staged)
		shard.corrected = nil
		shard.dirtyRevision = nil
		shard.recentFloor = math.MinInt64
		shard.stagingEpoch = 0
		shard.staged = nil
		shard.mu.Unlock()

		shard.keysMu.Lock()
		maps.DeleteFunc(shard.keys, func(_ connect.Id, entry clientIdentityCacheEntry) bool {
			return entry.epoch < epoch
		})
		shard.keysMu.Unlock()
	}
}

func hashClientIdentityFile(path string, buf []byte) ([32]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return [32]byte{}, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return [32]byte{}, err
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, nil
}

// MaybeFlush reconciles peer changes on disk immediately and persists local
// dirty observations only once flushEvery has elapsed. Returns true when this
// call rewrote the store file.
func (t *clientIdentityTracker) MaybeFlush(now time.Time) (bool, error) {
	t.flushMu.Lock()
	defer t.flushMu.Unlock()
	if t.path == "" {
		return false, nil
	}
	due := t.flushEvery <= 0 || t.lastFlush.IsZero() || now.Sub(t.lastFlush) >= t.flushEvery
	if !due {
		return false, t.reconcileFromDiskLocked()
	}
	return t.flushLocked(now)
}

func (t *clientIdentityTracker) Flush() error {
	t.flushMu.Lock()
	defer t.flushMu.Unlock()
	if t.path == "" {
		return nil
	}
	_, err := t.flushLocked(time.Now())
	return err
}

func compareClientResetGeneration(localVer, diskVer uint64, localSinceNano, diskSinceNano int64) (advanced bool, err error) {
	if localVer == 0 && diskVer == 0 {
		// Legacy files written before reset_version existed order resets by since.
		if localSinceNano > diskSinceNano {
			return false, fmt.Errorf("client identity store reset timestamp moved backwards")
		}
		return diskSinceNano > localSinceNano, nil
	}
	if diskVer < localVer {
		return false, fmt.Errorf("client identity store reset version moved backwards")
	}
	return diskVer > localVer, nil
}

func (t *clientIdentityTracker) reconcileFromDiskLocked() error {
	_, err := t.syncIdentityLocked(time.Now(), false)
	return err
}

func (t *clientIdentityTracker) flushLocked(now time.Time) (bool, error) {
	return t.syncIdentityLocked(now, true)
}

func (t *clientIdentityTracker) syncIdentityLocked(now time.Time, flush bool) (bool, error) {
	// A previous write renamed the store but could not flush the directory.
	// Nothing else would retry that: the bytes are already on disk, so no
	// delta is left to merge and the hash fast path would return success.
	// Finish the durability step first, and report it if it still fails.
	if t.syncUncertain {
		if err := clientIdentitySyncDir(filepath.Dir(t.path)); err != nil {
			return false, err
		}
		t.syncUncertain = false
	}
	var deltas map[[32]byte]identityDirtySnapshot
	if flush {
		deltas = t.collectDirty()
	}
	localSinceNano := t.sinceUnixNano.Load()
	localResetVersion := t.resetVersion.Load()

	// Avoid parsing the lifetime set on every polling interval when neither
	// the store nor the reset marker has changed.
	if len(deltas) == 0 && t.hasDiskHash {
		g, err := readClientIdentityGeneration(t.path)
		if err != nil && !os.IsNotExist(err) {
			return false, err
		}
		if g.ResetVersion <= localResetVersion {
			hash, hashErr := hashClientIdentityFile(t.path, t.hashBuf[:])
			if hashErr == nil && hash == t.lastDiskHash {
				if flush {
					t.lastFlush = now
				}
				return false, nil
			}
		}
	}

	unlock, err := acquirePendingOverridesLock(t.path)
	if err != nil {
		return false, err
	}
	defer unlock()

	g, genErr := readClientIdentityGeneration(t.path)
	if genErr != nil && !os.IsNotExist(genErr) {
		return false, genErr
	}
	raw, err := os.ReadFile(t.path)
	missing := os.IsNotExist(err)
	if err != nil && !missing {
		return false, err
	}
	var disk parsedClientIdentityData
	var diskHash [32]byte
	peerChanged := true
	rebuild := missing
	if !missing {
		diskHash = sha256.Sum256(raw)
		peerChanged = !t.hasDiskHash || diskHash != t.lastDiskHash
		disk, err = parseClientIdentityBytes(raw)
		if err != nil {
			rebuild = true
		}
	}
	if rebuild {
		if genErr != nil {
			return false, fmt.Errorf("client identity store unavailable; cannot establish reset generation: %w", genErr)
		}
		if _, err := compareClientResetGeneration(localResetVersion, g.ResetVersion, localSinceNano, g.Since.UnixNano()); err != nil {
			return false, err
		}
		if !missing {
			corruptPath := t.path + ".corrupt"
			if err := os.Rename(t.path, corruptPath); err != nil {
				return false, err
			}
			tlog("[clients] client identity store was corrupt; moved it to %s and rebuilt it\n", corruptPath)
		}
		disk = parsedClientIdentityData{salt: t.salt, saltHex: t.saltHex, since: g.Since.UTC(), resetVersion: g.ResetVersion, clients: make(map[[32]byte]int64)}
		if g.ResetVersion == localResetVersion {
			t.promotePendingCache()
			for i := range t.shards {
				shard := &t.shards[i]
				shard.mu.Lock()
				maps.Copy(disk.clients, shard.clients)
				shard.mu.Unlock()
			}
		}
	} else if genErr == nil && applyClientIdentityGeneration(&disk, g) {
		peerChanged = true
		rebuild = true
	}

	if disk.saltHex != t.saltHex {
		return false, fmt.Errorf("client identity store salt changed")
	}
	resetAdvanced, err := compareClientResetGeneration(localResetVersion, disk.resetVersion, localSinceNano, disk.since.UnixNano())
	if err != nil {
		return false, err
	}

	// The deltas were collected before this process learned of a newer reset.
	if resetAdvanced {
		clear(deltas)
	}
	diskModified := rebuild
	committed := make(map[[32]byte]int64)
	for digest, snapshot := range deltas {
		if prev, ok := disk.clients[digest]; !ok || snapshot.at > prev || (snapshot.corrected && prev == snapshot.prior) {
			disk.clients[digest] = snapshot.at
			committed[digest] = snapshot.at
			diskModified = true
		}
	}
	var writeErr error
	if diskModified {
		diskHash, writeErr = writeClientIdentityParsed(t.path, disk)
		var syncErr *clientIdentityDirectorySyncError
		if writeErr != nil && !errors.As(writeErr, &syncErr) {
			return false, writeErr
		}
		if syncErr != nil {
			// The rename committed these entries; only the directory entry is
			// unflushed. Remember it so the next flush retries the sync rather
			// than finding nothing new to merge and calling it durable.
			t.syncUncertain = true
		}
	}
	t.lastDiskHash = diskHash
	t.hasDiskHash = true
	if flush {
		t.lastFlush = now
	}
	t.clearFlushedDirty(deltas, committed, writeErr == nil)

	if peerChanged {
		t.reconcileShardsLocked(disk, resetAdvanced)
	}
	return diskModified, writeErr
}

func (t *clientIdentityTracker) reconcileShardsLocked(disk parsedClientIdentityData, resetAdvanced bool) {
	// Reconcile peer changes one shard at a time (at most 256 locks total),
	// preserving any observations received during disk I/O.
	if resetAdvanced {
		diskSinceNano := disk.since.UnixNano()
		t.sinceUnixNano.Store(diskSinceNano)
		t.resetVersion.Store(disk.resetVersion)
		next := t.epoch.Load() + 1
		t.setStaging(next)
		t.epoch.Store(next)
		t.startShardEpoch(next)
		t.setStaging(0)
	}
	var byShard [clientIdentityShardCount][]struct {
		key [32]byte
		at  int64
	}
	for digest, atNano := range disk.clients {
		idx := digest[0]
		byShard[idx] = append(byShard[idx], struct {
			key [32]byte
			at  int64
		}{key: digest, at: atNano})
	}
	reconciled := resetAdvanced
	for i := range t.shards {
		items := byShard[i]
		if len(items) == 0 {
			continue
		}
		shard := &t.shards[i]
		shard.mu.Lock()
		if shard.clients == nil {
			shard.clients = make(map[[32]byte]int64, len(items))
		}
		for _, item := range items {
			if prev, ok := shard.clients[item.key]; !ok || item.at > prev {
				shard.clients[item.key] = item.at
				if item.at > shard.recentFloor {
					if shard.recent == nil {
						shard.recent = make(map[[32]byte]int64)
					}
					shard.recent[item.key] = item.at
				}
				reconciled = true
			}
		}
		shard.mu.Unlock()
	}
	if reconciled {
		t.generation.Add(1)
		t.published.Store(nil)
	}
}

// clientIdentityResetWrite writes the data file during a reset. It stays
// overridable so a test can inject a failure before the rename without relying
// on directory permissions, which a privileged user (CAP_DAC_OVERRIDE) bypasses.
var clientIdentityResetWrite = writeClientIdentityParsed

func writeClientIdentityParsed(path string, parsed parsedClientIdentityData) ([32]byte, error) {
	wire := clientIdentityData{
		Version:      1,
		Salt:         parsed.saltHex,
		Since:        parsed.since.UTC(),
		ResetVersion: parsed.resetVersion,
		Clients:      make(map[string]time.Time, len(parsed.clients)),
	}
	var hexBuf [sha256.Size * 2]byte
	for digest, atNano := range parsed.clients {
		hex.Encode(hexBuf[:], digest[:])
		wire.Clients[string(hexBuf[:])] = time.Unix(0, atNano).UTC()
	}
	return writeClientIdentityData(path, wire)
}

func writeClientIdentityData(path string, data clientIdentityData) ([32]byte, error) {
	b, err := json.Marshal(data)
	if err != nil {
		return [32]byte{}, err
	}
	return writeClientIdentityBytes(path, b)
}

// clientIdentityDirectorySyncError marks a write whose rename committed but
// whose directory sync failed. The file is readable; only its directory entry
// may not be durable, so the flush retries just the sync instead of the write.
type clientIdentityDirectorySyncError struct{ err error }

func (e *clientIdentityDirectorySyncError) Error() string { return e.err.Error() }
func (e *clientIdentityDirectorySyncError) Unwrap() error { return e.err }

func writeClientIdentityBytes(path string, b []byte) ([32]byte, error) {
	dir := filepath.Dir(path)
	var err error
	if err = os.MkdirAll(dir, 0700); err != nil {
		return [32]byte{}, err
	}
	f, err := os.CreateTemp(dir, ".client-identities-*")
	if err != nil {
		return [32]byte{}, err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(b); err != nil {
		f.Close()
		return [32]byte{}, err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return [32]byte{}, err
	}
	if err = f.Close(); err != nil {
		return [32]byte{}, err
	}
	if err = os.Rename(name, path); err != nil {
		return [32]byte{}, err
	}
	if err = clientIdentitySyncDir(dir); err != nil {
		return sha256.Sum256(b), &clientIdentityDirectorySyncError{err}
	}
	return sha256.Sum256(b), nil
}

// clientIdentitySyncDir flushes the directory entry after a rename. It defers
// to durablesync so the missing directory flush on Windows is absorbed while
// real I/O failures still surface. The var stays overridable for tests.
var clientIdentitySyncDir = func(dir string) error {
	return durablesync.SyncDir(dir)
}
