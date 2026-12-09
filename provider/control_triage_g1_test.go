package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

const triageG1ID = "00112233445566778899aabbccddeeff"

// inconclusiveStatDir returns a directory path under which every Stat fails
// with ENOTDIR. Such an error says nothing about whether a claimed file exists.
func inconclusiveStatDir(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "plainfile")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(file, "state")
}

// L4, L23, L39, L56, G77, G90: a Stat error that is not "does not exist" must
// keep the receipt of a claim that may still be on disk.
func TestTriageG1ReceiptKeptWhenStatIsInconclusive(t *testing.T) {
	state := newControlState()
	state.appliedClaims = &controlAppliedClaims{HighWater: 1, Receipts: []controlClaimReceipt{{Seq: 1, ID: triageG1ID}}}
	if dropped := state.pruneClaimReceipts(inconclusiveStatDir(t)); dropped != 0 {
		t.Fatalf("a Stat error that does not prove absence dropped %d receipt(s)", dropped)
	}
	// A confirmed absence still drops the receipt.
	if dropped := state.pruneClaimReceipts(t.TempDir()); dropped != 1 {
		t.Fatalf("a missing file must drop its receipt, dropped %d", dropped)
	}
}

// L5, L55, G76, G89: the same rule for the exact supersession records.
func TestTriageG1SupersessionRecordKeptWhenStatIsInconclusive(t *testing.T) {
	state := newControlState()
	state.superseded = []supersededControlOp{{Seq: 1, ID: triageG1ID, Index: 0, Key: "node_name"}}
	state.pruneSupersededOps(inconclusiveStatDir(t))
	if len(state.superseded) != 1 {
		t.Fatalf("a Stat error that does not prove absence dropped the record: %+v", state.superseded)
	}
	state.pruneSupersededOps(t.TempDir())
	if len(state.superseded) != 0 {
		t.Fatalf("a missing file must drop its record: %+v", state.superseded)
	}
}

// L7, L25, L41, L57: a name that is not a claimed file must not exhaust the
// sequence space, while an ordinary stray number still reserves its sequence.
func TestTriageG1InvalidNameCannotExhaustTheSequence(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, controlClaimPrefix+"18446744073709551615.bad"), []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	queue := writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"x"}]`)
	claim, err := claimControlQueue(queue, nil, nil)
	if err != nil {
		t.Fatalf("an invalid name stopped every fresh claim: %v", err)
	}
	if claim.Seq == 0 {
		t.Fatalf("claim seq = %d", claim.Seq)
	}
}

// L9, L22, L44, L58: a claim whose receipt proves it committed cannot replay, so
// a read error on its file must not stop later batches. The file is kept.
func TestTriageG1UnreadableReceiptedClaimDoesNotBlock(t *testing.T) {
	dir := t.TempDir()
	// A directory under a claim name reads with EISDIR on every platform and
	// for every user, so the test does not depend on file modes.
	if err := os.Mkdir(controlClaimPath(dir, 1, triageG1ID), 0o700); err != nil {
		t.Fatal(err)
	}
	receipts := &controlAppliedClaims{HighWater: 1, Receipts: []controlClaimReceipt{{Seq: 1, ID: triageG1ID}}}
	queue := writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"x"}]`)

	plan := planControlOverlay(dir, receipts)
	if plan.StopErr != nil {
		t.Fatalf("plan stopped at a receipted claim: %v", plan.StopErr)
	}
	if _, err := claimControlQueue(queue, receipts, nil); err != nil {
		t.Fatalf("fresh claim blocked by a receipted, unreadable claim: %v", err)
	}
	if _, err := os.Stat(controlClaimPath(dir, 1, triageG1ID)); err != nil {
		t.Fatalf("the kept file must stay: %v", err)
	}
}

// An unreadable claim with no receipt may still hold a value and must keep
// blocking.
func TestTriageG1UnreadableUnreceiptedClaimStillBlocks(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(controlClaimPath(dir, 1, triageG1ID), 0o700); err != nil {
		t.Fatal(err)
	}
	queue := writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"x"}]`)
	if _, err := claimControlQueue(queue, nil, nil); err == nil {
		t.Fatal("an unreadable claim with no receipt must block a fresh claim")
	}
	if plan := planControlOverlay(dir, nil); plan.StopErr == nil {
		t.Fatal("an unreadable claim with no receipt must stop the plan")
	}
}

// L10, L24, L43, L54, G73, G85: claims that are provably malformed hold no
// value and must not count toward the live bound.
func TestTriageG1MalformedClaimsDoNotFillTheBound(t *testing.T) {
	dir := t.TempDir()
	for seq := 1; seq <= maxLiveControlClaims; seq++ {
		id := fmt.Sprintf("%032x", seq)
		if err := os.WriteFile(controlClaimPath(dir, uint64(seq), id), []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	queue := writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"x"}]`)
	claim, err := claimControlQueue(queue, nil, nil)
	if err != nil {
		t.Fatalf("%d malformed claims stopped the queue: %v", maxLiveControlClaims, err)
	}
	if claim.Seq != maxLiveControlClaims+1 {
		t.Fatalf("claim seq = %d", claim.Seq)
	}
}

