//go:build linux

package urnettools

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

// A HotSwap handoff leaves the retiring parent and its successor alive on one
// state dir while the parent drains. Both rows carry the same unit, so only the
// owner of the control socket tells them apart. The parent ignores SIGUSR2
// while draining, so an update that picks it never reaches the provider.
func TestDedupRunningProvidersKeepsControlSocketOwner(t *testing.T) {
	// A short directory: a unix socket path is limited to about 108 bytes.
	dir, err := os.MkdirTemp("", "ho")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "provider.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })

	// SO_PEERCRED reports this test process as the owner.
	owner := Provider{User: "u", StateDir: dir, Unit: "urnetwork.service", Running: true, PID: os.Getpid()}
	other := owner
	other.PID = os.Getpid() + 1

	for name, rows := range map[string][]Provider{
		"owner listed last":  {other, owner},
		"owner listed first": {owner, other},
	} {
		got := dedupRunningProviders(rows)
		if len(got) != 1 || got[0].PID != owner.PID {
			t.Errorf("%s: got %+v, want the single row with pid %d", name, got, owner.PID)
		}
	}

	// With no listener there is no evidence, and the first row stays.
	_ = l.Close()
	got := dedupRunningProviders([]Provider{other, owner})
	if len(got) != 1 || got[0].PID != other.PID {
		t.Errorf("no listener: got %+v, want the first row (pid %d)", got, other.PID)
	}
}
