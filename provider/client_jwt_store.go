package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/durablesync"
)

// clientJWTStaleAfter is how long an entry for a proxy that is no longer
// configured is kept after it was last used or minted. It applies to URL-sourced
// proxies, whose addresses churn as dead entries get evicted and replaced. An
// entry whose proxy is still configured is never pruned, however old: the
// token lives about 30 days, so a prune by mint age deleted every identity just
// as the renewal path (provideAuth, "stored client JWT expired") could have
// renewed it with the same client_id.
const clientJWTStaleAfter = 90 * 24 * time.Hour

// clientJWTTouchInterval throttles the in-memory last-use stamp so reuse at
// startup does not rewrite the file. The stamp is persisted by the next flush.
const clientJWTTouchInterval = 24 * time.Hour

// clientJWTDirectKey is the store key of the native (direct slot) identity.
const clientJWTDirectKey = "direct"

// clientJWTMaxBackups is how many pre-restart snapshots to keep. Older
// backups are pruned automatically when a new snapshot is created.
const clientJWTMaxBackups = 10

// clientJWTSnapshotMinInterval is the minimum wall time between snapshots of
// the same content. This prevents a crash-looping provider from cycling
// through all backup slots with near-identical crash-loop snapshots and
// evicting the pre-incident state the operator would need for recovery.
const clientJWTSnapshotMinInterval = 5 * time.Minute

type clientJWTEntry struct {
	ByClientJWT string    `json:"by_client_jwt"`
	ClientID    string    `json:"client_id"`
	NetworkID   string    `json:"network_id"`
	MintedAt    time.Time `json:"minted_at"`
	// LastUsedAt is when the identity was last reused or renewed. Zero means
	// never stamped, and the entry then ages from MintedAt.
	LastUsedAt time.Time `json:"last_used_at,omitempty"`
}

// lastActive is the later of the mint and last-use times.
func (e clientJWTEntry) lastActive() time.Time {
	if e.LastUsedAt.After(e.MintedAt) {
		return e.LastUsedAt
	}
	return e.MintedAt
}

// clientJWTStore persists each proxy's minted client JWT across process
// restarts, keyed by proxy address (or "direct" for the native connection),
// so a restart reuses an existing client_id instead of minting a fresh one
// and resetting that identity's server-side reliability reputation.
type clientJWTStore struct {
	mu      sync.Mutex
	path    string
	loaded  bool
	loadErr error
	entries map[string]clientJWTEntry
	// flushes counts durable rewrites of the store file. Each one reads,
	// re-encodes and fsyncs the whole file, so callers that change many
	// entries at once must batch them into a single flush.
	flushes int
	// skipped counts flushes whose merged result was byte-identical to the
	// file already on disk, so nothing was written.
	skipped  int
	attempts int
	clock    func() time.Time
	// configured is the set of store keys whose proxy is still configured.
	// Nil until the first SetConfigured: with the set unknown nothing is
	// pruned. The direct key is always configured.
	configured map[string]struct{}
	pruneClock func() time.Time
}

// sameAs compares by value; MintedAt goes through Equal because a time read
// back from JSON carries no monotonic reading and so never == the original.
func (e clientJWTEntry) sameAs(o clientJWTEntry) bool {
	return e.ByClientJWT == o.ByClientJWT && e.ClientID == o.ClientID &&
		e.NetworkID == o.NetworkID && e.MintedAt.Equal(o.MintedAt) &&
		e.LastUsedAt.Equal(o.LastUsedAt)
}

// pruneTime is the time the stale check measures against. It reads the test
// hook when set and the wall clock otherwise, apart from clock, which the
// flush timing tests feed from a fixed sequence.
func (s *clientJWTStore) pruneTime() time.Time {
	if s.pruneClock != nil {
		return s.pruneClock()
	}
	return time.Now()
}

func (s *clientJWTStore) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

func newClientJWTStore(path string) *clientJWTStore {
	return &clientJWTStore{path: path, entries: map[string]clientJWTEntry{}}
}

