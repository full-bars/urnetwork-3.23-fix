package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
//
// It also deletes the client store that earlier builds kept, at the start and
// on each tick: a hot swap from such a build can write the store again while
// the old process drains.
func startClientIdentityServiceWithTracker(ctx context.Context, tracker *clientIdentityTracker, ticks <-chan time.Time) chan struct{} {
	dir := ""
	if path := lifetimeMetricsPath(); path != "" {
		dir = filepath.Dir(path)
	}
	failureLogged := false
	removeOldStore := func() {
		if dir == "" {
			return
		}
		removed, err := removeClientIdentityStore(dir)
		if removed {
			tlog("[clients] removed client_identities.json: this build keeps no record of single clients on disk\n")
		}
		if err != nil && !failureLogged {
			failureLogged = true
			tlog("[clients] could not remove the client_identities.json store an earlier build kept: %v\n", err)
		}
	}
	removeOldStore()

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
				removeOldStore()
			case <-ctx.Done():
				connect.SetNATClientObserver(nil)
				return
			}
		}
	}()
	return done
}

// currentClientIdentityTracker returns the tracker the NAT path reports to, or
// nil before the service starts.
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
	return uniqueClientSnapshotWithHook(now, nil)
}

func uniqueClientSnapshotWithHook(now time.Time, afterActive func()) *SnapshotUniqueClients {
	t := currentClientIdentityTracker()
	if t == nil || lifetimeStore == nil {
		return nil
	}
	for {
		generation := t.resetGeneration.Load()
		hour, day := t.Active(now)
		if afterActive != nil {
			afterActive()
		}
		lifetime, since := lifetimeStore.ClientTotal(t.Found())
		if generation == t.resetGeneration.Load() {
			return &SnapshotUniqueClients{Lifetime: int(lifetime), Hour: hour, Day: day, Since: since}
		}
	}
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

// clientIdentityStoreNames are the files of the client store that earlier
// builds kept in the state directory: a hashed id and a last packet time for
// every client, a reset marker, a copy of a damaged store, and a lock file.
var clientIdentityStoreNames = []string{
	"client_identities.json",
	"client_identities.json.generation",
	"client_identities.json.corrupt",
}

// removeClientIdentityStore deletes the files of the old client store in dir,
// with any temporary file a crash left behind. It reports whether it removed
// anything, and the first error other than a missing file.
func removeClientIdentityStore(dir string) (removed bool, err error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var paths []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if name := entry.Name(); strings.HasPrefix(name, ".client-identities-") || slices.Contains(clientIdentityStoreNames, name) {
			paths = append(paths, filepath.Join(dir, name))
		}
	}
	if len(paths) == 0 {
		return false, nil // nothing to remove, so leave no lock file behind
	}
	release, err := tryClientIdentityCleanupLock(filepath.Join(dir, "client_identities.json"))
	if err != nil || release == nil {
		return false, err
	}
	defer release()
	for _, path := range paths {
		switch removeErr := os.Remove(path); {
		case removeErr == nil:
			removed = true
		case errors.Is(removeErr, fs.ErrNotExist):
		case err == nil:
			err = removeErr
		}
	}
	return removed, err
}
