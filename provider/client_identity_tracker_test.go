package main

import (
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// heldClients is how many client IDs the tracker holds in memory.
func heldClients(tr *clientIdentityTracker) int {
	held := 0
	for i := range tr.shards {
		shard := &tr.shards[i]
		shard.stateLock.Lock()
		held += len(shard.clientIdLastPacketTimes)
		shard.stateLock.Unlock()
	}
	return held
}

func TestClientIdentityTrackerCountsWindows(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	tr := &clientIdentityTracker{}
	tr.Observe(connect.Id{1}, now.Add(-30*time.Minute))
	tr.Observe(connect.Id{1}, now.Add(-30*time.Minute-time.Second)) // a slightly late report must not move the last packet back
	tr.Observe(connect.Id{2}, now.Add(-2*time.Hour))
	tr.Observe(connect.Id{3}, now.Add(-25*time.Hour))
	if hour, _ := tr.Active(now.Add(30*time.Minute - 500*time.Millisecond)); hour != 1 {
		t.Fatalf("hour after delayed observation = %d, want 1", hour)
	}
	if hour, day := tr.Active(now); hour != 1 || day != 2 || tr.Found() != 3 {
		t.Fatalf("hour=%d day=%d found=%d, want 1 2 3", hour, day, tr.Found())
	}
	// A packet stamped just after the reading still counts as active.
	tr.Observe(connect.Id{4}, now.Add(time.Millisecond))
	if hour, day := tr.Active(now); hour != 2 || day != 3 {
		t.Fatalf("hour=%d day=%d, want 2 3", hour, day)
	}
	tr.Observe(connect.Id{2}, now)
	if hour, day := tr.Active(now); hour != 3 || day != 3 || tr.Found() != 4 {
		t.Fatalf("after activity hour=%d day=%d found=%d, want 3 3 4", hour, day, tr.Found())
	}
}

// Only clients of the last day are held, whatever the number served before.
func TestClientIdentityTrackerForgetsAfterADay(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	tr := &clientIdentityTracker{}
	for range 5000 {
		tr.Observe(connect.NewId(), now)
	}
	tr.Observe(connect.Id{9}, now.Add(time.Hour))
	tr.Prune(now.Add(24 * time.Hour))
	if held := heldClients(tr); held != 1 || tr.Found() != 5001 {
		t.Fatalf("held=%d found=%d, want 1 and 5001", held, tr.Found())
	}

	// Back after a day without traffic: counted again, pruned or not.
	tr.Observe(connect.Id{9}, now.Add(26*time.Hour))
	if tr.Found() != 5002 {
		t.Fatalf("found=%d, want 5002", tr.Found())
	}
}

func TestClientIdentityTrackerResetStartsOver(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	tr := &clientIdentityTracker{}
	tr.Observe(connect.Id{1}, now)
	tr.Observe(connect.Id{2}, now)
	if found := tr.Reset(); found != 2 {
		t.Fatalf("reset returned found=%d, want 2", found)
	}
	if hour, day := tr.Active(now); hour != 0 || day != 0 || heldClients(tr) != 0 || tr.Found() != 2 {
		t.Fatalf("after reset hour=%d day=%d held=%d found=%d, want 0 0 0 2", hour, day, heldClients(tr), tr.Found())
	}
	tr.Observe(connect.Id{1}, now.Add(time.Millisecond))
	if hour, _ := tr.Active(now.Add(time.Second)); hour != 1 || tr.Found() != 3 {
		t.Fatalf("after activity hour=%d found=%d, want 1 3", hour, tr.Found())
	}
}

// Many goroutines reporting the same clients find each client once.
func TestClientIdentityTrackerConcurrentObserve(t *testing.T) {
	const clients = 500
	now := time.Now()
	tr := &clientIdentityTracker{}
	ids := make([]connect.Id, clients)
	for i := range ids {
		ids[i] = connect.NewId()
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, id := range ids {
				tr.Observe(id, now)
				tr.Active(now)
			}
		}()
	}
	wg.Wait()
	if hour, day := tr.Active(now); hour != clients || day != clients || tr.Found() != clients {
		t.Fatalf("hour=%d day=%d found=%d, want %d each", hour, day, tr.Found(), clients)
	}
}

func BenchmarkClientIdentityObserveHotPath(b *testing.B) {
	now := time.Now()
	tr := &clientIdentityTracker{}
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

func BenchmarkClientIdentityActive100k(b *testing.B) {
	now := time.Now()
	tr := &clientIdentityTracker{}
	for range 100_000 {
		tr.Observe(connect.NewId(), now)
	}
	b.ResetTimer()
	for range b.N {
		tr.Active(now)
	}
}

func TestClientIdentityLatestPacketPreventsRediscovery(t *testing.T) {
	tr := &clientIdentityTracker{}
	now := time.Unix(1000000, 0)
	id := connect.Id{1}
	tr.Observe(id, now)
	tr.Observe(id, now.Add(900*time.Millisecond))
	tr.Prune(now.Add(24*time.Hour + 100*time.Millisecond))
	tr.Observe(id, now.Add(24*time.Hour+100*time.Millisecond))
	if got := tr.Found(); got != 1 {
		t.Fatalf("found=%d, want 1", got)
	}
}

func TestClientIdentityActiveDoesNotMixReset(t *testing.T) {
	tr := &clientIdentityTracker{}
	now := time.Now()
	var old, newID connect.Id
	old[len(old)-1] = 0
	newID[len(newID)-1] = 1
	tr.Observe(old, now)
	tr.activeShardHook = func(i int) {
		if i == 0 {
			tr.activeShardHook = nil
			tr.Reset()
			tr.Observe(newID, now)
		}
	}
	if h, d := tr.Active(now); h != 1 || d != 1 {
		t.Fatalf("active mixed reset generations: hour=%d day=%d, want 1, 1", h, d)
	}
}
