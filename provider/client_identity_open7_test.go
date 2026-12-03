package main

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect"
)

func TestClientIdentityEpochKeepsLatestPending(t *testing.T) {
	now := time.Unix(1000, 0)
	tr, err := loadClientIdentityTracker("", now)
	if err != nil {
		t.Fatal(err)
	}
	id := connect.Id{7}
	tr.Observe(id, now.Add(18*time.Second+500*time.Millisecond))
	tr.Observe(id, now.Add(19*time.Second))
	tr.epoch.Add(1)
	tr.Observe(id, now.Add(15*time.Second))
	tr.promotePendingCache()
	digest := pr1097Digest(tr, id)
	shard := &tr.shards[digest[0]]
	shard.mu.Lock()
	got := shard.clients[digest]
	shard.mu.Unlock()
	if got != now.Add(19*time.Second).UnixNano() {
		t.Fatalf("latest = %v, want 19s", time.Unix(0, got))
	}
}

func TestClientIdentityPromotionWaitsForRecording(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Unix(1000, 0)
		tr, err := loadClientIdentityTracker("", now)
		if err != nil {
			t.Fatal(err)
		}
		id := connect.Id{8}
		tr.Observe(id, now)
		tr.Observe(id, now.Add(500*time.Millisecond))
		digest := pr1097Digest(tr, id)
		shard := &tr.shards[digest[0]]
		entered, release := make(chan struct{}), make(chan struct{})
		tr.promoteTestHook = func() { close(entered); <-release }
		done1 := make(chan struct{})
		go func() { tr.promotePendingCache(); close(done1) }()
		<-entered
		done2 := make(chan struct{})
		go func() { tr.promotePendingCache(); close(done2) }()
		synctest.Wait()
		select {
		case <-done2:
			close(release)
			<-done1
			t.Fatal("second promotion returned before recording")
		default:
		}
		close(release)
		<-done1
		<-done2
		shard.mu.Lock()
		got := shard.clients[digest]
		shard.mu.Unlock()
		if got != now.Add(500*time.Millisecond).UnixNano() {
			t.Fatal("pending timestamp lost")
		}
	})
}
