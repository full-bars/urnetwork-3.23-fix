package main

import (
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/internal/durablesync"
)

// pr1097DigestWithSalt computes the digest a tracker keys id under for a given
// store salt, so a test can address one shard directly.
func pr1097DigestWithSalt(salt [32]byte, id connect.Id) [32]byte {
	var buf [32 + len(id)]byte
	copy(buf[:32], salt[:])
	copy(buf[32:], id[:])
	return sha256.Sum256(buf[:])
}

func pr1097Digest(tr *clientIdentityTracker, id connect.Id) [32]byte {
	return pr1097DigestWithSalt(tr.salt, id)
}

// pr1097ArmResetStaging takes the store lock Reset acquires after it has armed
// the staging window, and returns a function that waits until Reset has reached
// that lock. An observation made after the wait returns therefore lands inside
// the window, with no timing assumption about how long the reset takes.
func pr1097ArmResetStaging(t *testing.T, path string) (wait, release func()) {
	t.Helper()
	lock, err := acquirePendingOverridesLock(path)
	if err != nil {
		t.Fatal(err)
	}
	atLock := make(chan struct{}, 1)
	clientIdentityStoreLockAttempt = func() {
		select {
		case atLock <- struct{}{}:
		default:
		}
	}
	t.Cleanup(func() { clientIdentityStoreLockAttempt = nil })
	wait = func() {
		select {
		case <-atLock:
		case <-time.After(5 * time.Second):
			lock()
			t.Fatal("reset never reached the store lock")
		}
	}
	return wait, lock
}

