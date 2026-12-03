package main

import (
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