// globalClientJWTStore is created lazily so init never panics on a missing
// HOME. The release binary must work for --version/--help and one-shot
// commands in a bare environment (root, no HOME set). When HOME is
// unavailable, the store degrades to an in-memory-only store: identity
// reuse is lost for that process, but the command still runs. Same
// semantics as the load-error path below.
// NOTE: no tlog here — package-var init runs before output plumbing is
// set up, so any stdout here would prepend to EVERY invocation's output
// and break callers that parse it (e.g. '--version 2>&1 | head -1').
var globalClientJWTStore = func() *clientJWTStore {
	home, err := os.UserHomeDir()
	if err != nil {
		return newClientJWTStore("")
	}
	return newClientJWTStore(filepath.Join(home, ".urnetwork", ".client_jwts.json"))
}()

// pruneStaleEntries returns a copy of entries without the ones that are both
// unconfigured and unused for clientJWTStaleAfter. Shared by loadLocked and
// flushLocked so a flush for one key can never resurrect entries that were
// already pruned in memory: flushLocked reloads the raw on-disk map (to merge
// concurrent writers, see its own comment) and, without re-applying this
// filter, would write every stale entry straight back to disk.
//
// configured is the set of keys whose proxy is still configured (parked, held,
// trimmed, capped and failing proxies all count). Those are never pruned. A nil
// configured means the set is not known yet, and then nothing is pruned.
func pruneStaleEntries(entries map[string]clientJWTEntry, configured map[string]struct{}, now time.Time) map[string]clientJWTEntry {
	pruned := make(map[string]clientJWTEntry, len(entries))
	for key, entry := range entries {
		if configured == nil || key == clientJWTDirectKey {
			pruned[key] = entry
			continue
		}
		if _, ok := configured[key]; ok {
			pruned[key] = entry
			continue
		}
		// A zero MintedAt means the entry predates this field: it came from a
		// store written before mint times were recorded, or from a caller that
		// only knows the credential. Do not call it stale. Dropping it would
		// discard every identity on the first start after an upgrade and force
		// a re-auth for every proxy.
		active := entry.lastActive()
		if active.IsZero() || now.Sub(active) < clientJWTStaleAfter {
			pruned[key] = entry
		}
	}
	return pruned
}

// proxySettingsStoreKeys lists the store keys of a set of proxies.
func proxySettingsStoreKeys(settings []*connect.ProxySettings) []string {
	keys := make([]string, 0, len(settings))
	for _, s := range settings {
		if s != nil {
			keys = append(keys, s.Key())
		}
	}
	return keys
}

