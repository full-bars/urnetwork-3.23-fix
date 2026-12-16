package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// What the provider saves about clients is one number. After it serves clients
// and stops, the state directory is no larger for 1,000 clients than for 10,
// and no file in it holds a client ID in any form.
func TestUniqueClientsSaveNoClientRecord(t *testing.T) {
	setupLifetimeCollectorTest(t)
	oldStore := lifetimeStore
	oldTracker := currentClientIdentityTracker()
	t.Cleanup(func() {
		lifetimeStore = oldStore
		connect.SetNATClientObserver(nil)
		clientIdentityService.Lock()
		clientIdentityService.tracker = oldTracker
		clientIdentityService.Unlock()
	})

	serve := func(n int) (home string, size int64) {
		home = t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		lifetimeStore = loadLifetimeMetrics(lifetimeMetricsPath())
		ctx, cancel := context.WithCancel(context.Background())
		startClientIdentityService(ctx)
		tracker := currentClientIdentityTracker()
		if tracker == nil {
			t.Fatal("client tracking did not start")
		}
		ids := make([]connect.Id, n)
		for i := range ids {
			ids[i] = connect.NewId()
			tracker.Observe(ids[i], time.Now())
		}
		// The provider stops and saves what it keeps.
		cancel()
		flushLifetimeAndClientsOnExit(5 * time.Second)
		if s := uniqueClientSnapshot(time.Now()); s == nil || s.Lifetime != n {
			t.Fatalf("lifetime clients = %+v, want %d", s, n)
		}

		err := filepath.Walk(home, func(path string, info os.FileInfo, err error) error {
			if err != nil || !info.Mode().IsRegular() {
				return err
			}
			rel, err := filepath.Rel(home, path)
			if err != nil {
				return err
			}
			if !slices.Contains([]string{".urnetwork/lifetime_metrics.json", ".urnetwork/lifetime_metrics.json.lock"}, filepath.ToSlash(rel)) {
				t.Fatalf("unexpected state file %s", rel)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			size += info.Size()
			for _, id := range ids {
				if bytes.Contains(data, id[:]) || bytes.Contains(data, []byte(hex.EncodeToString(id[:]))) || bytes.Contains(data, []byte(id.String())) {
					t.Fatalf("%s holds a client ID", path)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(home, ".urnetwork", "lifetime_metrics.json"))
		if err != nil {
			t.Fatal(err)
		}
		var saved struct {
			UniqueClients *uint64 `json:"unique_clients"`
		}
		if err := json.Unmarshal(data, &saved); err != nil {
			t.Fatal(err)
		}
		if saved.UniqueClients == nil || *saved.UniqueClients != uint64(n) {
			t.Fatalf("saved client total = %v, want %d", saved.UniqueClients, n)
		}
		return home, size
	}
	_, few := serve(10)
	home, many := serve(1000)
	if few == 0 || many-few > 64 {
		t.Fatalf("the state directory holds %d bytes after 10 clients and %d after 1000", few, many)
	}

	// The saved lifetime file holds totals and dates, and nothing else.
	data, err := os.ReadFile(filepath.Join(home, ".urnetwork", "lifetime_metrics.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]any
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	allowed := []string{
		"pqe_opens", "clas_opens", "contracts_acquired", "contracts_denied", "proxies_recovered", "proxies_lost",
		"billable_bytes", "moved_bytes", "traffic_epoch", "unique_clients", "clients_epoch",
		"saved_at", "since", "since_approx", "traffic_since", "traffic_since_approx", "clients_since",
		"moved_since", "moved_since_approx",
	}
	for key := range saved {
		if !slices.Contains(allowed, key) {
			t.Fatalf("the lifetime file holds an unexpected field %q", key)
		}
	}
}
