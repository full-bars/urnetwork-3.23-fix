package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// An earlier build kept a record of each client in client_identities.json, next
// to the lifetime store. The service deletes it when it starts, and again on
// each tick: a hot swap from such a build can write it while the old process
// drains.
func TestClientIdentityServiceRemovesTheOldStore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldNames := []string{
		"client_identities.json",
		"client_identities.json.generation",
		"client_identities.json.corrupt",
		"client_identities.json.lock",
		".client-identities-12345",
	}
	write := func(names ...string) {
		for _, name := range names {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	gone := func(when string) {
		for _, name := range oldNames {
			if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s is still there %s (stat error %v)", name, when, err)
			}
		}
		if _, err := os.Stat(filepath.Join(dir, "lifetime_metrics.json")); err != nil {
			t.Fatalf("the lifetime store is gone %s: %v", when, err)
		}
	}
	write(oldNames...)
	write("lifetime_metrics.json")

	old := currentClientIdentityTracker()
	t.Cleanup(func() {
		connect.SetNATClientObserver(nil)
		clientIdentityService.Lock()
		clientIdentityService.tracker = old
		clientIdentityService.Unlock()
	})
	ctx, cancel := context.WithCancel(context.Background())
	ticks := make(chan time.Time)
	done := startClientIdentityServiceWithTracker(ctx, &clientIdentityTracker{}, ticks)
	t.Cleanup(func() { cancel(); <-done })
	gone("after the start")

	write("client_identities.json", "client_identities.json.lock")
	// The second send returns only after the first tick's work has finished.
	ticks <- time.Now()
	ticks <- time.Now()
	gone("after a tick")
}