// SetConfigured records which store keys are still configured, so prune keeps
// them however old. Callers pass every desired proxy, including parked, held,
// trimmed and capped ones. It does not prune or write by itself: the next
// load or flush applies it.
func (s *clientJWTStore) SetConfigured(keys []string) {
	set := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		set[k] = struct{}{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configured = set
}

// Touch stamps the entry as used now, in memory only, at most once per
// clientJWTTouchInterval. The next flush for any key persists it. It returns
// whether the stamp changed.
func (s *clientJWTStore) Touch(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	entry, ok := s.entries[key]
	if !ok {
		return false
	}
	now := s.now()
	if now.Sub(entry.LastUsedAt) < clientJWTTouchInterval {
		return false
	}
	entry.LastUsedAt = now
	s.entries[key] = entry
	return true
}

func (s *clientJWTStore) loadLocked() {
	if s.loaded {
		return
	}
	s.loaded = true
	s.loadErr = nil
	if s.path == "" {
		return
	}

	data, err := os.ReadFile(s.path)
	if err != nil {
		if !os.IsNotExist(err) {
			s.loadErr = err
		}
		return
	}

	var entries map[string]clientJWTEntry
	if err := json.Unmarshal(data, &entries); err != nil || entries == nil {
		s.loadErr = fmt.Errorf("saved client logins are unreadable")
		// Repeated reads of a damaged file must leave every good backup intact.
		path := s.path + ".corrupt"
		if prev, err := os.ReadFile(path); err != nil || !bytes.Equal(prev, data) {
			if err := atomicWriteFileSynced(path, data, 0600); err != nil {
				tlog("[jwt-store] could not save damaged login file: %v\n", err)
			}
		}
		tlog("⚠️ [jwt-store] corrupt %s, keeping file for recovery\n", s.path)
		return
	}

	// Snapshot pre-restart state before any prune or overwrite — if every
	// entry gets replaced during startup, the snapshot is the only copy of
	// the previous identity set the operator had before this restart.
	s.snapshotLocked(data, len(entries))

	pruned := pruneStaleEntries(entries, s.configured, s.pruneTime())
	s.entries = pruned

	// Log how many identities we're carrying forward — gives the operator a
	// quick signal at startup whether hot-restart will reuse (the goal) or
	// whether a restart will mint fresh (and why they should care).
	total := len(entries)
	kept := len(pruned)
	if total == 0 {
		tlog("🔥 [hot-restart] no stored client identities found; all proxies will mint fresh on first auth\n")
	} else if kept < total {
		importantLogf("🔥 [hot-restart] loaded %d stored identities (%d pruned: proxy no longer configured and unused for over 90d); carrying forward %d\n", total, total-kept, kept)
	} else {
		tlog("🔥 [hot-restart] loaded %d stored identities; carrying forward all %d\n", total, kept)
	}
}

// snapshotLocked writes a timestamped copy of the raw store bytes BEFORE any
// prune/overwrite, so a destructive restart (e.g. a code change that remints
// every client_id) leaves the operator a recoverable copy of the prior
// identity set. It is a no-op in in-memory-only mode. Dedup: if the most
// recent backup has identical content AND was written within
// clientJWTSnapshotMinInterval, we skip — this stops a crash-loop from
// cycling through all backup slots with near-identical snapshots and evicting
// the pre-incident state.
func (s *clientJWTStore) snapshotLocked(data []byte, count int) {
	if s.path == "" {
		return
	}
	dir := filepath.Dir(s.path)
	base := filepath.Base(s.path)

	// Dedup against the most recent backup.
	if entries, err := filepath.Glob(filepath.Join(dir, base+"-*.bak")); err == nil && len(entries) > 0 {
		sort.Strings(entries) // oldest first; last element is newest
		newest := entries[len(entries)-1]
		if prev, err := os.ReadFile(newest); err == nil {
			if bytes.Equal(prev, data) {
				// Identical content — only skip if it's recent enough that
				// this isn't the first snapshot after a long gap.
				if info, err := os.Stat(newest); err == nil {
					if time.Since(info.ModTime()) < clientJWTSnapshotMinInterval {
						return
					}
				}
			}
		}
	}

	ts := time.Now().UTC().Format("20060102T150405.000000Z")
	bak := filepath.Join(dir, fmt.Sprintf("%s-%s.bak", base, ts))
	// Atomically write via tmp+rename (same as flushLocked) so a crash
	// mid-write — the exact scenario clientJWTSnapshotMinInterval guards
	// against — can't leave a truncated backup behind.
	tmp := bak + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		tlog("⚠️ [jwt-store] snapshot to %s failed: %v\n", bak, err)
		return
	}
	if err := os.Rename(tmp, bak); err != nil {
		// Best-effort: drop the tmp half so it doesn't accumulate.
		_ = os.Remove(tmp)
		tlog("⚠️ [jwt-store] snapshot to %s failed: %v\n", bak, err)
		return
	}
	if count > 0 {
		tlog("📸 [jwt-store] snapshot saved to %s (%d entries)\n", bak, count)
	} else {
		tlog("📸 [jwt-store] snapshot saved to %s (empty store)\n", bak)
	}
	pruneOldBackupsLocked(dir, base)
}

