package main

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestClientIdentityTrackerPersistenceAndReset(t *testing.T) {
	now := time.Unix(1000000, 0)
	path := filepath.Join(t.TempDir(), "identities.json")
	tr, err := loadClientIdentityTracker(path, now.Add(-48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	tr.Observe(connect.Id{1}, now.Add(-30*time.Minute))
	// A duplicate that arrives slightly out of order must not regress the last
	// observation. Further back than the clock skew, a stamp is treated as the
	// residue of a clock step back and replaced (TestClientIdentityClockStepBackCountsActiveClient).
	tr.Observe(connect.Id{1}, now.Add(-30*time.Minute-time.Second))
	tr.Observe(connect.Id{2}, now.Add(-2*time.Hour))
	tr.Observe(connect.Id{3}, now.Add(-25*time.Hour))
	if c := tr.Snapshot(now); c.Lifetime != 3 || c.Hour != 1 || c.Day != 2 {
		t.Fatalf("counts: %+v", c)
	}
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("permissions: %v", info.Mode())
	}
	reloaded, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.Observe(connect.Id{1}, now)
	if c := reloaded.Snapshot(now); c.Lifetime != 3 || c.Hour != 1 || c.Day != 2 {
		t.Fatalf("reloaded counts: %+v", c)
	}
	if err := reloaded.Reset(now); err != nil {
		t.Fatal(err)
	}
	if err := reloaded.Flush(); err != nil {
		t.Fatal(err)
	}
	reloaded, err = loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if c := reloaded.Snapshot(now); c.Lifetime != 0 || c.Hour != 0 || c.Day != 0 || !c.Since.Equal(now) {
		t.Fatalf("reset counts: %+v", c)
	}
}

func TestClientIdentityResetFailurePreservesHistory(t *testing.T) {
	now := time.Unix(1000000, 0)
	dir := t.TempDir()
	path := filepath.Join(dir, "identities.json")
	tr, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	tr.Observe(connect.Id{1}, now)
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}
	tr.path = dir // rename over a directory fails
	if err := tr.Reset(now.Add(time.Hour)); err == nil {
		t.Fatal("reset unexpectedly succeeded")
	}
	if got := tr.Snapshot(now); got.Lifetime != 1 || got.Hour != 1 || !got.Since.Equal(now) {
		t.Fatalf("history lost after failed reset: %+v", got)
	}
	tr.path = path
	loaded, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Snapshot(now); got.Lifetime != 1 {
		t.Fatalf("persisted history lost: %+v", got)
	}
}

