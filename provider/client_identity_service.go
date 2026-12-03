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
	done    chan struct{}
	cancel  context.CancelFunc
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
	startClientIdentityServiceWithTracker(ctx, tracker, nil)
}

func startClientIdentityServiceWithTracker(ctx context.Context, tracker *clientIdentityTracker, ticks <-chan time.Time) chan struct{} {
	svcCtx, svcCancel := context.WithCancel(ctx)
	done := make(chan struct{})
	clientIdentityService.Lock()
	clientIdentityService.tracker = tracker
	clientIdentityService.done = done
	clientIdentityService.cancel = svcCancel
	clientIdentityService.Unlock()
	connect.SetNATClientObserver(tracker.Observe)
	go func() {
		defer close(done)
		defer svcCancel()
		var ticker *time.Ticker
		if ticks == nil {
			ticker = time.NewTicker(clientIdentitySyncInterval)
			defer ticker.Stop()
			ticks = ticker.C
		}
		for {
			select {
			case now := <-ticks:
				if now.IsZero() {
					now = time.Now()
				}
				maybeFlushClientIdentities(now)
			case <-svcCtx.Done():
				connect.SetNATClientObserver(nil)
				flushClientIdentities()
				return
			}
		}
	}()
	return done
}

func waitForClientIdentityService(timeout time.Duration) bool {
	clientIdentityService.RLock()
	cancel := clientIdentityService.cancel
	done := clientIdentityService.done
	clientIdentityService.RUnlock()
	if cancel != nil {
		cancel()
	}
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func maybeFlushClientIdentities(now time.Time) {
	if t := currentClientIdentityTracker(); t != nil {
		if _, err := t.MaybeFlush(now); err != nil {
			tlog("[clients] failed to save unique client history: %v\n", err)
		}
	}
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