// pruneOldBackupsLocked keeps only the newest clientJWTMaxBackups snapshots
// for the given store base name.
func pruneOldBackupsLocked(dir, base string) {
	entries, err := filepath.Glob(filepath.Join(dir, base+"-*.bak"))
	if err != nil || len(entries) <= clientJWTMaxBackups {
		return
	}
	sort.Strings(entries) // oldest first
	for _, old := range entries[:len(entries)-clientJWTMaxBackups] {
		if err := os.Remove(old); err != nil {
			tlog("⚠️ [jwt-store] failed to prune old backup %s: %v\n", old, err)
		}
	}
}

// login distinguishes a new slot from an unreadable store. Retry a failed
// load so an operator can restore the file while the provider is running.
func (s *clientJWTStore) login(key string) (clientJWTEntry, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		s.loaded = false
	}
	s.loadLocked()
	entry, ok := s.entries[key]
	return entry, ok, s.loadErr
}

// Get returns the stored entry. Callers validate its expiry.
func (s *clientJWTStore) Get(key string) (clientJWTEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	entry, ok := s.entries[key]
	return entry, ok
}

// Find resolves a user-typed key to a stored entry. An exact key wins. A bare
// proxy address also matches the credentialed identities at that address (their
// keys are address + "\x1f" + user, which an operator cannot be expected to
// type), so it resolves when exactly one identity lives there. It returns the
// resolved key and entry; with no match both are zero, and with several matches
// it returns them all (sorted) in candidates and no entry, so the caller can
// refuse rather than guess an identity.
func (s *clientJWTStore) Find(key string) (resolved string, entry clientJWTEntry, candidates []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	if e, ok := s.entries[key]; ok {
		return key, e, nil
	}
	prefix := key + "\x1f"
	for k := range s.entries {
		if strings.HasPrefix(k, prefix) {
			candidates = append(candidates, k)
		}
	}
	sort.Strings(candidates)
	if len(candidates) == 1 {
		return candidates[0], s.entries[candidates[0]], nil
	}
	return "", clientJWTEntry{}, candidates
}

// jwtStoreSite restricts attribution to known source files and never logs paths.
func jwtStoreSite(file string, line int) string {
	switch filepath.Base(file) {
	case "main.go", "renewal_watcher.go", "client_jwt_store.go":
		return fmt.Sprintf("%s:%d", filepath.Base(file), line)
	default:
		return "unknown"
	}
}

func jwtStoreCaller() string {
	_, file, line, ok := runtime.Caller(2)
	if !ok {
		return "unknown"
	}
	return jwtStoreSite(file, line)
}

// Put records entry for key and flushes the store to disk immediately.
func (s *clientJWTStore) Put(key string, entry clientJWTEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	s.entries[key] = entry
	return s.flushBatchAt(jwtStoreCaller(), "put", map[string]clientJWTEntry{key: entry}, nil)
}

// all returns a copy of every stored entry.
func (s *clientJWTStore) all() []clientJWTEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	entries := make([]clientJWTEntry, 0, len(s.entries))
	for _, entry := range s.entries {
		entries = append(entries, entry)
	}
	return entries
}

// AnyNetworkID scans loaded store entries and returns the unambiguous non-empty
// NetworkID found across all entries. If entries contain conflicting non-empty
// NetworkIDs, it returns "" to prevent selecting an arbitrary network identity.
func (s *clientJWTStore) AnyNetworkID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	var unambiguous string
	for _, entry := range s.entries {
		if entry.NetworkID != "" {
			if unambiguous == "" {
				unambiguous = entry.NetworkID
			} else if unambiguous != entry.NetworkID {
				// Conflicting network IDs present in store — ambiguous, return empty.
				return ""
			}
		}
	}
	return unambiguous
}

// Delete evicts key, if present, and flushes the store to disk immediately.
// Used when a reused client JWT turns out to be rejected server-side (e.g.
// the client_id was revoked) so the next mint attempt — this process's
// slow-retry loop, or the next restart — doesn't keep handing out the same
// poisoned identity.
func (s *clientJWTStore) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	if _, ok := s.entries[key]; !ok {
		return nil
	}
	delete(s.entries, key)
	return s.flushBatchAt(jwtStoreCaller(), "delete", nil, []string{key})
}

