package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// The crash and failure matrix for the claim path, steps 1 to 4. Every case
// starts from a real queue file and a state directory, breaks the sequence at
// one durable step, then restarts the provider the way a process restart does:
// loadControlState and mergePendingOverrides, no sleeps and no hooks.
// The invariant each case proves is the same: the batch lands exactly once, and
// a value the operator acknowledged after the broken attempt is never replayed
// over.
func TestControlClaimCrashAndFailureMatrix(t *testing.T) {
	const queueBody = `[{"op":"set","key":"proxy_url_max","value":"7"}]`
	const mixedBody = `[{"op":"set","key":"proxy_url_max","value":"7"},{"op":"set","key":"not-a-real-key","value":"x"}]`

	// restart loads the state the way a new process does and merges.
	restart := func(t *testing.T) (*controlState, []mergedPendingOverride) {
		t.Helper()
		state, err := loadControlState()
		if err != nil {
			t.Fatalf("loadControlState: %v", err)
		}
		return state, mergePendingOverrides(state)
	}
	newState := func(t *testing.T) (*controlState, []mergedPendingOverride) {
		t.Helper()
		state := newControlState()
		return state, mergePendingOverrides(state)
	}
	wantValue := func(t *testing.T, state *controlState, key, want string) {
		t.Helper()
		if v, ok := state.get(key); !ok || v != want {
			t.Fatalf("%s = %q (%v), want %q", key, v, ok, want)
		}
	}
	wantNoClaims := func(t *testing.T, dir string) {
		t.Helper()
		if claims, err := listControlClaims(dir); err != nil || len(claims) != 0 {
			t.Fatalf("claimed files = %+v (err %v), want none", claims, err)
		}
	}

	t.Run("rename fails", func(t *testing.T) {
		home, dir := queueTestHome(t)
		queue := writePendingOverrides(t, home, queueBody)
		orig := controlClaimRename
		controlClaimRename = func(string, string) error { return os.ErrPermission }
		t.Cleanup(func() { controlClaimRename = orig })

		state, applied := newState(t)
		if len(applied) != 0 {
			t.Fatalf("a batch that was never claimed applied %+v", applied)
		}
		if _, err := os.Stat(queue); err != nil {
			t.Fatalf("the queue was lost when the claim rename failed: %v", err)
		}
		if _, ok := state.get("proxy_url_max"); ok {
			t.Fatal("an unclaimed batch reached the state")
		}

		controlClaimRename = orig
		state, applied = restart(t)
		if len(applied) != 1 {
			t.Fatalf("restart applied %+v, want the queued op", applied)
		}
		wantValue(t, state, "proxy_url_max", "7")
		wantNoClaims(t, dir)
	})

	t.Run("crash after claim", func(t *testing.T) {
		home, dir := queueTestHome(t)
		writePendingOverrides(t, home, queueBody)
		controlClaimStageHook = func(stage string, claim *controlClaimFile) error {
			if stage == controlClaimAfterClaim {
				return os.ErrDeadlineExceeded
			}
			return nil
		}
		t.Cleanup(func() { controlClaimStageHook = nil })

		state, applied := newState(t)
		if len(applied) != 0 {
			t.Fatalf("a crashed claim reported %+v", applied)
		}
		if _, ok := state.get("proxy_url_max"); ok {
			t.Fatal("a crashed claim reached the state")
		}
		claimPath := onlyClaimPath(t, dir)

		controlClaimStageHook = nil
		state, applied = restart(t)
		if len(applied) != 1 {
			t.Fatalf("restart applied %+v, want the claimed batch", applied)
		}
		wantValue(t, state, "proxy_url_max", "7")
		if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
			t.Fatalf("the claimed file survived the restart commit: %v", err)
		}
		_, applied = restart(t)
		if len(applied) != 0 {
			t.Fatalf("second restart replayed %+v", applied)
		}
	})

	t.Run("crash after apply", func(t *testing.T) {
		home, dir := queueTestHome(t)
		writePendingOverrides(t, home, queueBody)
		controlClaimStageHook = func(stage string, claim *controlClaimFile) error {
			if stage == controlClaimAfterApply {
				return os.ErrDeadlineExceeded
			}
			return nil
		}
		t.Cleanup(func() { controlClaimStageHook = nil })

		newState(t)
		claimPath := onlyClaimPath(t, dir)

		controlClaimStageHook = nil
		state, applied := restart(t)
		if len(applied) != 1 {
			t.Fatalf("restart applied %+v, want the claimed batch", applied)
		}
		wantValue(t, state, "proxy_url_max", "7")
		if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
			t.Fatalf("the claimed file survived the restart commit: %v", err)
		}
		reloaded, err := loadControlState()
		if err != nil {
			t.Fatalf("loadControlState: %v", err)
		}
		wantValue(t, reloaded, "proxy_url_max", "7")
	})

	t.Run("persist fails", func(t *testing.T) {
		home, dir := queueTestHome(t)
		writePendingOverrides(t, home, queueBody)
		statePathAsDir := filepath.Join(dir, "provider_state.json")
		if err := os.Mkdir(statePathAsDir, 0o700); err != nil {
			t.Fatalf("plant state path directory: %v", err)
		}

		state, applied := newState(t)
		if len(applied) != 0 {
			t.Fatalf("a batch that could not persist reported %+v", applied)
		}
		if _, ok := state.get("proxy_url_max"); ok {
			t.Fatal("a batch that could not persist stayed in memory")
		}
		onlyClaimPath(t, dir)

		if err := os.Remove(statePathAsDir); err != nil {
			t.Fatalf("remove planted state path: %v", err)
		}
		state, applied = restart(t)
		if len(applied) != 1 {
			t.Fatalf("restart applied %+v, want the claimed batch", applied)
		}
		wantValue(t, state, "proxy_url_max", "7")
		wantNoClaims(t, dir)
	})

	t.Run("crash after archive before persist", func(t *testing.T) {
		home, dir := queueTestHome(t)
		writePendingOverrides(t, home, mixedBody)
		controlClaimStageHook = func(stage string, claim *controlClaimFile) error {
			if stage == controlClaimAfterArchive {
				return os.ErrDeadlineExceeded
			}
			return nil
		}
		t.Cleanup(func() { controlClaimStageHook = nil })

		newState(t)
		onlyClaimPath(t, dir)
		if recorded := readRejectedArchive(t, dir); len(recorded) != 1 || recorded[0].Key != "not-a-real-key" {
			t.Fatalf("archive before the crash = %+v, want the refusal", recorded)
		}
		reloaded, err := loadControlState()
		if err != nil {
			t.Fatalf("loadControlState: %v", err)
		}
		if _, ok := reloaded.get("proxy_url_max"); ok {
			t.Fatal("a batch that never persisted was found on disk")
		}

		controlClaimStageHook = nil
		state, applied := restart(t)
		if len(applied) != 1 {
			t.Fatalf("restart applied %+v, want the one valid op", applied)
		}
		wantValue(t, state, "proxy_url_max", "7")
		if recorded := readRejectedArchive(t, dir); len(recorded) != 1 {
			t.Fatalf("archive after the restart = %+v, want the single entry (no duplicate)", recorded)
		}
		wantNoClaims(t, dir)
	})

	t.Run("archive fails", func(t *testing.T) {
		home, dir := queueTestHome(t)
		writePendingOverrides(t, home, mixedBody)
		plantArchiveWriteFailure(t, dir)

		state, applied := newState(t)
		if len(applied) != 1 {
			t.Fatalf("applied before the failed archive = %+v, want the valid op", applied)
		}
		// The archive is a record, not a gate: the batch still commits with its
		// receipt and the claimed file stays until its refusal is archived, so
		// a permanently unwritable archive cannot wedge the queue.
		wantValue(t, state, "proxy_url_max", "7")
		if claims, err := listControlClaims(dir); err != nil || len(claims) != 1 {
			t.Fatalf("claims after the commit = %+v (err %v), want the one kept for its refusal", claims, err)
		}
		reloaded, err := loadControlState()
		if err != nil {
			t.Fatalf("loadControlState: %v", err)
		}
		wantValue(t, reloaded, "proxy_url_max", "7")
		if reloaded.appliedClaims == nil || len(reloaded.appliedClaims.Receipts) != 1 {
			t.Fatalf("receipts after the commit = %+v, want one", reloaded.appliedClaims)
		}

		clearArchiveWriteFailure(t, dir)
		_, applied = restart(t)
		if len(applied) != 0 {
			t.Fatalf("restart replayed %+v", applied)
		}
		wantNoClaims(t, dir)
		if recorded := readRejectedArchive(t, dir); len(recorded) != 1 || recorded[0].Key != "not-a-real-key" {
			t.Fatalf("archive after the restart = %+v, want the single refusal", recorded)
		}
	})

	t.Run("crash after persist before delete", func(t *testing.T) {
		home, dir := queueTestHome(t)
		writePendingOverrides(t, home, queueBody)
		controlClaimStageHook = func(stage string, claim *controlClaimFile) error {
			if stage == controlClaimAfterPersist {
				return os.ErrDeadlineExceeded
			}
			return nil
		}
		t.Cleanup(func() { controlClaimStageHook = nil })

		newState(t)
		claimPath := onlyClaimPath(t, dir)
		reloaded, err := loadControlState()
		if err != nil {
			t.Fatalf("loadControlState: %v", err)
		}
		wantValue(t, reloaded, "proxy_url_max", "7")
		if reloaded.appliedClaims == nil || len(reloaded.appliedClaims.Receipts) != 1 {
			t.Fatalf("receipt after the crash = %+v, want one", reloaded.appliedClaims)
		}

		controlClaimStageHook = nil
		state, applied := restart(t)
		if len(applied) != 0 {
			t.Fatalf("restart replayed a receipted batch: %+v", applied)
		}
		wantValue(t, state, "proxy_url_max", "7")
		if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
			t.Fatalf("the receipted claimed file survived the restart: %v", err)
		}
	})

	t.Run("delete fails then a newer value then restart", func(t *testing.T) {
		home, dir := queueTestHome(t)
		writePendingOverrides(t, home, queueBody)
		controlClaimStageHook = func(stage string, claim *controlClaimFile) error {
			if stage == controlClaimBeforeDelete {
				return os.ErrPermission
			}
			return nil
		}
		t.Cleanup(func() { controlClaimStageHook = nil })

		state, applied := newState(t)
		if len(applied) != 1 {
			t.Fatalf("applied = %+v, want the queued op", applied)
		}
		claimPath := onlyClaimPath(t, dir)
		controlClaimStageHook = nil

		// The operator's next command lands while the receipted file is still
		// there. It is newer than the batch, so the restart must not replay 7.
		if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "11"}); !resp.OK {
			t.Fatalf("set after the failed delete was refused: %+v", resp)
		}
		wantValue(t, state, "proxy_url_max", "11")

		restarted, applied := restart(t)
		if len(applied) != 0 {
			t.Fatalf("restart replayed the receipted batch: %+v", applied)
		}
		wantValue(t, restarted, "proxy_url_max", "11")
		if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
			t.Fatalf("the receipted claimed file survived the restart: %v", err)
		}
	})

	t.Run("two claimed files in order after a crash", func(t *testing.T) {
		_, dir := queueTestHome(t)
		if err := os.WriteFile(controlClaimPath(dir, 1, "11111111111111111111111111111111"),
			[]byte(`[{"op":"set","key":"proxy_url_max","value":"7"}]`), 0o600); err != nil {
			t.Fatalf("write first claim: %v", err)
		}
		if err := os.WriteFile(controlClaimPath(dir, 2, "22222222222222222222222222222222"),
			[]byte(`[{"op":"set","key":"proxy_url_max","value":"9"}]`), 0o600); err != nil {
			t.Fatalf("write second claim: %v", err)
		}
		first := true
		controlClaimStageHook = func(stage string, claim *controlClaimFile) error {
			if stage == controlClaimAfterApply && first {
				first = false
				return os.ErrDeadlineExceeded
			}
			return nil
		}
		t.Cleanup(func() { controlClaimStageHook = nil })

		newState(t)
		controlClaimStageHook = nil

		state, applied := restart(t)
		var values []string
		for _, op := range applied {
			values = append(values, op.Value)
		}
		if !reflect.DeepEqual(values, []string{"7", "9"}) {
			t.Fatalf("restart applied %v, want 7 then 9", values)
		}
		wantValue(t, state, "proxy_url_max", "9")
		wantNoClaims(t, dir)
		_, applied = restart(t)
		if len(applied) != 0 {
			t.Fatalf("second restart replayed %+v", applied)
		}
	})

	t.Run("malformed claimed file is left in place and blocks nothing", func(t *testing.T) {
		home, dir := queueTestHome(t)
		bad := controlClaimPath(dir, 1, "33333333333333333333333333333333")
		if err := os.WriteFile(bad, []byte("not json"), 0o600); err != nil {
			t.Fatalf("write malformed claim: %v", err)
		}
		writePendingOverrides(t, home, queueBody)

		// A malformed batch holds no value, so it is provable that nothing it
		// contains can replay: the fresh queue behind it is applied in its
		// turn, and the file stays for inspection.
		state, applied := newState(t)
		if len(applied) != 1 || applied[0].Value != "7" {
			t.Fatalf("a malformed backlog blocked the fresh queue: applied %+v", applied)
		}
		wantValue(t, state, "proxy_url_max", "7")
		if _, err := os.Stat(bad); err != nil {
			t.Fatalf("the malformed claimed file was removed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "pending_overrides.json")); !os.IsNotExist(err) {
			t.Fatalf("the fresh queue was not consumed: %v", err)
		}
	})
}