func TestClientIdentityRepeatedActivityRefreshesWindow(t *testing.T) {
	now := time.Unix(1000000, 0)
	tr, err := loadClientIdentityTracker("", now)
	if err != nil {
		t.Fatal(err)
	}
	id := connect.Id{1}
	tr.Observe(id, now)
	tr.Observe(id, now.Add(2*time.Hour))
	if got := tr.Snapshot(now.Add(2 * time.Hour)); got.Lifetime != 1 || got.Hour != 1 || got.Day != 1 {
		t.Fatalf("activity: %+v", got)
	}
	if err := tr.Reset(now.Add(3 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	tr.Observe(id, now.Add(3*time.Hour+time.Second))
	if got := tr.Snapshot(now.Add(3*time.Hour + time.Second)); got.Lifetime != 1 {
		t.Fatalf("post-reset activity: %+v", got)
	}
}

func TestClientIdentityOverlappingProcessesMergeAndRespectReset(t *testing.T) {
	now := time.Unix(1000000, 0)
	path := filepath.Join(t.TempDir(), "clients.json")
	a, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	b, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	a.Observe(connect.Id{1}, now.Add(time.Minute))
	b.Observe(connect.Id{2}, now.Add(2*time.Minute))
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := b.Snapshot(now.Add(2 * time.Minute)); got.Lifetime != 2 {
		t.Fatalf("merge: %+v", got)
	}
	if err := b.Reset(now.Add(3 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	// a has not learned of the reset yet, so this flush adds nothing.
	a.Observe(connect.Id{3}, now.Add(4*time.Minute))
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := a.Snapshot(now.Add(4 * time.Minute)); got.Lifetime != 0 {
		t.Fatalf("stale process restored reset clients: %+v", got)
	}
	a.Observe(connect.Id{3}, now.Add(4*time.Minute))
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := a.Snapshot(now.Add(4 * time.Minute)); got.Lifetime != 1 {
		t.Fatalf("post-sync activity lost: %+v", got)
	}
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := b.Snapshot(now.Add(4 * time.Minute)); got.Lifetime != 1 {
		t.Fatalf("reset process did not see new activity: %+v", got)
	}
}

func TestClientIdentityObserveDoesNotWaitForDiskLock(t *testing.T) {
	now := time.Now()
	path := filepath.Join(t.TempDir(), "clients.json")
	tr, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := acquirePendingOverridesLock(path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- tr.Flush() }()
	// Observe must finish even while another process holds the store lock.
	observed := make(chan struct{})
	go func() { tr.Observe(connect.Id{1}, now.Add(time.Second)); close(observed) }()
	select {
	case <-observed:
	case <-time.After(time.Second):
		lock()
		t.Fatal("observer blocked by disk lock")
	}
	lock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := tr.Snapshot(now.Add(time.Second)); got.Lifetime != 1 {
		t.Fatalf("lost concurrent observation: %+v", got)
	}
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Snapshot(now.Add(time.Second)); got.Lifetime != 1 {
		t.Fatalf("concurrent observation not persisted: %+v", got)
	}
}

func TestClientIdentityCacheBoundAndThrottle(t *testing.T) {
	now := time.Now()
	tr, err := loadClientIdentityTracker("", now)
	if err != nil {
		t.Fatal(err)
	}
	id := connect.Id{1}
	tr.Observe(id, now)
	tr.Observe(id, now.Add(time.Millisecond))
	if got := tr.generation.Load(); got != 1 {
		t.Fatalf("unthrottled observation: %d", got)
	}
	const targetShard = byte(0)
	for i := 0; i < clientIdentityCacheLimit+1; i++ {
		var next connect.Id
		// Keep bytes 0, 7 and 15 fixed so idCacheShardIndex maps every ID into
		// targetShard and exercises shard-level eviction.
		next[1] = byte(i)
		next[2] = byte(i >> 8)
		next[3] = 2
		if got := idCacheShardIndex(next); got != targetShard {
			t.Fatalf("id %d landed in shard %d, want %d", i, got, targetShard)
		}
		tr.Observe(next, now)
	}
	if n := len(tr.shards[targetShard].keys); n > clientIdentityCacheLimit || n == 0 {
		t.Fatalf("target shard cache size = %d, want 1..%d", n, clientIdentityCacheLimit)
	}
	for i := range tr.shards {
		if len(tr.shards[i].keys) > clientIdentityCacheLimit {
			t.Fatal("cache exceeded shard limit")
		}
	}
	if got := tr.Snapshot(now).Lifetime; got != 1+clientIdentityCacheLimit+1 {
		t.Fatalf("lifetime after cache eviction = %d, want %d", got, 1+clientIdentityCacheLimit+1)
	}
}

func TestClientIdentityThrottlePreservesLatestTimestamp(t *testing.T) {
	t0 := time.Unix(2000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "clients.json")
	tr, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	id := connect.Id{1}
	tr.Observe(id, t0)
	tr.Observe(id, t0.Add(900*time.Millisecond))
	if got := tr.generation.Load(); got != 1 {
		t.Fatalf("throttled observation unexpectedly bumped generation: %d", got)
	}
	// An older timestamp arriving later must not regress the 900ms timestamp.
	tr.Observe(id, t0.Add(400*time.Millisecond))

	if got := tr.Snapshot(t0.Add(time.Hour + 500*time.Millisecond)); got.Hour != 1 || got.Day != 1 {
		t.Fatalf("at +1h500ms: got %+v, want Hour=1 Day=1", got)
	}
	if got := tr.Snapshot(t0.Add(time.Hour + 900*time.Millisecond)); got.Hour != 0 || got.Day != 1 {
		t.Fatalf("at +1h900ms: got %+v, want Hour=0 Day=1", got)
	}
	if got := tr.Snapshot(t0.Add(24*time.Hour + 500*time.Millisecond)); got.Hour != 0 || got.Day != 1 {
		t.Fatalf("at +24h500ms: got %+v, want Hour=0 Day=1", got)
	}
	if got := tr.Snapshot(t0.Add(24*time.Hour + 900*time.Millisecond)); got.Hour != 0 || got.Day != 0 {
		t.Fatalf("at +24h900ms: got %+v, want Hour=0 Day=0", got)
	}

	// Evicting a cache shard and flushing without an intervening Snapshot must
	// still persist the throttled 900ms timestamp.
	id2 := connect.Id{2}
	tr.Observe(id2, t0)
	tr.Observe(id2, t0.Add(900*time.Millisecond))
	for i := 0; i < clientIdentityCacheLimit+1; i++ {
		var filler connect.Id
		filler[0] = id2[0]
		filler[1] = byte(i + 1)
		filler[2] = 9
		tr.Observe(filler, t0)
	}
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot(t0.Add(time.Hour + 500*time.Millisecond)); got.Hour != 2 {
		t.Fatalf("reloaded at +1h500ms: got %+v, want Hour=2 (id and id2)", got)
	}
}

func BenchmarkClientIdentitySnapshot(b *testing.B) {
	now := time.Now()
	tr, err := loadClientIdentityTracker("", now)
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 100000; i++ {
		var id connect.Id
		id[0] = byte(i)
		id[1] = byte(i >> 8)
		id[2] = byte(i >> 16)
		tr.Observe(id, now)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.Snapshot(now)
	}
}

func BenchmarkClientIdentityCopy(b *testing.B) {
	now := time.Now()
	path := filepath.Join(b.TempDir(), "clients.json")
	tr, err := loadClientIdentityTracker(path, now)
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 100000; i++ {
		var id connect.Id
		id[0] = byte(i)
		id[1] = byte(i >> 8)
		id[2] = byte(i >> 16)
		tr.Observe(id, now)
	}
	if err := tr.Flush(); err != nil {
		b.Fatal(err)
	}
	// Simulate 16 active clients observed since last flush out of 100k lifetime.
	for i := 0; i < 16; i++ {
		var id connect.Id
		id[0] = byte(i)
		tr.Observe(id, now.Add(2*time.Second))
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = tr.collectDirty()
	}
}

func BenchmarkClientIdentityObserveHotPath(b *testing.B) {
	now := time.Now()
	tr, err := loadClientIdentityTracker("", now)
	if err != nil {
		b.Fatal(err)
	}
	var ids [256]connect.Id
	for i := range ids {
		ids[i][0] = byte(i)
		ids[i][15] = byte(i * 7)
		tr.Observe(ids[i], now)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		idx := 0
		for pb.Next() {
			tr.Observe(ids[idx&255], now)
			idx++
		}
	})
}

func BenchmarkClientIdentityObserveUnderLoad(b *testing.B) {
	now := time.Now()
	path := filepath.Join(b.TempDir(), "clients.json")
	tr, err := loadClientIdentityTracker(path, now.Add(-48*time.Hour))
	if err != nil {
		b.Fatal(err)
	}
	// Populate 100k historical clients (>24h ago) + 256 active clients.
	old := now.Add(-36 * time.Hour)
	for i := 0; i < 100000; i++ {
		var id connect.Id
		id[0] = byte(i)
		id[1] = byte(i >> 8)
		id[2] = byte(i >> 16)
		id[3] = 1
		tr.Observe(id, old)
	}
	var active [256]connect.Id
	for i := range active {
		active[i][0] = byte(i)
		active[i][15] = 9
		tr.Observe(active[i], now)
	}
	if err := tr.Flush(); err != nil {
		b.Fatal(err)
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := 0
		for {
			select {
			case <-stop:
				return
			default:
				_ = tr.Snapshot(now.Add(time.Duration(tick) * time.Millisecond))
				tick++
				if tick%20 == 0 {
					_ = tr.Flush()
				}
			}
		}
	}()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		idx := 0
		for pb.Next() {
			tr.Observe(active[idx&255], now)
			idx++
		}
	})
	b.StopTimer()
	close(stop)
	<-done
}

func BenchmarkClientIdentitySnapshot100kMixed(b *testing.B) {
	now := time.Now()
	tr, err := loadClientIdentityTracker("", now.Add(-48*time.Hour))
	if err != nil {
		b.Fatal(err)
	}
	old := now.Add(-36 * time.Hour)
	for i := 0; i < 99500; i++ {
		var id connect.Id
		id[0] = byte(i)
		id[1] = byte(i >> 8)
		id[2] = byte(i >> 16)
		id[3] = 1
		tr.Observe(id, old)
	}
	for i := 0; i < 500; i++ {
		var id connect.Id
		id[0] = byte(i)
		id[1] = byte(i >> 8)
		id[3] = 2
		tr.Observe(id, now.Add(-time.Duration(i)*time.Minute))
	}
	// Scan at one fixed instant: advancing the clock a second per iteration
	// expires the recent half of the population after a day, and a repeated
	// Snapshot would only answer from its result cache. Recompute directly so
	// every timed iteration walks the same 100k mixed set.
	gen := tr.generation.Load()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.computeAndPublishSnapshot(now, gen)
	}
}

