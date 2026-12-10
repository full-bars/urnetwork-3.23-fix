//go:build linux || darwin || freebsd || openbsd

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// L42: a claim-named entry that is a FIFO must never be opened for a blocking
// read while the queue lock is held.
func TestTriageG1FifoClaimDoesNotBlockThePlan(t *testing.T) {
	dir := t.TempDir()
	fifo := controlClaimPath(dir, 1, triageG1ID)
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	t.Cleanup(func() {
		// Unblock a reader stuck in open, so a failing run does not leak it.
		if f, err := os.OpenFile(fifo, os.O_RDWR, 0); err == nil {
			f.Close()
		}
	})
	done := make(chan controlOverlayPlan, 1)
	go func() { done <- planControlOverlay(dir, nil) }()
	select {
	case plan := <-done:
		if plan.StopErr == nil {
			t.Fatal("a FIFO under a claim name must stop the plan, not be read")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("planControlOverlay blocked opening a FIFO under a claim name")
	}
}

func TestTriageG1UnreadableUnreceiptedFifoStillBlocks(t *testing.T) {
	dir := t.TempDir()
	fifo := controlClaimPath(dir, 1, triageG1ID)
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	queue := filepath.Join(dir, controlQueueFile)
	if err := os.WriteFile(queue, []byte(`[{"op":"set","key":"node_name","value":"x"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := claimControlQueue(queue, nil, nil); err == nil {
		t.Fatal("an unreadable claim with no receipt must block a fresh claim")
	}
	if plan := planControlOverlay(dir, nil); plan.StopErr == nil {
		t.Fatal("an unreadable claim with no receipt must stop the plan")
	}
}

func TestTriageG1ClaimDirectoryDoesNotBlockFreshQueue(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(controlClaimPath(dir, 1, triageG1ID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, controlQueueFile), []byte(`[{"op":"set","key":"node_name","value":"fresh"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	plan := planControlOverlay(dir, nil)
	if plan.StopErr != nil {
		t.Fatalf("claim directory stopped fresh queue planning: %v", plan.StopErr)
	}
	if len(plan.Batches) != 1 || plan.Batches[0].Claim != nil || len(plan.Batches[0].Ops) != 1 {
		t.Fatalf("fresh queue plan = %+v, want its single batch", plan.Batches)
	}
}
