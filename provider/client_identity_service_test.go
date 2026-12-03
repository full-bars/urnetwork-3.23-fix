package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func TestUniqueClientSnapshotAndGuardedReset(t *testing.T) {
	now := time.Now()
	tracker, err := loadClientIdentityTracker(filepath.Join(t.TempDir(), "clients.json"), now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	clientIdentityService.Lock()
	old := clientIdentityService.tracker
	clientIdentityService.tracker = tracker
	clientIdentityService.Unlock()
	t.Cleanup(func() {
		clientIdentityService.Lock()
		clientIdentityService.tracker = old
		clientIdentityService.Unlock()
	})
	tracker.Observe(connect.Id{1}, now)
	tracker.Observe(connect.Id{1}, now)
	tracker.Observe(connect.Id{2}, now.Add(-2*time.Hour))
	s := uniqueClientSnapshot(now)
	if s == nil || s.Lifetime != 2 || s.Hour != 1 || s.Day != 2 {
		t.Fatalf("unexpected client counts: %+v", s)
	}
	if got := handleControlRequest(globalControlState, controlRequest{Cmd: "reset_unique_clients"}); got.OK {
		t.Fatal("reset accepted without confirmation")
	}
	if got := uniqueClientSnapshot(now); got.Lifetime != 2 {
		t.Fatalf("unconfirmed reset changed count: %+v", got)
	}
	if got := handleControlRequest(globalControlState, controlRequest{Cmd: "reset_unique_clients", Value: "RESET"}); !got.OK {
		t.Fatalf("confirmed reset failed: %+v", got)
	}
	if got := uniqueClientSnapshot(time.Now()); got.Lifetime != 0 {
		t.Fatalf("reset did not clear count: %+v", got)
	}
}

func TestClientIdentityServiceRespectsIntervalAndFlushesOnShutdown(t *testing.T) {
	t0 := time.Unix(2000000, 0).UTC()
	path := filepath.Join(t.TempDir(), "clients.json")
	tracker, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	clientIdentityService.Lock()
	oldTracker := clientIdentityService.tracker
	oldDone := clientIdentityService.done
	oldCancel := clientIdentityService.cancel
	clientIdentityService.Unlock()
	t.Cleanup(func() {
		connect.SetNATClientObserver(nil)
		clientIdentityService.Lock()
		clientIdentityService.tracker = oldTracker
		clientIdentityService.done = oldDone
		clientIdentityService.cancel = oldCancel
		clientIdentityService.Unlock()
	})

	ctx, cancel := context.WithCancel(context.Background())
	ticks := make(chan time.Time)
	done := startClientIdentityServiceWithTracker(ctx, tracker, ticks)
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("client identity service did not stop during cleanup")
		}
	})

	tracker.Observe(connect.Id{9}, t0.Add(10*time.Second))
	// Two short ticks inside the 5-minute flush window must not write disk.
	ticks <- t0.Add(10 * time.Second)
	ticks <- t0.Add(time.Minute)
	// Synchronize by sending one more tick before checking disk.
	ticks <- t0.Add(2 * time.Minute)

	reloaded, err := loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot(t0.Add(3 * time.Minute)).Lifetime; got != 0 {
		t.Fatalf("disk lifetime during interval = %d, want 0", got)
	}

	// Shutdown must force an immediate flush even before the interval elapses.
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("client identity service did not stop on cancel")
	}
	reloaded, err = loadClientIdentityTracker(path, t0)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot(t0.Add(3 * time.Minute)).Lifetime; got != 1 {
		t.Fatalf("disk lifetime after shutdown = %d, want 1", got)
	}
}

func TestResetCommandsRecordAuditEntries(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	tracker, err := loadClientIdentityTracker(filepath.Join(dir, "clients.json"), now)
	if err != nil {
		t.Fatal(err)
	}
	oldStore := lifetimeStore
	lifetimeStore = loadLifetimeMetrics(filepath.Join(dir, "lifetime.json"))
	clientIdentityService.Lock()
	oldTracker := clientIdentityService.tracker
	clientIdentityService.tracker = tracker
	clientIdentityService.Unlock()
	oldRing := globalAuditRing
	ring := &AuditRing{path: filepath.Join(dir, "audit.json")}
	globalAuditRing = ring
	t.Cleanup(func() {
		lifetimeStore = oldStore
		clientIdentityService.Lock()
		clientIdentityService.tracker = oldTracker
		clientIdentityService.Unlock()
		globalAuditRing = oldRing
	})

	if got := handleControlRequest(globalControlState, controlRequest{Cmd: "reset_lifetime_traffic", Value: "RESET"}); !got.OK {
		t.Fatalf("reset_lifetime_traffic failed: %+v", got)
	}
	if got := handleControlRequest(globalControlState, controlRequest{Cmd: "reset_unique_clients", Value: "RESET"}); !got.OK {
		t.Fatalf("reset_unique_clients failed: %+v", got)
	}

	entries, _ := ring.Entries(10, "")
	seen := map[string]bool{}
	for _, e := range entries {
		if e.OK {
			seen[e.Cmd] = true
		}
	}
	if !seen["reset_lifetime_traffic"] || !seen["reset_unique_clients"] {
		t.Fatalf("missing reset audit entries: %+v", entries)
	}
}

func TestClientIdentityResetDirectorySyncFailure(t *testing.T) {
	tracker, err := loadClientIdentityTracker(filepath.Join(t.TempDir(), "clients.json"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	expected := errors.New("directory sync failed")
	original := clientIdentitySyncDir
	clientIdentitySyncDir = func(string) error { return expected }
	t.Cleanup(func() { clientIdentitySyncDir = original })
	if err := tracker.Reset(time.Now()); !errors.Is(err, expected) {
		t.Fatalf("reset error = %v, want %v", err, expected)
	}
}
