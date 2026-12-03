package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect"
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
const clientIdentityShardCount = 256

type clientIdentityShard struct {
	keysMu          sync.Mutex
	keys            map[connect.Id]clientIdentityCacheEntry
	keysResetCutoff int64

	mu          sync.Mutex
	clients     map[[32]byte]int64
	recent      map[[32]byte]int64
	dirty       map[[32]byte]int64
	recentFloor int64
	resetCutoff int64
}

type clientIdentityPublished struct {
	generation uint64
	nowNano    int64
	counts     clientIdentityCounts
}

type clientIdentityTracker struct {
	flushMu         sync.Mutex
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
	hashBuf      [32 * 1024]byte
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
	ResetVersion uint64               `json:"reset_version,omitempty"`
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

func loadClientIdentityTracker(path string, now time.Time) (*clientIdentityTracker, error) {
	t := &clientIdentityTracker{
		path:       path,
		flushEvery: clientIdentityFlushInterval,
		lastFlush:  now,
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
	parsed, hash, err := readClientIdentityFile(path)
	if os.IsNotExist(err) {
		parsed, err = freshClientIdentityData(now)
		if err == nil {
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
			hash, err = writeClientIdentityParsed(path, parsed)
		}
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
	resetCutoff := int64(math.MinInt64)
	if parsed.resetVersion > 0 {
		resetCutoff = parsed.since.UnixNano()
	}
	for i := range t.shards {
		t.shards[i].recentFloor = recentFloor
		t.shards[i].resetCutoff = resetCutoff
		t.shards[i].keysResetCutoff = resetCutoff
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
	if atNano <= idShard.keysResetCutoff {
		idShard.keysMu.Unlock()
		return
	}
	entry, ok := idShard.keys[id]
	// A stamp left far in the future by a clock step back is not evidence of
	// a later observation: it must be replaced by this one, or the client
	// stays out of the rolling windows until wall time catches up.
	stale := ok && entry.epoch == epoch &&
		(clientIdentityStampAhead(entry.latestNano, atNano) || clientIdentityStampAhead(entry.lastNano, atNano))
	if ok && entry.epoch == epoch && !stale {
		if atNano <= entry.latestNano {
			idShard.keysMu.Unlock()
			return
		}
		if atNano-entry.lastNano < int64(clientIdentityObservationInterval) {
			entry.latestNano = atNano
			idShard.keys[id] = entry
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
		if entry.epoch != epoch || atNano > entry.latestNano {
			entry.latestNano = atNano
		}
		entry.epoch = epoch
	}
	idShard.keys[id] = entry
	idShard.keysMu.Unlock()

	for _, item := range evicted {
		t.recordDigest(item.digest, item.atNano)
	}
	t.recordDigest(digest, atNano)
}

func (t *clientIdentityTracker) recordDigest(digest [32]byte, atNano int64) {
	shard := &t.shards[digest[0]]
	shard.mu.Lock()
	if atNano <= shard.resetCutoff {
		shard.mu.Unlock()
		return
	}
	if shard.clients == nil {
		shard.clients = make(map[[32]byte]int64)
	}
	prev, exists := shard.clients[digest]
	// A stamp far ahead of this observation is a clock step back, not a later
	// sighting: replace it so the client counts in the rolling windows again.
	stale := exists && clientIdentityStampAhead(prev, atNano)
	if !exists || atNano > prev || stale {
		shard.clients[digest] = atNano
		if shard.dirty == nil {
			shard.dirty = make(map[[32]byte]int64)
		}
		shard.dirty[digest] = atNano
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
	for _, item := range pending {
		t.recordDigest(item.digest, item.atNano)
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
func (t *clientIdentityTracker) collectDirty() map[[32]byte]int64 {
	t.promotePendingCache()
	var deltas map[[32]byte]int64
	for i := range t.shards {
		shard := &t.shards[i]
		shard.mu.Lock()
		if len(shard.dirty) > 0 {
			if deltas == nil {
				deltas = make(map[[32]byte]int64, len(shard.dirty))
			}
			for key, at := range shard.dirty {
				deltas[key] = at
			}
		}
		shard.mu.Unlock()
	}
	return deltas
}

func (t *clientIdentityTracker) clearFlushedDirty(deltas map[[32]byte]int64) {
	if len(deltas) == 0 {
		return
	}
	var byShard [clientIdentityShardCount][]struct {
		key [32]byte
		at  int64
	}
	for key, at := range deltas {
		idx := key[0]
		byShard[idx] = append(byShard[idx], struct {
			key [32]byte
			at  int64
		}{key: key, at: at})
	}
	for i := range byShard {
		items := byShard[i]
		if len(items) == 0 {
			continue
		}
		shard := &t.shards[i]
		shard.mu.Lock()
		for _, item := range items {
			if cur, ok := shard.dirty[item.key]; ok && cur <= item.at {
				delete(shard.dirty, item.key)
			}
		}
		shard.mu.Unlock()
	}
}

func (t *clientIdentityTracker) Reset(now time.Time) error {
	t.flushMu.Lock()
	defer t.flushMu.Unlock()
	nowUTC := now.UTC()
	nowNano := nowUTC.UnixNano()
	nextResetVersion := t.resetVersion.Load() + 1
	var keptFromDisk map[[32]byte]int64
	if t.path != "" {
		unlock, err := acquirePendingOverridesLock(t.path)
		if err != nil {
			return err
		}
		defer unlock()
		disk, _, err := readClientIdentityFile(t.path)
		if os.IsNotExist(err) {
			// Recreate a store removed at runtime from memory, with the same
			// salt, so the reset has a valid file to write and peers keep
			// comparable digests.
			disk = parsedClientIdentityData{
				salt:         t.salt,
				saltHex:      t.saltHex,
				since:        time.Unix(0, t.sinceUnixNano.Load()).UTC(),
				resetVersion: t.resetVersion.Load(),
				clients:      make(map[[32]byte]int64),
			}
			err = nil
		}
		if err != nil {
			return err
		}
		nextResetVersion = max(disk.resetVersion, t.resetVersion.Load()) + 1
		disk.since = nowUTC
		disk.resetVersion = nextResetVersion
		for digest, atNano := range disk.clients {
			// Keep only activity from after the reset point, and only within
			// the skew: anything further ahead is a clock step back, not a
			// client that survived the reset.
			if atNano <= nowNano || clientIdentityStampAhead(atNano, nowNano) {
				delete(disk.clients, digest)
			}
		}
		hash, err := writeClientIdentityParsed(t.path, disk)
		if err != nil {
			return err
		}
		t.lastDiskHash = hash
		t.hasDiskHash = true
		keptFromDisk = disk.clients
	}
	var byShard [clientIdentityShardCount][]struct {
		key [32]byte
		at  int64
	}
	for digest, atNano := range keptFromDisk {
		idx := digest[0]
		byShard[idx] = append(byShard[idx], struct {
			key [32]byte
			at  int64
		}{key: digest, at: atNano})
	}
	t.sinceUnixNano.Store(nowNano)
	t.resetVersion.Store(nextResetVersion)
	t.epoch.Add(1)
	for i := range t.shards {
		shard := &t.shards[i]
		shard.mu.Lock()
		shard.resetCutoff = nowNano
		for key, at := range shard.clients {
			if at <= nowNano || clientIdentityStampAhead(at, nowNano) {
				delete(shard.clients, key)
				delete(shard.recent, key)
				delete(shard.dirty, key)
			} else {
				if shard.dirty == nil {
					shard.dirty = make(map[[32]byte]int64)
				}
				shard.dirty[key] = at
				if shard.recent == nil {
					shard.recent = make(map[[32]byte]int64)
				}
				shard.recent[key] = at
			}
		}
		shard.recentFloor = math.MinInt64
		if items := byShard[i]; len(items) > 0 {
			if shard.clients == nil {
				shard.clients = make(map[[32]byte]int64, len(items))
			}
			for _, item := range items {
				if prev, ok := shard.clients[item.key]; !ok || item.at > prev {
					shard.clients[item.key] = item.at
					if shard.recent == nil {
						shard.recent = make(map[[32]byte]int64)
					}
					shard.recent[item.key] = item.at
				}
			}
		}
		shard.mu.Unlock()
	}
	var keptPending []clientIdentityPending
	for i := range t.shards {
		shard := &t.shards[i]
		shard.keysMu.Lock()
		shard.keysResetCutoff = nowNano
		for _, entry := range shard.keys {
			if entry.latestNano > entry.lastNano && entry.latestNano > nowNano && !clientIdentityStampAhead(entry.latestNano, nowNano) {
				keptPending = append(keptPending, clientIdentityPending{
					digest: entry.digest,
					atNano: entry.latestNano,
				})
			}
		}
		shard.keys = nil
		shard.keysMu.Unlock()
	}
	for _, item := range keptPending {
		t.recordDigest(item.digest, item.atNano)
	}
	t.generation.Add(1)
	t.published.Store(nil)
	return nil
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
		if t.hasDiskHash {
			diskHash, err := hashClientIdentityFile(t.path, t.hashBuf[:])
			if err != nil {
				if os.IsNotExist(err) {
					// The store was removed while the provider ran. Rebuild it
					// now instead of failing this flush and every later one.
					return t.flushLocked(now)
				}
				return false, err
			}
			if diskHash == t.lastDiskHash {
				return false, nil
			}
		}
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
	localSinceNano := t.sinceUnixNano.Load()
	localResetVersion := t.resetVersion.Load()

	unlock, err := acquirePendingOverridesLock(t.path)
	if err != nil {
		return err
	}
	defer unlock()

	raw, err := os.ReadFile(t.path)
	if err != nil {
		return err
	}
	diskHash := sha256.Sum256(raw)
	if t.hasDiskHash && diskHash == t.lastDiskHash {
		return nil
	}
	disk, err := parseClientIdentityBytes(raw)
	if err != nil {
		return err
	}
	if disk.saltHex != t.saltHex {
		return fmt.Errorf("client identity store salt changed")
	}
	diskSinceNano := disk.since.UnixNano()
	resetAdvanced, err := compareClientResetGeneration(localResetVersion, disk.resetVersion, localSinceNano, diskSinceNano)
	if err != nil {
		return err
	}
	t.lastDiskHash = diskHash
	t.hasDiskHash = true
	t.reconcileShardsLocked(disk, resetAdvanced)
	return nil
}

func (t *clientIdentityTracker) flushLocked(now time.Time) (bool, error) {
	deltas := t.collectDirty()
	localSinceNano := t.sinceUnixNano.Load()
	localResetVersion := t.resetVersion.Load()
	if len(deltas) == 0 && t.hasDiskHash {
		diskHash, err := hashClientIdentityFile(t.path, t.hashBuf[:])
		if err == nil && diskHash == t.lastDiskHash {
			t.lastFlush = now
			return false, nil
		}
	}

	unlock, err := acquirePendingOverridesLock(t.path)
	if err != nil {
		return false, err
	}
	defer unlock()

	raw, err := os.ReadFile(t.path)
	if os.IsNotExist(err) {
		// A store deleted at runtime (operator cleanup, a failed restore) is
		// rebuilt from memory, so a running provider keeps tracking instead of
		// failing every flush until the next restart.
		if err := t.rewriteFromMemoryLocked(); err != nil {
			return false, err
		}
		t.lastFlush = now
		t.clearFlushedDirty(deltas)
		return true, nil
	}
	if err != nil {
		return false, err
	}
	diskHash := sha256.Sum256(raw)
	peerChanged := !t.hasDiskHash || diskHash != t.lastDiskHash
	if len(deltas) == 0 && !peerChanged {
		t.lastFlush = now
		return false, nil
	}

	disk, err := parseClientIdentityBytes(raw)
	if err != nil {
		return false, err
	}
	if disk.saltHex != t.saltHex {
		return false, fmt.Errorf("client identity store salt changed")
	}
	diskSinceNano := disk.since.UnixNano()
	resetAdvanced, err := compareClientResetGeneration(localResetVersion, disk.resetVersion, localSinceNano, diskSinceNano)
	if err != nil {
		return false, err
	}

	diskModified := false
	for digest, atNano := range deltas {
		if resetAdvanced && atNano <= diskSinceNano {
			continue
		}
		if prev, ok := disk.clients[digest]; !ok || atNano > prev {
			disk.clients[digest] = atNano
			diskModified = true
		}
	}
	if diskModified {
		diskHash, err = writeClientIdentityParsed(t.path, disk)
		if err != nil {
			return false, err
		}
	}
	t.lastDiskHash = diskHash
	t.hasDiskHash = true
	t.lastFlush = now
	t.clearFlushedDirty(deltas)

	if peerChanged {
		t.reconcileShardsLocked(disk, resetAdvanced)
	}
	return diskModified, nil
}

// rewriteFromMemoryLocked writes the whole in-memory set back to a store file
// that has gone missing, keeping the salt so existing digests stay comparable.
// Caller holds flushMu and the store lock.
func (t *clientIdentityTracker) rewriteFromMemoryLocked() error {
	parsed := parsedClientIdentityData{
		salt:         t.salt,
		saltHex:      t.saltHex,
		since:        time.Unix(0, t.sinceUnixNano.Load()).UTC(),
		resetVersion: t.resetVersion.Load(),
		clients:      make(map[[32]byte]int64),
	}
	for i := range t.shards {
		shard := &t.shards[i]
		shard.mu.Lock()
		for digest, atNano := range shard.clients {
			parsed.clients[digest] = atNano
		}
		shard.mu.Unlock()
	}
	hash, err := writeClientIdentityParsed(t.path, parsed)
	if err != nil {
		return err
	}
	t.lastDiskHash, t.hasDiskHash = hash, true
	return nil
}

func (t *clientIdentityTracker) reconcileShardsLocked(disk parsedClientIdentityData, resetAdvanced bool) {
	// Reconcile peer changes one shard at a time (at most 256 locks total),
	// preserving any observations received during disk I/O.
	diskSinceNano := disk.since.UnixNano()
	if resetAdvanced {
		t.sinceUnixNano.Store(diskSinceNano)
		t.resetVersion.Store(disk.resetVersion)
		t.epoch.Add(1)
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
		if !resetAdvanced && len(items) == 0 {
			continue
		}
		shard := &t.shards[i]
		shard.mu.Lock()
		if resetAdvanced {
			shard.resetCutoff = diskSinceNano
			for key, at := range shard.clients {
				if at <= diskSinceNano {
					delete(shard.clients, key)
					delete(shard.recent, key)
					delete(shard.dirty, key)
				}
			}
			shard.recentFloor = math.MinInt64
		}
		if len(items) > 0 && shard.clients == nil {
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
	if resetAdvanced {
		var keptPending []clientIdentityPending
		for i := range t.shards {
			shard := &t.shards[i]
			shard.keysMu.Lock()
			shard.keysResetCutoff = diskSinceNano
			for _, entry := range shard.keys {
				if entry.latestNano > entry.lastNano && entry.latestNano > diskSinceNano {
					keptPending = append(keptPending, clientIdentityPending{
						digest: entry.digest,
						atNano: entry.latestNano,
					})
				}
			}
			shard.keys = nil
			shard.keysMu.Unlock()
		}
		for _, item := range keptPending {
			t.recordDigest(item.digest, item.atNano)
		}
	}
	if reconciled {
		t.generation.Add(1)
		t.published.Store(nil)
	}
}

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
	dir := filepath.Dir(path)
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
	return sha256.Sum256(b), nil
}
