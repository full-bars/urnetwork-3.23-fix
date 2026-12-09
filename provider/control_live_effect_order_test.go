package main

import (
	"strings"
	"testing"
)

// The live effects a merge hands back run in plan order, once per applied op,
// and never for an op the batch refused. txMu must not be held while they run:
// a carrier restart drains roles and must not sit under the value lock.
func TestMergeLiveEffectsRunInPlanOrderOutsideTxMu(t *testing.T) {
	_, dir := queueTestHome(t)
	writeQueueFile(t, dir,
		`[{"op":"set","key":"node_name","value":"first"},`+
			`{"op":"set","key":"not-a-real-key","value":"x"},`+
			`{"op":"set","key":"node_name","value":"second"}]`)

	state := newControlState()
	var fired []string
	controlLiveEffectHook = func(op mergedPendingOverride) {
		if !state.txMu.TryLock() {
			t.Errorf("live effect for %s ran while txMu was held", op.Key)
		} else {
			state.txMu.Unlock()
		}
		fired = append(fired, op.Key+"="+op.Value)
	}
	t.Cleanup(func() { controlLiveEffectHook = nil })

	applied := mergePendingOverrides(state)
	applyMergedOverrideEffects(state, applied)
	if got := strings.Join(fired, ","); got != "node_name=first,node_name=second" {
		t.Fatalf("live effects = %q, want the two applied ops in plan order and nothing for the refused op", got)
	}
	recorded := readRejectedArchive(t, dir)
	if len(recorded) != 1 || recorded[0].Value != "x" {
		t.Fatalf("rejected archive = %+v, want the one refused op", recorded)
	}

	// A second merge finds nothing: the effects do not fire twice.
	fired = nil
	if applied := mergePendingOverrides(state); len(applied) != 0 {
		t.Fatalf("second merge reported %d applied op(s)", len(applied))
	}
	if len(fired) != 0 {
		t.Fatalf("live effects fired again on an empty queue: %v", fired)
	}
}

// A socket mutation runs the drained ops' live parts first, in plan order, and
// then its own: the older queued value must never take effect after the newer
// one the command acknowledges.
func TestSocketMutationRunsDrainedEffectsBeforeItsOwn(t *testing.T) {
	_, dir := queueTestHome(t)
	calls := stubLiveSideEffect(t)
	writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"queued"}]`)

	state := newControlState()
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "node_name", Value: "socket"}); !resp.OK {
		t.Fatalf("set was refused: %+v", resp)
	}

	var order []string
	for _, call := range calls() {
		if call.Key == "node_name" {
			order = append(order, call.Value)
		}
	}
	if len(order) != 2 || order[0] != "queued" || order[1] != "socket" {
		t.Fatalf("live applies for node_name = %v, want [queued socket]", order)
	}
	if v, ok := state.get("node_name"); !ok || v != "socket" {
		t.Fatalf("final value = %q (%v), want socket", v, ok)
	}
}
