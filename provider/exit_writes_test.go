package main

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// stallStateWrites holds the locks that the last writes take, which is how a
// state disk that stopped answering looks to the exit. Calls added to the
// returned group are waited for once the stall has ended.
func stallStateWrites(t *testing.T, lock func(), unlock func()) *sync.WaitGroup {
	t.Helper()
	oldRing, oldStore, oldBudget := globalAuditRing, persistentErrStore, exitWriteBudget
	dir := t.TempDir()
	globalAuditRing = &AuditRing{path: filepath.Join(dir, "audit.json")}
	persistentErrStore = &persistentErrors{counts: map[string]uint64{}, path: filepath.Join(dir, "error_counts.json")}
	exitWriteBudget = 10 * time.Millisecond
	calls := &sync.WaitGroup{}
	lock()
	t.Cleanup(func() {
		unlock()
		calls.Wait()
		exitWritesRunning.Wait()
		globalAuditRing, persistentErrStore, exitWriteBudget = oldRing, oldStore, oldBudget
	})
	return calls
}

// returnsDespiteStall fails when call waits for the stalled write.
func returnsDespiteStall(t *testing.T, calls *sync.WaitGroup, call func()) {
	t.Helper()
	done := make(chan struct{})
	calls.Add(1)
	go func() {
		defer calls.Done()
		defer close(done)
		call()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("the stalled state disk held the call")
	}
}

func TestShutdownWritesDoNotWaitForAStalledDisk(t *testing.T) {
	calls := stallStateWrites(t, func() { persistentErrStore.mu.Lock() }, func() { persistentErrStore.mu.Unlock() })
	returnsDespiteStall(t, calls, func() { writeLastState(func() {}) })
}

// The counters are the largest loss of an exit that runs out of time, so a
// later step that stalls must not keep them from the disk.
func TestShutdownWritesTheCountersBeforeAStalledStep(t *testing.T) {
	_, store := setupUsageHistoryRetentionTest(t)
	if err := connect.RestoreMetricsCounters(store); err != nil {
		t.Fatal(err)
	}
	calls := stallStateWrites(t, func() { persistentErrStore.mu.Lock() }, func() { persistentErrStore.mu.Unlock() })
	returnsDespiteStall(t, calls, func() { writeLastState(func() {}) })
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(store); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the stalled step kept the counters from the disk")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestHotswapRecordDoesNotWaitForAStalledDisk(t *testing.T) {
	calls := stallStateWrites(t, auditPersistMu.Lock, auditPersistMu.Unlock)
	returnsDespiteStall(t, calls, recordHotSwapAndFlush)
}

func TestHotswapDrainExitsOnAStalledDisk(t *testing.T) {
	oldExit := exitFunc
	exited := make(chan int, 1)
	exitFunc = func(code int) { exited <- code }
	t.Cleanup(func() {
		waitForHotswapDrain(time.Minute)
		ResetHotSwapStateForTest()
		exitFunc = oldExit
	})
	stallStateWrites(t, auditPersistMu.Lock, auditPersistMu.Unlock)

	drainCtx, endDrain := context.WithCancel(context.Background())
	endDrain()
	handoffDrainParent(drainCtx, func() {}, &HotswapParentSession{}, os.Getpid(), true)
	select {
	case code := <-exited:
		if code != 0 {
			t.Errorf("exit code = %d, want 0", code)
		}
	case <-time.After(20 * time.Second):
		t.Error("the stalled state disk held the handoff")
	}
}