// Eight valid unapplied claims still hit the bound.
func TestTriageG1ValidUnappliedClaimsStillHitTheBound(t *testing.T) {
	dir := t.TempDir()
	for seq := 1; seq <= maxLiveControlClaims; seq++ {
		id := fmt.Sprintf("%032x", seq)
		if err := os.WriteFile(controlClaimPath(dir, uint64(seq), id), []byte(`[{"op":"set","key":"node_name","value":"x"}]`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	queue := writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"y"}]`)
	if _, err := claimControlQueue(queue, nil, nil); err == nil {
		t.Fatal("the bound of live claims did not hold")
	}
}

// L11, G74, G87: the startup overlay must skip the ops the merge refuses.
func TestTriageG1OverlaySkipsOpsTheMergeRefuses(t *testing.T) {
	values := map[string]string{"profile": "lowmem", "ramlogs": "on"}
	plan := controlOverlayPlan{Batches: []controlPlannedBatch{{Ops: []pendingOp{
		{Op: "set", Key: "profile", Value: "bogus"},
		{Op: "set", Key: "ramlogs", Value: "bogus"},
		{Op: "set", Key: "node_name", Value: "ok"},
	}}}}
	got := controlOverlayValues(values, plan, nil, nil)
	if got["profile"] != "lowmem" || got["ramlogs"] != "on" {
		t.Fatalf("overlay took a refused value: %+v", got)
	}
	if got["node_name"] != "ok" {
		t.Fatalf("overlay dropped a valid value: %+v", got)
	}
	valid := controlOverlayValues(values, controlOverlayPlan{Batches: []controlPlannedBatch{{Ops: []pendingOp{
		{Op: "set", Key: "ramlogs", Value: "off"},
	}}}}, nil, nil)
	if valid["ramlogs"] != "off" {
		t.Fatalf("a valid queued off must replace the stored value: %+v", valid)
	}
}

// L14: the shared validator rejects an unknown key so a retry finds the same
// refusal the first apply archived.
func TestTriageG1SharedValidatorRejectsUnknownSetKey(t *testing.T) {
	op := pendingOp{Op: "set", Key: "no_such_key", Value: "x"}
	if err := validateQueuedControlOp(op); err == nil {
		t.Fatal("validator accepted an unknown key")
	}
	claim := &controlClaimFile{Seq: 1, ID: triageG1ID}
	if got := pendingClaimRefusals(claim, []pendingOp{op}); len(got) != 1 {
		t.Fatalf("a retry found %d refusals, want 1", len(got))
	}
}

// L15: a set for an unknown key is refused before the drain touches the queue.
func TestTriageG1UnknownSocketKeyLeavesTheQueueAlone(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	if err := os.Mkdir(controlClaimPath(dir, 1, triageG1ID), 0o700); err != nil { // stops the drain
		t.Fatal(err)
	}
	queue := writeQueueFile(t, dir, `[{"op":"set","key":"no_such_key","value":"q"}]`)
	before, _ := os.ReadFile(queue)
	state := newControlState()
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "no_such_key", Value: "v"}); resp.OK {
		t.Fatal("set of an unknown key succeeded")
	}
	after, err := os.ReadFile(queue)
	if err != nil || string(after) != string(before) {
		t.Fatalf("the refused set changed the queue: before %q after %q (%v)", before, after, err)
	}
}

// The drain keeps a receipted claim it cannot read and still applies the fresh
// queue behind it.
func TestTriageG1DrainKeepsAnUnreadableReceiptedClaimAndAppliesTheQueue(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	kept := controlClaimPath(dir, 1, triageG1ID)
	if err := os.Mkdir(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	queue := writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"x"}]`)
	state := newControlState()
	state.appliedClaims = &controlAppliedClaims{HighWater: 1, Receipts: []controlClaimReceipt{{Seq: 1, ID: triageG1ID}}}

	drain := state.drainControlQueue(queue)
	if drain.Stopped || drain.FreshClaimFailed {
		t.Fatalf("the drain stopped behind a receipted claim: %+v", drain)
	}
	if v, ok := state.get("node_name"); !ok || v != "x" {
		t.Fatalf("the fresh queue was not applied: %q %v", v, ok)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("the unreadable receipted claim must be kept: %v", err)
	}
	if state.claimReceipts() == nil || len(state.claimReceipts().Receipts) < 1 {
		t.Fatal("the kept claim's receipt was dropped")
	}
}