func TestClientIdentityResetKeepsActivityDuringIO(t *testing.T) {
	now := time.Now()
	path := filepath.Join(t.TempDir(), "clients.json")
	tr, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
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
	done := make(chan error, 1)
	go func() { done <- tr.Reset(now.Add(time.Second)) }()
	select {
	case <-atLock:
	case <-time.After(time.Second):
		lock()
		t.Fatal("reset never reached the store lock")
	}
	tr.Observe(connect.Id{7}, now.Add(2*time.Second))
	lock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := tr.Snapshot(now.Add(2 * time.Second)); got.Lifetime != 1 {
		t.Fatalf("lost during reset: %+v", got)
	}
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := loadClientIdentityTracker(path, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot(now.Add(2 * time.Second)); got.Lifetime != 1 {
		t.Fatalf("lost on reload: %+v", got)
	}
}

// A peer entry committed before the reset took the store lock belongs to the
// old generation whatever its timestamp says. Only a peer that has learned the
// new reset version adds to the new one.
func TestClientIdentityResetKeepsOnlyPeerObservationsOfNewGeneration(t *testing.T) {
	t0 := time.Unix(2000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "clients.json")
	a, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	// Stamped after a's reset instant, but committed before the reset.
	b.Observe(connect.Id{1}, t0.Add(15*time.Second))
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := a.Reset(t0.Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := a.Snapshot(t0.Add(20 * time.Second)); got.Lifetime != 0 {
		t.Fatalf("pre-reset peer entry survived: %+v", got)
	}
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	b.Observe(connect.Id{2}, t0.Add(20*time.Second))
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	for name, tr := range map[string]*clientIdentityTracker{"reset": a, "peer": b} {
		if got := tr.Snapshot(t0.Add(20 * time.Second)); got.Lifetime != 1 {
			t.Fatalf("%s tracker: %+v, want Lifetime=1", name, got)
		}
	}
}

// A peer that has not learned the reset cannot restore anything it collected,
// even when the clock stepped back and its timestamps look newer than the reset.
func TestClientIdentityStalePeerDropsObservationsAfterClockStep(t *testing.T) {
	t0 := time.Unix(2000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "clients.json")
	a, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	b.Observe(connect.Id{1}, t0.Add(10*time.Minute))
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	// One unflushed entry and one throttled timestamp still in the cache.
	b.Observe(connect.Id{2}, t0.Add(10*time.Minute))
	b.Observe(connect.Id{2}, t0.Add(10*time.Minute+500*time.Millisecond))
	resetAt := t0.Add(5 * time.Minute)
	if err := a.Reset(resetAt); err != nil {
		t.Fatal(err)
	}
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := b.Snapshot(resetAt); got.Lifetime != 0 {
		t.Fatalf("stale peer kept pre-reset clients: %+v", got)
	}
	reloaded, err := loadClientIdentityTracker(path, resetAt)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot(resetAt); got.Lifetime != 0 {
		t.Fatalf("stale peer restored pre-reset clients: %+v", got)
	}
	// An active client is counted again once the peer knows the new version.
	b.Observe(connect.Id{2}, resetAt.Add(time.Second))
	if got := b.Snapshot(resetAt.Add(time.Second)); got.Lifetime != 1 {
		t.Fatalf("post-reset observation lost: %+v", got)
	}
}

// An observation that started before a reset must not land after it.
func TestClientIdentityInFlightObservationDoesNotOutliveReset(t *testing.T) {
	t0 := time.Unix(2000000, 0).UTC()
	tr, err := loadClientIdentityTracker("", t0)
	if err != nil {
		t.Fatal(err)
	}
	startedIn := tr.epoch.Load()
	resetAt := t0.Add(5 * time.Minute)
	if err := tr.Reset(resetAt); err != nil {
		t.Fatal(err)
	}
	tr.recordDigest([32]byte{1}, t0.Add(10*time.Minute).UnixNano(), startedIn, false)
	if got := tr.Snapshot(resetAt); got.Lifetime != 0 {
		t.Fatalf("in-flight pre-reset observation survived: %+v", got)
	}
}

func TestClientIdentityResetClockStepClearsExistingClient(t *testing.T) {
	t0 := time.Unix(2000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "clients.json")
	tr, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	tr.Observe(connect.Id{1}, t0.Add(10*time.Minute))
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}
	resetAt := t0.Add(9*time.Minute + 30*time.Second)
	if err := tr.Reset(resetAt); err != nil {
		t.Fatal(err)
	}
	if got := tr.Snapshot(resetAt); got.Lifetime != 0 {
		t.Fatalf("pre-reset client survived clock step: %+v", got)
	}
	tr.Observe(connect.Id{2}, resetAt.Add(time.Second))
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := loadClientIdentityTracker(path, resetAt)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot(resetAt.Add(time.Second)); got.Lifetime != 1 {
		t.Fatalf("post-reset observation lost: %+v", got)
	}
}

func TestClientIdentityResetVersionHandlesClockStepBack(t *testing.T) {
	t0 := time.Unix(2000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "clients.json")
	// Legacy store file without reset_version must load cleanly.
	legacy := map[string]any{
		"version": 1,
		"salt":    "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f",
		"since":   t0.Format(time.RFC3339Nano),
		"clients": map[string]string{},
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}

	a, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}

	// First reset at t0+10m; peer a observes it.
	t1 := t0.Add(10 * time.Minute)
	if err := b.Reset(t1); err != nil {
		t.Fatal(err)
	}
	if err := a.Flush(); err != nil {
		t.Fatalf("flush after first reset: %v", err)
	}

	// Wall clock steps backwards to t0+5m before second reset.
	t2 := t0.Add(5 * time.Minute)
	if err := b.Reset(t2); err != nil {
		t.Fatal(err)
	}
	if err := a.Flush(); err != nil {
		t.Fatalf("flush after backwards-clock reset failed: %v", err)
	}
	a.Observe(connect.Id{9}, t2.Add(time.Minute))
	if err := a.Flush(); err != nil {
		t.Fatalf("flush of post-reset observation failed: %v", err)
	}
	got := a.Snapshot(t2.Add(time.Minute))
	if got.Lifetime != 1 || !got.Since.Equal(t2) {
		t.Fatalf("after second reset: got %+v, want Lifetime=1 Since=%v", got, t2)
	}

	// Verify both since and reset_version are persisted on disk with version=1.
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(saved, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["version"] != float64(1) {
		t.Fatalf("version = %v, want 1", doc["version"])
	}
	if doc["since"] == nil || doc["since"] == "" {
		t.Fatalf("missing since in %s", string(saved))
	}
	if doc["reset_version"] != float64(2) {
		t.Fatalf("reset_version = %v, want 2", doc["reset_version"])
	}

	// Without a sidecar, a file whose reset_version moves backwards is rejected.
	if err := os.Remove(path + ".generation"); err != nil {
		t.Fatal(err)
	}
	doc["reset_version"] = 1
	stale, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, stale, 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.Flush(); err == nil {
		t.Fatal("expected error when reset_version moves backwards")
	}
}

func TestClientIdentitySnapshotPrunesRecentAndFallsBackForOlderNow(t *testing.T) {
	now := time.Unix(2000000, 0).UTC()
	tr, err := loadClientIdentityTracker("", now.Add(-72*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	tr.Observe(connect.Id{1}, now.Add(-48*time.Hour))
	tr.Observe(connect.Id{2}, now.Add(-30*time.Minute))
	if got := tr.Snapshot(now); got.Lifetime != 2 || got.Day != 1 || got.Hour != 1 {
		t.Fatalf("current snapshot = %+v", got)
	}
	// Querying an earlier point in time after recent pruning must fall back
	// to the full lifetime map and still report exact historical counts.
	past := now.Add(-47*time.Hour - 30*time.Minute)
	if got := tr.Snapshot(past); got.Lifetime != 2 || got.Day != 1 || got.Hour != 1 {
		t.Fatalf("historical snapshot = %+v", got)
	}
}

func TestClientIdentityMaybeFlushIntervalAndPeerSync(t *testing.T) {
	t0 := time.Unix(2000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "clients.json")
	tr, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	if tr.flushEvery != 5*time.Minute {
		t.Fatalf("default flushEvery = %v, want 5m", tr.flushEvery)
	}
	peer, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}

	// Local activity inside the 5m interval must not rewrite disk.
	tr.Observe(connect.Id{1}, t0.Add(10*time.Second))
	flushed, err := tr.MaybeFlush(t0.Add(10 * time.Second))
	if err != nil || flushed {
		t.Fatalf("MaybeFlush at +10s: flushed=%v err=%v, want false/nil", flushed, err)
	}
	flushed, err = tr.MaybeFlush(t0.Add(4*time.Minute + 50*time.Second))
	if err != nil || flushed {
		t.Fatalf("MaybeFlush at +4m50s: flushed=%v err=%v, want false/nil", flushed, err)
	}
	diskCheck, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	if got := diskCheck.Snapshot(t0.Add(5 * time.Minute)).Lifetime; got != 0 {
		t.Fatalf("disk lifetime before interval elapsed = %d, want 0", got)
	}

	// A peer flush on disk must be noticed on the short tick without rewriting local dirty entries yet.
	peer.Observe(connect.Id{2}, t0.Add(20*time.Second))
	if err := peer.Flush(); err != nil {
		t.Fatal(err)
	}
	flushed, err = tr.MaybeFlush(t0.Add(4*time.Minute + 55*time.Second))
	if err != nil || flushed {
		t.Fatalf("MaybeFlush after peer write: flushed=%v err=%v, want false/nil", flushed, err)
	}
	if got := tr.Snapshot(t0.Add(5 * time.Minute)).Lifetime; got != 2 {
		t.Fatalf("in-memory lifetime after peer sync = %d, want 2", got)
	}
	diskCheck, err = loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	if got := diskCheck.Snapshot(t0.Add(5 * time.Minute)).Lifetime; got != 1 {
		t.Fatalf("disk lifetime should still have only peer write = %d, want 1", got)
	}

	// Once 5m elapses, local dirty observations are written to disk.
	flushed, err = tr.MaybeFlush(t0.Add(5 * time.Minute))
	if err != nil || !flushed {
		t.Fatalf("MaybeFlush at +5m: flushed=%v err=%v, want true/nil", flushed, err)
	}
	diskCheck, err = loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	if got := diskCheck.Snapshot(t0.Add(6 * time.Minute)).Lifetime; got != 2 {
		t.Fatalf("disk lifetime after interval flush = %d, want 2", got)
	}

	// Forced Flush bypasses the interval.
	tr.Observe(connect.Id{3}, t0.Add(5*time.Minute+5*time.Second))
	if err := tr.Flush(); err != nil {
		t.Fatal(err)
	}
	diskCheck, err = loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	if got := diskCheck.Snapshot(t0.Add(6 * time.Minute)).Lifetime; got != 3 {
		t.Fatalf("disk lifetime after forced Flush = %d, want 3", got)
	}
}

func benchmarkTracker100k(b *testing.B) (*clientIdentityTracker, time.Time) {
	b.Helper()
	now := time.Now()
	tr, err := loadClientIdentityTracker(filepath.Join(b.TempDir(), "clients.json"), now.Add(-48*time.Hour))
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 100000; i++ {
		var id connect.Id
		id[0], id[1], id[2] = byte(i), byte(i>>8), byte(i>>16)
		tr.Observe(id, now)
	}
	if err := tr.Flush(); err != nil {
		b.Fatal(err)
	}
	return tr, now
}

func BenchmarkClientIdentityMaybeFlushSkipped100k(b *testing.B) {
	tr, now := benchmarkTracker100k(b)
	tr.Observe(connect.Id{1}, now.Add(2*time.Second))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		flushed, err := tr.MaybeFlush(tr.lastFlush.Add(10 * time.Second))
		if err != nil || flushed {
			b.Fatalf("flushed=%v err=%v", flushed, err)
		}
	}
}

func BenchmarkClientIdentityFlushOneDirty100k(b *testing.B) {
	tr, now := benchmarkTracker100k(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.Observe(connect.Id{1}, now.Add(time.Duration(i+1)*2*time.Second))
		if err := tr.Flush(); err != nil {
			b.Fatal(err)
		}
	}
}

func TestClientIdentityClockStepAfterResetAndPeerReconciliation(t *testing.T) {
	t0 := time.Unix(2000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "clients.json")
	a, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Reset(t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	a.Observe(connect.Id{1}, t0)
	if got := a.Snapshot(t0); got.Lifetime != 1 {
		t.Fatalf("local clock step: %+v", got)
	}
	if err := b.reconcileFromDiskLocked(); err != nil {
		t.Fatal(err)
	}
	b.Observe(connect.Id{2}, t0)
	if got := b.Snapshot(t0); got.Lifetime != 1 {
		t.Fatalf("peer clock step: %+v", got)
	}
}

func TestClientIdentityPeerReconciliationKeepsNewEpochObservation(t *testing.T) {
	now := time.Unix(2000000, 0).UTC()
	tr, err := loadClientIdentityTracker("", now)
	if err != nil {
		t.Fatal(err)
	}
	id := connect.Id{1}
	var buf [32 + len(id)]byte
	copy(buf[:32], tr.salt[:])
	copy(buf[32:], id[:])
	digest := sha256.Sum256(buf[:])
	for digest[0] == 0 {
		id[1]++
		copy(buf[32:], id[:])
		digest = sha256.Sum256(buf[:])
	}
	disk := parsedClientIdentityData{since: now.Add(time.Second), resetVersion: 1, clients: make(map[[32]byte]int64)}
	tr.shards[0].keysMu.Lock()
	done := make(chan struct{})
	go func() { tr.reconcileShardsLocked(disk, true); close(done) }()
	deadline := time.After(5 * time.Second)
	for tr.epoch.Load() == 0 {
		select {
		case <-deadline:
			tr.shards[0].keysMu.Unlock()
			<-done
			t.Fatal("epoch was not published")
		default:
			runtime.Gosched()
		}
	}
	tr.Observe(id, now.Add(2*time.Second))
	tr.shards[0].keysMu.Unlock()
	<-done
	if got := tr.Snapshot(now.Add(2 * time.Second)); got.Lifetime != 1 {
		t.Fatalf("new epoch observation lost: %+v", got)
	}
}
