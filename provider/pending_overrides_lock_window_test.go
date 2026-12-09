package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func tryFileLock(queue string) (func(), error) {
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	type result struct {
		release func()
		err     error
	}
	ready := make(chan result, 1)
	go func() {
		release, err := acquirePendingOverridesLock(queue)
		ready <- result{release: release, err: err}
	}()
	select {
	case got := <-ready:
		return got.release, got.err
	case <-timer.C:
		go func() {
			got := <-ready
			if got.release != nil {
				got.release()
			}
		}()
		return nil, fmt.Errorf("queue lock is held")
	}
}

// appendQueuedOpLikeClient appends one op the way urnet-tools'
// queuePendingOverrideIn does: read, append, write a temp file, rename it into
// place, all under the queue lock.
func appendQueuedOpLikeClient(path string, op pendingOp) error {
	release, err := acquirePendingOverridesLock(path)
	if err != nil {
		return err
	}
	defer release()
	var ops []pendingOp
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		if err := json.Unmarshal(data, &ops); err != nil {
			return err
		}
	}
	ops = append(ops, op)
	encoded, err := json.MarshalIndent(ops, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(encoded, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// TestMergePendingOverridesKeepsOpQueuedDuringMerge covers the window the queue
// lock closes: urnet-tools appends a command after the merge read the queue but
// before it removed the file, and reports success. Without the lock the merge
// deletes the file with that command inside it.
func TestMergePendingOverridesKeepsOpQueuedDuringMerge(t *testing.T) {
	home := withTempHome(t)
	path := writePendingOverrides(t, home, `[{"op":"set","key":"node_name","value":"nyc-1"}]`)

	appended := make(chan error, 1)
	queueLockBlocked := false
	pendingOverridesAfterReadHook = func() {
		if release, err := tryFileLock(path); err != nil {
			queueLockBlocked = true
		} else {
			release()
		}
		go func() {
			appended <- appendQueuedOpLikeClient(path, pendingOp{Op: "set", Key: "gomemlimit", Value: "1GiB"})
		}()
	}
	state := newControlState()
	mergePendingOverrides(state)
	// Clear the hook before anything else, or the second merge below fires it again.
	pendingOverridesAfterReadHook = nil

	select {
	case err := <-appended:
		if err != nil {
			t.Fatalf("client append: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the append queued during the merge never completed")
	}
	if !queueLockBlocked {
		t.Fatal("second queue lock acquisition succeeded while merge was paused")
	}

	if v, ok := state.get("node_name"); !ok || v != "nyc-1" {
		t.Fatalf("op read by the merge was not applied: %q %v", v, ok)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the op queued during the merge was deleted with the file: %v", err)
	}
	var remaining []pendingOp
	if err := json.Unmarshal(data, &remaining); err != nil {
		t.Fatalf("parse surviving queue: %v", err)
	}
	if len(remaining) != 1 || remaining[0].Key != "gomemlimit" || remaining[0].Value != "1GiB" {
		t.Fatalf("surviving queue = %+v, want only the gomemlimit op", remaining)
	}
	// Both processes must take the same lock file for the above to be ordered.
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "pending_overrides.json.lock")); err != nil {
		t.Fatalf("lock file pending_overrides.json.lock missing: %v", err)
	}

	mergePendingOverrides(state)
	if v, ok := state.get("gomemlimit"); !ok || v != "1GiB" {
		t.Fatalf("queued op was not applied on the next read: %q %v", v, ok)
	}
}

func TestBeginQueueDrainRejectsUnreadableQueueEvenWithNoSupersededKeys(t *testing.T) {
	home := withTempHome(t)
	queue := filepath.Join(home, ".urnetwork", controlQueueFile)
	if err := os.MkdirAll(filepath.Dir(queue), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(queue, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := newControlState().beginQueueDrain(map[string]bool{}); err == nil {
		t.Fatal("beginQueueDrain accepted an unreadable existing queue")
	}
}