// flushBatchLocked applies a set of upserts and deletes to the durable store
// with ONE read-merge-write-fsync cycle. The cost of a flush scales with the
// whole store, not with the change, so changing N entries must cost one flush,
// never N: a node with thousands of saved logins spent minutes at startup
// rewriting a multi-megabyte file once per adopted entry.
func (s *clientJWTStore) flushBatchLocked(upserts map[string]clientJWTEntry, deletes []string) error {
	return s.flushBatchAt(jwtStoreCaller(), "batch", upserts, deletes)
}

func (s *clientJWTStore) flushBatchAt(site, op string, upserts map[string]clientJWTEntry, deletes []string) error {
	return s.flushChecked(site, op, upserts, deletes, nil)
}

// rotate writes a replacement only while the disk still holds the entry that
// was confirmed missing. existed reports whether that entry was on disk, so a
// damaged entry with an empty token can still be replaced. Callers re-read the
// disk token under the write lock before calling so a concurrent writer cannot
// be clobbered.
func (s *clientJWTStore) rotate(key, oldID, old string, existed bool, entry clientJWTEntry, current func() bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	return s.flushChecked(jwtStoreCaller(), "rotate", map[string]clientJWTEntry{key: entry}, nil, func(disk map[string]clientJWTEntry) bool {
		if !current() {
			return false
		}
		existing, ok := disk[key]
		if !existed {
			return !ok
		}
		return ok && existing.ClientID == oldID && existing.ByClientJWT == old && (existing.NetworkID == "" || existing.NetworkID == entry.NetworkID)
	})
}

// rotateSameIdentity persists a renewal of the same client ID. The token on
// disk may differ, or the entry may be missing after a failed save, but an
// entry for another client ID or network is never overwritten.
func (s *clientJWTStore) rotateSameIdentity(key string, entry clientJWTEntry, current func() bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	return s.flushChecked(jwtStoreCaller(), "renew", map[string]clientJWTEntry{key: entry}, nil, func(disk map[string]clientJWTEntry) bool {
		if !current() {
			return false
		}
		existing, ok := disk[key]
		if !ok {
			return true
		}
		if existing.ClientID != entry.ClientID {
			return false
		}
		return existing.NetworkID == "" || existing.NetworkID == entry.NetworkID
	})
}

// identityToken returns the saved token for key when the disk entry is absent
// or still names the same client ID and network. A missing entry returns an
// empty token with exists false and ok true. Any read or mismatch failure is
// ok false.
func (s *clientJWTStore) identityToken(key, id, network string) (string, bool, bool) {
	if s.path == "" {
		return "", false, true
	}
	unlock, err := acquireJWTStoreLock(s.path)
	if err != nil {
		return "", false, false
	}
	defer unlock()
	var disk map[string]clientJWTEntry
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, true
		}
		return "", false, false
	}
	if json.Unmarshal(data, &disk) != nil || disk == nil {
		return "", false, false
	}
	existing, ok := disk[key]
	if !ok {
		return "", false, true
	}
	if existing.ClientID != id || (existing.NetworkID != "" && existing.NetworkID != network) {
		return "", false, false
	}
	return existing.ByClientJWT, true, true
}

// matchesIdentity reports whether the durable entry for key names id and
// network. The token is not compared, so a same-ID renewal by another process
// does not hide the entry.
func (s *clientJWTStore) matchesIdentity(key, id, network string) bool {
	_, exists, ok := s.identityToken(key, id, network)
	return ok && exists
}

// errIdentityOwnershipChanged reports a refused write because the durable
// store no longer holds the entry this caller was allowed to change.
var errIdentityOwnershipChanged = errors.New("identity ownership changed")