// A peer that quarantined a corrupt store rebuilt it under a new salt. Reset
// would clear and rewrite that file and report success, while every later flush
// of this process is rejected by the salt check, so nothing it observes is ever
// persisted again. Reset must refuse before touching the replacement.
func TestClientIdentityResetRefusesReplacedStoreSalt(t *testing.T) {
	t0 := time.Unix(2000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "clients.json")
	tr, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	tr.Observe(connect.Id{1}, t0)
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}

	replacement, err := freshClientIdentityData(t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for replacement.saltHex == tr.saltHex {
		if replacement, err = freshClientIdentityData(t0.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	kept := connect.Id{9}
	replacement.clients[pr1097DigestWithSalt(replacement.salt, kept)] = t0.Add(time.Minute).UnixNano()
	if _, err := writeClientIdentityParsed(path, replacement); err != nil {
		t.Fatal(err)
	}

	err = tr.Reset(t0.Add(2 * time.Minute))
	if err == nil || !strings.Contains(err.Error(), "salt") {
		t.Fatalf("reset against a replacement store = %v, want a salt error", err)
	}
	disk, _, err := readClientIdentityFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if disk.saltHex != replacement.saltHex {
		t.Fatalf("store salt = %s, want the replacement's %s", disk.saltHex, replacement.saltHex)
	}
	if len(disk.clients) != 1 {
		t.Fatalf("store clients after the refused reset = %d, want the replacement's 1", len(disk.clients))
	}
	if got := tr.Snapshot(t0.Add(2 * time.Minute)).Lifetime; got != 1 {
		t.Fatalf("refused reset changed the in-memory lifetime count: %d, want 1", got)
	}
}

// A reset publishes its generation sidecar first. If the store write then
// fails, the generation is already durable, so abandoning the in-memory half
// throws away every observation made during the reset window: the next flush
// reads the published generation as a newer reset and clears them. A client
// seen during the attempt must survive it and reach the rebuilt store.
func TestClientIdentityResetKeepsStagedObservationsOnStoreWriteFailure(t *testing.T) {
	t0 := time.Unix(2000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "clients.json")
	tr, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	tr.Observe(connect.Id{1}, t0)
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}
	versionBefore := tr.resetVersion.Load()

	original := clientIdentitySyncDir
	syncCalls := 0
	clientIdentitySyncDir = func(dir string) error {
		syncCalls++
		if syncCalls == 2 {
			// Call one is the generation sidecar, which must land. Call two is
			// the store write this test fails.
			return errors.New("directory sync failed")
		}
		return original(dir)
	}
	t.Cleanup(func() { clientIdentitySyncDir = original })

	wait, release := pr1097ArmResetStaging(t, path)
	done := make(chan error, 1)
	go func() { done <- tr.Reset(t0.Add(time.Minute)) }()
	wait()
	during := connect.Id{2}
	tr.Observe(during, t0.Add(2*time.Second))
	release()

	err = <-done
	if err == nil {
		t.Fatal("reset with a failed store write returned no error")
	}
	if syncCalls != 2 {
		t.Fatalf("directory sync calls during the reset = %d, want the sidecar and the failed store write", syncCalls)
	}
	clientIdentitySyncDir = original
	if err := tr.Flush(); err != nil {
		t.Fatalf("flush after the failed reset: %v", err)
	}

	reloaded, err := loadClientIdentityTracker(path, t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	disk, _, err := readClientIdentityFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := disk.clients[pr1097Digest(reloaded, during)]; !ok {
		t.Fatal("the client observed during the failed reset never reached the store")
	}
	if got := reloaded.Snapshot(t0.Add(2 * time.Second)); got.Lifetime != 1 {
		t.Fatalf("after the failed reset: %+v, want the staged client only", got)
	}
	if got, want := tr.resetVersion.Load(), versionBefore+1; got != want {
		t.Fatalf("in-memory reset version = %d, want the published generation %d", got, want)
	}
	if got := reloaded.resetVersion.Load(); got != versionBefore+1 {
		t.Fatalf("reloaded reset version = %d, want the published generation %d", got, versionBefore+1)
	}
}

// A write whose rename commits but whose directory sync fails leaves the bytes
// readable but possibly not durable. Nothing else would retry that: the next
// flush finds no delta to merge and would report success without ever syncing
// the directory again.
func TestClientIdentityDirectorySyncFailureIsRetriedOnFlush(t *testing.T) {
	t0 := time.Unix(2000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "clients.json")
	tr, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}

	original := clientIdentitySyncDir
	syncCalls := 0
	failSync := true
	clientIdentitySyncDir = func(dir string) error {
		syncCalls++
		if failSync {
			return errors.New("directory sync failed")
		}
		return original(dir)
	}
	t.Cleanup(func() { clientIdentitySyncDir = original })

	tr.Observe(connect.Id{1}, t0)
	if _, err := tr.MaybeFlush(t0.Add(time.Hour)); err == nil {
		t.Fatal("flush with a failed directory sync returned no error")
	}
	if syncCalls != 1 {
		t.Fatalf("directory sync calls after the failed flush = %d, want 1", syncCalls)
	}

	if len(tr.collectDirty()) != 1 {
		t.Fatal("failed sync cleared dirty entries")
	}
	failSync = false
	// No new observation: the entries are already renamed into place, so the
	// durability step is the only work left.
	if _, err := tr.MaybeFlush(t0.Add(2 * time.Hour)); err != nil {
		t.Fatalf("retry flush: %v", err)
	}
	if len(tr.collectDirty()) != 0 {
		t.Fatal("durable retry retained dirty entries")
	}
	if syncCalls != 2 {
		t.Fatalf("directory sync calls after the retry flush = %d, want the failed sync and its retry", syncCalls)
	}
}

// The staging map exists to keep observations made during a reset. It must
// apply the same clock correction as the live map: a clock step back inside the
// window otherwise restores the future stamp when the reset completes, and the
// still-active client is excluded from every rolling window until wall time
// catches up.
func TestClientIdentityResetStagingAppliesClockCorrection(t *testing.T) {
	t0 := time.Unix(2000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "clients.json")
	tr, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	id := connect.Id{4}

	wait, release := pr1097ArmResetStaging(t, path)
	done := make(chan error, 1)
	go func() { done <- tr.Reset(t0) }()
	wait()
	tr.Observe(id, t0.Add(12*time.Hour))
	// The clock steps back six hours while the client stays active.
	back := t0.Add(6*time.Hour + time.Minute)
	tr.Observe(id, back)
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if got := tr.Snapshot(back.Add(time.Minute)); got.Hour != 1 || got.Day != 1 {
		t.Fatalf("after a clock step back inside the reset: %+v, want the client counted", got)
	}
}

// A throttled timestamp is promoted after the shard scan, so by then it is
// older than any sighting that arrived meanwhile. The clock-skew heuristic must
// not read that as a clock step back and replace the newer stored observation
// with the promoted older one.
func TestClientIdentityPromotionKeepsNewerStoredStamp(t *testing.T) {
	t0 := time.Unix(2000000, 0).UTC()
	tr, err := loadClientIdentityTracker("", t0)
	if err != nil {
		t.Fatal(err)
	}
	id := connect.Id{5}
	tr.Observe(id, t0)
	// Inside the throttle window: recorded as a pending timestamp only.
	tr.Observe(id, t0.Add(500*time.Millisecond))

	digest := pr1097Digest(tr, id)
	peer := t0.Add(10 * time.Minute)
	tr.reconcileShardsLocked(parsedClientIdentityData{clients: map[[32]byte]int64{digest: peer.UnixNano()}}, false)
	tr.promotePendingCache()

	shard := &tr.shards[digest[0]]
	shard.mu.Lock()
	stored := shard.clients[digest]
	shard.mu.Unlock()
	if stored != peer.UnixNano() {
		t.Fatalf("stored sighting = %s, want the newer %s", time.Unix(0, stored).UTC(), peer)
	}
}

// A clock correction lowers the stored stamp, so a merge that only writes when
// the new stamp is greater never persists it. A restart then restores the
// future stamp and leaves the client out of both rolling windows.
func TestClientIdentityClockCorrectionReachesDisk(t *testing.T) {
	t0 := time.Unix(2000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "clients.json")
	tr, err := loadClientIdentityTracker(path, t0.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	id := connect.Id{6}
	noon := t0.Add(12 * time.Hour)
	back := t0.Add(6 * time.Hour)
	tr.Observe(id, noon)
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}

	tr.Observe(id, back)
	if got := tr.Snapshot(back.Add(30 * time.Minute)); got.Hour != 1 {
		t.Fatalf("in memory after the clock step back: %+v, want the corrected stamp counted", got)
	}
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}

	reloaded, err := loadClientIdentityTracker(path, back)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot(back.Add(30 * time.Minute)); got.Hour != 1 || got.Day != 1 {
		t.Fatalf("after reload: %+v, want the corrected stamp counted", got)
	}
}

// The store's directory sync must go through the shared helper so the Windows
// directory-flush refusal is absorbed while real I/O failures still surface.
// The helper refuses a descriptor that is not a directory on every platform;
// the previous open-and-sync implementation accepted any file, so this pins the
// delegation the Windows fix depends on.
func TestClientIdentitySyncDirUsesDurablesync(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clients.json")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := clientIdentitySyncDir(path); !errors.Is(err, durablesync.ErrNotDirectory) {
		t.Fatalf("clientIdentitySyncDir on a file = %v, want durablesync.ErrNotDirectory", err)
	}
	if err := clientIdentitySyncDir(filepath.Dir(path)); err != nil {
		t.Fatalf("clientIdentitySyncDir on a directory: %v", err)
	}
}
