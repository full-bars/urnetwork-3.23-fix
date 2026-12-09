package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func stubRound3LiveSideEffect(t *testing.T) {
	t.Helper()
	previous := applyLiveSideEffect
	applyLiveSideEffect = func(string, string) error { return nil }
	t.Cleanup(func() { applyLiveSideEffect = previous })
}

func failRound3QueueBackupRead(t *testing.T) {
	t.Helper()
	previous := controlQueueBackupRead
	controlQueueBackupRead = func(string) ([]byte, error) { return nil, errors.New("injected EIO") }
	t.Cleanup(func() { controlQueueBackupRead = previous })
}

// The bytes of the queue are the restore point for a failed change. A read that
// fails for any reason but "no queue" must refuse the change: treating it as "no
// queue" would make the rollback delete the operator's queued values.
func TestQueueBackupReadErrorRefusesTheMutation(t *testing.T) {
	queueTestHome(t)
	stubRound3LiveSideEffect(t)
	failRound3QueueBackupRead(t)

	state := newControlState()
	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "node_name", Value: "new"})
	if resp.OK {
		t.Fatal("the set was acknowledged although the queue could not be read for its restore point")
	}
	if !strings.Contains(resp.Error, "cannot be read safely") || !strings.Contains(resp.Error, "injected EIO") {
		t.Fatalf("refusal = %q, want the queue read error", resp.Error)
	}
	if v, ok := state.get("node_name"); ok {
		t.Fatalf("a refused set changed memory: node_name=%q", v)
	}
}

// A refused change still has to run the live effects of the older batches its
// drain committed. They must run while the queue lock is held, or a second
// change of the same key can apply first and then be overwritten by the older
// drained value.
func TestQueueRefusedMutationAppliesDrainedEffectsUnderTheQueueLock(t *testing.T) {
	for _, req := range []controlRequest{
		{Cmd: "set", Key: "proxy_url_max", Value: "7"},
		{Cmd: "clear", Key: "proxy_url_max"},
		{Cmd: "audit", Action: "on"},
	} {
		t.Run(req.Cmd, func(t *testing.T) {
			_, dir := queueTestHome(t)
			stubRound3LiveSideEffect(t)
			claim := controlClaimPath(dir, 1, triageG1ID)
			if err := os.WriteFile(claim, []byte(`[{"op":"set","key":"proxy_url_max","value":"3"}]`), 0o600); err != nil {
				t.Fatal(err)
			}
			failRound3QueueBackupRead(t)
			queuePath := filepath.Join(dir, "pending_overrides.json")
			effects, unlocked := 0, 0
			controlLiveEffectHook = func(mergedPendingOverride) {
				effects++
				if release, err := tryFileLock(queuePath); err == nil {
					release()
					unlocked++
				}
			}
			t.Cleanup(func() { controlLiveEffectHook = nil })

			resp := handleControlRequest(newControlState(), req)
			if resp.OK || !strings.Contains(resp.Error, "injected EIO") {
				t.Fatalf("response = %+v, want the refusal", resp)
			}
			if effects != 1 {
				t.Fatalf("drained effects run = %d, want 1", effects)
			}
			if unlocked != 0 {
				t.Fatal("the drained effect ran after the queue lock was released")
			}
			release, err := tryFileLock(queuePath)
			if err != nil {
				t.Fatalf("the refused change left the queue lock held: %v", err)
			}
			release()
		})
	}
}
