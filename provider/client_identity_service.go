package main

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

var clientIdentityService struct {
	sync.RWMutex
	tracker *clientIdentityTracker
}

// startClientIdentityService starts before the provider accepts traffic.
func startClientIdentityService(ctx context.Context) {
	path := lifetimeMetricsPath()
	if path == "" {
		tlog("[clients] unique client tracking unavailable: no state directory\n")
		return
	}
	tracker, err := loadClientIdentityTracker(filepath.Join(filepath.Dir(path), "client_identities.json"), time.Now())
	if err != nil {
		tlog("[clients] unique client tracking unavailable: %v\n", err)
		return
	}
	clientIdentityService.Lock()
	clientIdentityService.tracker = tracker
	clientIdentityService.Unlock()
	connect.SetNATClientObserver(tracker.Observe)
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				flushClientIdentities()
			case <-ctx.Done():
				connect.SetNATClientObserver(nil)
				flushClientIdentities()
				return
			}
		}
	}()
}

func currentClientIdentityTracker() *clientIdentityTracker {
	clientIdentityService.RLock()
	defer clientIdentityService.RUnlock()
	return clientIdentityService.tracker
}

func uniqueClientSnapshot(now time.Time) *SnapshotUniqueClients {
	t := currentClientIdentityTracker()
	if t == nil {
		return nil
	}
	c := t.Snapshot(now)
	return &SnapshotUniqueClients{Lifetime: c.Lifetime, Hour: c.Hour, Day: c.Day, Since: c.Since}
}

func flushClientIdentities() {
	if t := currentClientIdentityTracker(); t != nil {
		if err := t.Flush(); err != nil {
			tlog("[clients] failed to save unique client history: %v\n", err)
		}
	}
}

func resetUniqueClients() error {
	t := currentClientIdentityTracker()
	if t == nil {
		return fmt.Errorf("unique client tracking unavailable")
	}
	return t.Reset(time.Now())
}