func (s *clientJWTStore) flushChecked(site, op string, upserts map[string]clientJWTEntry, deletes []string, check func(map[string]clientJWTEntry) bool) error {
	// In-memory-only mode (HOME unavailable at init): nothing to persist.
	if s.path == "" {
		if s.entries == nil {
			s.entries = map[string]clientJWTEntry{}
		}
		if check != nil && !check(s.entries) {
			return errIdentityOwnershipChanged
		}
		for key, entry := range upserts {
			s.entries[key] = entry
		}
		for _, key := range deletes {
			delete(s.entries, key)
		}
		return nil
	}
	start := s.now()
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}

	// Acquire inter-process lock so a concurrent HotSwap candidate cannot
	// overwrite our flush with its stale in-memory map (F-9).
	release, err := acquireJWTStoreLock(s.path)
	if err != nil {
		return fmt.Errorf("acquire jwt store lock: %w", err)
	}
	defer release()

	// Reload the durable store now, under the lock, so any entries a
	// concurrent process wrote since we last loaded are preserved.
	merged := s.entries
	var diskBytes []byte
	var baseline map[string]clientJWTEntry
	if data, err := os.ReadFile(s.path); err == nil {
		var onDisk map[string]clientJWTEntry
		if jsonErr := json.Unmarshal(data, &onDisk); jsonErr == nil && onDisk != nil {
			merged = onDisk
			diskBytes = data
			baseline = make(map[string]clientJWTEntry, len(onDisk))
			for k, v := range onDisk {
				baseline[k] = v
			}
		} else {
			return fmt.Errorf("refusing to overwrite unreadable client logins")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if check != nil && !check(baseline) {
		return errIdentityOwnershipChanged
	}
	// Re-apply the same staleness filter loadLocked used at startup. Without
	// this, the raw on-disk reload above resurrects every entry that was
	// pruned in memory at load time: this flush is for an unrelated key, but
	// it writes the whole merged map, so skipping the filter here would
	// write the stale entries straight back to disk on the next flush of any
	// key, forever undoing the prune.
	// Carry in-memory last-use stamps over the on-disk copy of the same identity.
	for key, mem := range s.entries {
		if disk, ok := merged[key]; ok && disk.ClientID == mem.ClientID && mem.LastUsedAt.After(disk.LastUsedAt) {
			disk.LastUsedAt = mem.LastUsedAt
			merged[key] = disk
		}
	}
	mergedBeforePrune := len(merged)
	merged = pruneStaleEntries(merged, s.configured, s.pruneTime())
	if n := mergedBeforePrune - len(merged); n > 0 {
		importantLogf("[jwt-store] pruned %d stored identities (proxy no longer configured and unused for over 90d)\n", n)
	}

	for _, key := range deletes {
		delete(merged, key)
	}
	for key, entry := range upserts {
		merged[key] = entry
	}
	// Classify the actual before/after maps, including stale pruning. Replacement
	// takes precedence, followed by combined additions and removals.
	var added, replaced, removed int
	var hasExpiredReplacement bool
	for key, previous := range baseline {
		entry, ok := merged[key]
		if !ok {
			removed++
		} else if !previous.sameAs(entry) {
			replaced++
			if validateJWTExpiry(previous.ByClientJWT) != nil {
				hasExpiredReplacement = true
			}
		}
	}
	for key := range merged {
		if _, ok := baseline[key]; !ok {
			added++
		}
	}
	cause := "normalized"
	switch {
	case len(baseline) == 0 && len(merged) > 0:
		cause = "initial"
	case replaced > 0 && hasExpiredReplacement:
		cause = "expired"
	case replaced > 0:
		cause = "refreshed"
	case added > 0 && removed > 0:
		cause = "added_removed"
	case added > 0:
		cause = "added"
	case removed > 0:
		cause = "removed"
	}

	data, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		return err
	}

	if diskBytes != nil && bytes.Equal(data, diskBytes) {
		s.entries = merged
		s.skipped++
		tlog("client_jwt_store: skip write %d entries site=%s op=%s (identical content)\n", len(merged), site, op)
		return nil
	}
	s.attempts++

	// Use unpredictable temp file to prevent collisions with concurrent writers (F-9)
	tmpFile, err := os.CreateTemp(dir, ".client_jwts-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	tmpPath := tmpFile.Name()

	if _, err := tmpFile.Write(data); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmpFile.Chmod(0600); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}

	if check != nil && !check(baseline) {
		os.Remove(tmpPath)
		return errIdentityOwnershipChanged
	}
	if err := renameSynced(tmpPath, s.path); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := durablesync.SyncParent(s.path); err != nil {
		return err
	}
	s.entries = merged
	s.flushes++
	dur := s.now().Sub(start)
	if dur < 0 {
		dur = 0
	}
	tlog("client_jwt_store: save %d entries cause=%s replaced=%d duration=%dms attempts=%d completed=%d site=%s op=%s added=%d removed=%d\n", len(merged), cause, replaced, dur.Milliseconds(), s.attempts, s.flushes, site, op, added, removed)
	return nil
}

