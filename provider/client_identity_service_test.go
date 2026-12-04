package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// useClientIdentityTracker installs a fresh tracker for the test.
func useClientIdentityTracker(t *testing.T) *clientIdentityTracker {
	t.Helper()
	tracker := &clientIdentityTracker{}
	clientIdentityService.Lock()
	old := clientIdentityService.tracker
	clientIdentityService.tracker = tracker
	clientIdentityService.Unlock()
	t.Cleanup(func() {
		clientIdentityService.Lock()
		clientIdentityService.tracker = old
		clientIdentityService.Unlock()
	})
	return tracker
}

// useLifetimeStore points the provider at the store for the test.
func useLifetimeStore(t *testing.T, path string) {
	t.Helper()
	old := lifetimeStore
	lifetimeStore = loadLifetimeMetrics(path)
	t.Cleanup(func() { lifetimeStore = old })
}

// clientTotal is the client count the store holds.
func clientTotal(lm *lifetimeMetrics) uint64 {
	total, _ := lm.ClientTotal(0)
	return total
}

func TestUniqueClientSnapshotAndGuardedReset(t *testing.T) {
	useLifetimeStore(t, filepath.Join(t.TempDir(), "lifetime.json"))
	tracker := useClientIdentityTracker(t)
	now := time.Now()
	tracker.Observe(connect.Id{1}, now)
	tracker.Observe(connect.Id{1}, now)
	tracker.Observe(connect.Id{2}, now.Add(-2*time.Hour))
	if s := uniqueClientSnapshot(now); s == nil || s.Lifetime != 2 || s.Hour != 1 || s.Day != 2 {
		t.Fatalf("unexpected client counts: %+v", s)
	}
	lifetimeStore.CountClients(tracker.Found())
	lifetimeStore.CountClients(tracker.Found())
	if s := uniqueClientSnapshot(now); s.Lifetime != 2 {
		t.Fatalf("counting twice changed the lifetime count: %+v", s)
	}
	if got := handleControlRequest(globalControlState, controlRequest{Cmd: "reset_unique_clients"}); got.OK {
		t.Fatal("reset accepted without confirmation")
	}
	if s := uniqueClientSnapshot(now); s.Lifetime != 2 {
		t.Fatalf("unconfirmed reset changed the count: %+v", s)
	}
	if got := handleControlRequest(globalControlState, controlRequest{Cmd: "reset_unique_clients", Value: "RESET"}); !got.OK {
		t.Fatalf("confirmed reset failed: %+v", got)
	}
	if s := uniqueClientSnapshot(time.Now()); s.Lifetime != 0 || s.Hour != 0 || s.Day != 0 || s.Since.Before(now) {
		t.Fatalf("reset did not clear the counts: %+v", s)
	}
	tracker.Observe(connect.Id{1}, time.Now())
	if s := uniqueClientSnapshot(time.Now()); s.Lifetime != 1 || s.Hour != 1 {
		t.Fatalf("counts after the reset: %+v", s)
	}
}

// The service forgets the clients without a packet in the last day on each
// tick.
func TestClientIdentityServicePrunesOnTick(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	old := currentClientIdentityTracker()
	t.Cleanup(func() {
		connect.SetNATClientObserver(nil)
		clientIdentityService.Lock()
		clientIdentityService.tracker = old
		clientIdentityService.Unlock()
	})
	tracker := &clientIdentityTracker{}
	ctx, cancel := context.WithCancel(context.Background())
	ticks := make(chan time.Time)
	done := startClientIdentityServiceWithTracker(ctx, tracker, ticks)
	t.Cleanup(func() { cancel(); <-done })
	if currentClientIdentityTracker() != tracker {
		t.Fatal("the service did not install its tracker")
	}

	t0 := time.Unix(1_000_000, 0)
	tracker.Observe(connect.Id{1}, t0)
	tracker.Observe(connect.Id{2}, t0.Add(2*time.Hour))
	// The second send returns only after the first prune has finished.
	ticks <- t0.Add(25 * time.Hour)
	ticks <- t0.Add(25 * time.Hour)
	if held := heldClients(tracker); held != 1 || tracker.Found() != 2 {
		t.Fatalf("held=%d found=%d after the prune, want 1 and 2", held, tracker.Found())
	}
}

func TestResetCommandsRecordAuditEntries(t *testing.T) {
	dir := t.TempDir()
	useLifetimeStore(t, filepath.Join(dir, "lifetime.json"))
	useClientIdentityTracker(t)
	oldRing := globalAuditRing
	ring := &AuditRing{path: filepath.Join(dir, "audit.json")}
	globalAuditRing = ring
	t.Cleanup(func() { globalAuditRing = oldRing })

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

func TestPruneTestDoesNotTouchCallerHome(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".urnetwork")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "client_identities.json")
	if err := os.WriteFile(path, []byte("sentinel"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestPruneHomeHelper$")
	cmd.Env = append(os.Environ(), "PRUNE_TEST_HOME="+home)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("prune test: %v: %s", err, out)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("prune test removed caller's store: %v", err)
	}
}

func TestPruneHomeHelper(t *testing.T) {
	home := os.Getenv("PRUNE_TEST_HOME")
	if home == "" {
		t.Skip("helper subprocess")
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	TestClientIdentityServicePrunesOnTick(t)
}

func TestUniqueClientSnapshotDoesNotSpanReset(t *testing.T) {
	useLifetimeStore(t, filepath.Join(t.TempDir(), "lifetime.json"))
	tracker := useClientIdentityTracker(t)
	now := time.Unix(1000000, 0)
	tracker.Observe(connect.Id{1}, now)
	reset := false
	snap := uniqueClientSnapshotWithHook(now, func() {
		if !reset {
			reset = true
			if err := resetUniqueClients(); err != nil {
				t.Fatal(err)
			}
		}
	})
	if snap.Lifetime != 0 || snap.Hour != 0 || snap.Day != 0 {
		t.Fatalf("snapshot spans reset: %+v", snap)
	}
}
