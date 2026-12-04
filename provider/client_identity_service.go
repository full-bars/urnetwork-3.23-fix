package main

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

// clientIdentityService holds the tracker that the NAT path reports clients to.
// The tracker keeps client IDs in memory only; the lifetime store saves the
// count.
var clientIdentityService struct {
	sync.RWMutex
	tracker *clientIdentityTracker
}

// clientIdentityPruneInterval is how often the tracker forgets the clients that
// had no packet in the last day.
const clientIdentityPruneInterval = time.Minute

// startClientIdentityService starts before the provider accepts traffic.
func startClientIdentityService(ctx context.Context) {
	startClientIdentityServiceWithTracker(ctx, &clientIdentityTracker{}, nil)
}

// startClientIdentityServiceWithTracker makes tracker the one the NAT path
// reports to, and prunes it on each tick until ctx ends. A nil ticks uses a
// ticker. The returned channel closes when the loop has stopped.
func startClientIdentityServiceWithTracker(ctx context.Context, tracker *clientIdentityTracker, ticks <-chan time.Time) chan struct{} {
	done := make(chan struct{})
	clientIdentityService.Lock()
	clientIdentityService.tracker = tracker
	clientIdentityService.Unlock()
	connect.SetNATClientObserver(tracker.Observe)
	go func() {
		defer close(done)
		if ticks == nil {
			ticker := time.NewTicker(clientIdentityPruneInterval)
			defer ticker.Stop()
			ticks = ticker.C
		}
		for {
			select {
			case now := <-ticks:
				if now.IsZero() {
					now = time.Now()
				}
				tracker.Prune(now)
			case <-ctx.Done():
				connect.SetNATClientObserver(nil)
				return
			}
		}
	}()
	return done
}

func currentClientIdentityTracker() *clientIdentityTracker {
	clientIdentityService.RLock()
	defer clientIdentityService.RUnlock()
	return clientIdentityService.tracker
}

// foundClients is how many clients this process has found, or zero when
// tracking is off.
func foundClients() uint64 {
	if t := currentClientIdentityTracker(); t != nil {
		return t.Found()
	}
	return 0
}

// uniqueClientSnapshot reports the client counts for the node snapshot, or nil
// when tracking is off.
func uniqueClientSnapshot(now time.Time) *SnapshotUniqueClients {
	t := currentClientIdentityTracker()
	if t == nil || lifetimeStore == nil {
		return nil
	}
	hour, day := t.Active(now)
	lifetime, since := lifetimeStore.ClientTotal(t.Found())
	return &SnapshotUniqueClients{Lifetime: int(lifetime), Hour: hour, Day: day, Since: since}
}

// resetUniqueClients saves a zero client count and makes the tracker forget
// every client, so the ones still active are counted again.
func resetUniqueClients() error {
	t := currentClientIdentityTracker()
	if t == nil || lifetimeStore == nil {
		return fmt.Errorf("unique client tracking unavailable")
	}
	return lifetimeStore.ResetClients(t.Reset)
}