// jwtStoreKey is the client JWT store key for a proxy: its identity
// (ProxySettings.Key(): the address, or address+user for a credentialed proxy),
// or the "direct" sentinel when there is no proxy. Keying by bare address made
// two accounts at one gateway share a single saved login, so one account's
// revocation eviction deleted the other's and both read as warm from one slot.
func jwtStoreKey(s *connect.ProxySettings) string {
	if s == nil {
		return "direct"
	}
	return s.Key()
}

// AdoptLegacy moves login entries stored under the legacy bare-address key to
// the identity keys of the proxies now at that address. Same rule as the other
// identity stores: when several accounts share an address, exactly one (the
// lexicographically smallest key) inherits the legacy login and the rest mint
// fresh, so no account is handed an identity it did not earn. The legacy slot is
// then removed even if the winner already had a newer entry, so a login that was
// later evicted as revoked can never be resurrected from it. An unauthenticated
// proxy at the address legitimately owns the bare slot, so that address is left
// alone. Idempotent. adopted counts logins moved; split counts accounts that had
// to mint fresh because the address was shared.
func (s *clientJWTStore) AdoptLegacy(desired []*connect.ProxySettings) (adopted, split int) {
	keysByAddress := map[string][]string{}
	for _, d := range desired {
		keysByAddress[d.Address] = append(keysByAddress[d.Address], d.Key())
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	addresses := make([]string, 0, len(keysByAddress))
	for address := range keysByAddress {
		addresses = append(addresses, address)
	}
	sort.Strings(addresses)
	upserts := map[string]clientJWTEntry{}
	var deletes []string
	for _, address := range addresses {
		keys := keysByAddress[address]
		legacy, ok := s.entries[address]
		if !ok {
			continue
		}
		ownedByUnauthenticated := false
		for _, k := range keys {
			if k == address {
				ownedByUnauthenticated = true
			}
		}
		if ownedByUnauthenticated {
			continue
		}
		sort.Strings(keys)
		winner := keys[0]
		if _, has := s.entries[winner]; !has {
			s.entries[winner] = legacy
			upserts[winner] = legacy
			adopted++
			split += len(keys) - 1
		}
		delete(s.entries, address)
		deletes = append(deletes, address)
	}
	// One flush for the whole adoption, however many logins moved.
	if len(upserts) > 0 || len(deletes) > 0 {
		if err := s.flushBatchLocked(upserts, deletes); err != nil {
			tlog("⚠️ [jwt-store] failed to persist %d adopted logins (%d legacy slots dropped): %v\n", len(upserts), len(deletes), err)
		}
	}
	return adopted, split
}

// Count returns how many identities the store holds.
func (s *clientJWTStore) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	return len(s.entries)
}

// repairLogin fixes a damaged client ID only if the original entry is unchanged.
func (s *clientJWTStore) repairLogin(key string, original, next clientJWTEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flushChecked(jwtStoreCaller(), "repair", map[string]clientJWTEntry{key: next}, nil, func(disk map[string]clientJWTEntry) bool {
		e, ok := disk[key]
		return ok && e.sameAs(original)
	})
}
