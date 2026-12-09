package main

import (
	"testing"
)

// A queued op is applied from a claimed file, never from the queue in place:
// the queue is renamed first, so a crash in the middle leaves a file the next
// start can tell apart from a fresh command. The receipt is persisted with the
// value and the claimed file is removed once it is.
func TestMergeClaimsTheQueueBeforeApplyingIt(t *testing.T) {
	home, dir := queueTestHome(t)
	writePendingOverrides(t, home, `[{"op":"set","key":"proxy_url_max","value":"7"}]`)

	state := newControlState()
	applied := mergePendingOverrides(state)
	if len(applied) != 1 || applied[0].Key != "proxy_url_max" || applied[0].Value != "7" {
		t.Fatalf("applied = %+v, want the one queued op", applied)
	}
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("value = %q (%v), want 7", v, ok)
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 0 {
		t.Fatalf("claimed files after the commit = %+v (err %v), want none", claims, err)
	}
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if v, ok := reloaded.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("persisted value = %q (%v), want 7", v, ok)
	}
	if reloaded.appliedClaims == nil || len(reloaded.appliedClaims.Receipts) != 1 ||
		reloaded.appliedClaims.Receipts[0].Seq != 1 || reloaded.appliedClaims.HighWater != 1 {
		t.Fatalf("receipts = %+v, want sequence 1 with high-water 1", reloaded.appliedClaims)
	}

	// A second start applies nothing: there is no queue and no claimed file.
	reloaded2, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if applied := mergePendingOverrides(reloaded2); len(applied) != 0 {
		t.Fatalf("second start applied %+v, want nothing", applied)
	}
}

// The merge applies values under txMu and hands the live part back: a carrier
// restart drains roles and must never run inside that lock.
func TestMergeReturnsLiveEffectsWithoutRunningThem(t *testing.T) {
	home, _ := queueTestHome(t)
	writePendingOverrides(t, home, `[{"op":"set","key":"gomemlimit","value":"512MiB"},{"op":"set","key":"extender_udp443","value":"off"}]`)
	calls := stubLiveSideEffect(t)
	restarts := 0
	orig := restartExtenderCarriers
	restartExtenderCarriers = func() error {
		restarts++
		return nil
	}
	t.Cleanup(func() { restartExtenderCarriers = orig })

	state := newControlState()
	applied := mergePendingOverrides(state)
	if len(calls()) != 0 || restarts != 0 {
		t.Fatalf("merge ran the live part itself: %d live apply(s), %d restart(s)", len(calls()), restarts)
	}
	if len(applied) != 2 || !applied[1].RestartCarrier {
		t.Fatalf("applied = %+v, want two ops with the carrier restart on the second", applied)
	}

	applyMergedOverrideEffects(state, applied)
	if got := calls(); len(got) != 2 || got[0].Key != "gomemlimit" || got[1].Key != "extender_udp443" {
		t.Fatalf("live applies after the caller ran them = %+v", got)
	}
	if restarts != 1 {
		t.Fatalf("carrier restarts = %d, want 1", restarts)
	}
}
