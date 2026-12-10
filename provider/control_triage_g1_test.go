package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const triageG1ID = "00112233445566778899aabbccddeeff"

// inconclusiveStatDir returns a directory path under which every Stat fails
// with ENOTDIR. Such an error says nothing about whether a claimed file exists.
func inconclusiveStatDir(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

func setInconclusiveClaimStat(path string) func() {
	previous := controlClaimStat
	controlClaimStat = func(got string) (os.FileInfo, error) {
		if got == path {
			return nil, fmt.Errorf("injected stat error: %w", fs.ErrPermission)
		}
		return previous(got)
	}
	return func() { controlClaimStat = previous }
}

// L4, L23, L39, L56, G77, G90: a Stat error that is not "does not exist" must
// keep the receipt of a claim that may still be on disk.
func TestTriageG1ReceiptKeptWhenStatIsInconclusive(t *testing.T) {
	dir := inconclusiveStatDir(t)
	statPath := controlClaimPath(dir, 1, triageG1ID)
	restore := setInconclusiveClaimStat(statPath)
	_, statErr := controlClaimStat(statPath)
	if statErr == nil || os.IsNotExist(statErr) {
		restore()
		t.Fatalf("fixture error = %v, want a non-missing Stat error", statErr)
	}
	state := newControlState()
	state.appliedClaims = &controlAppliedClaims{HighWater: 1, Receipts: []controlClaimReceipt{{Seq: 1, ID: triageG1ID}}}
	if dropped := state.pruneClaimReceipts(dir); dropped != 0 {
		restore()
		t.Fatalf("a Stat error that does not prove absence dropped %d receipt(s)", dropped)
	}
	restore()
	// A confirmed absence still drops the receipt.
	if dropped := state.pruneClaimReceipts(t.TempDir()); dropped != 1 {
		t.Fatalf("a missing file must drop its receipt, dropped %d", dropped)
	}
}

// L5, L55, G76, G89: the same rule for the exact supersession records.
func TestTriageG1SupersessionRecordKeptWhenStatIsInconclusive(t *testing.T) {
	dir := inconclusiveStatDir(t)
	statPath := controlClaimPath(dir, 1, triageG1ID)
	restore := setInconclusiveClaimStat(statPath)
	_, statErr := controlClaimStat(statPath)
	if statErr == nil || os.IsNotExist(statErr) {
		restore()
		t.Fatalf("fixture error = %v, want a non-missing Stat error", statErr)
	}
	state := newControlState()
	state.superseded = []supersededControlOp{{Seq: 1, ID: triageG1ID, Index: 0, Key: "node_name"}}
	state.pruneSupersededOps(dir)
	if len(state.superseded) != 1 {
		restore()
		t.Fatalf("a Stat error that does not prove absence dropped the record: %+v", state.superseded)
	}
	restore()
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
	claimPath := unopenableClaim(t, dir)
	receipts := &controlAppliedClaims{HighWater: 1, Receipts: []controlClaimReceipt{{Seq: 1, ID: triageG1ID}}}
	queue := writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"x"}]`)

	plan := planControlOverlay(dir, receipts)
	if plan.StopErr != nil {
		t.Fatalf("plan stopped at a receipted claim: %v", plan.StopErr)
	}
	if len(plan.Batches) != 2 {
		t.Fatalf("plan = %+v, want the landed claim and the fresh queue", plan.Batches)
	}
	if b := plan.Batches[0]; !b.Landed || b.Claim == nil || b.Claim.Path != claimPath || b.ReadErr == nil {
		t.Fatalf("first batch = %+v, want %s landed with its read error", b, claimPath)
	}
	if _, err := claimControlQueue(queue, receipts, nil); err != nil {
		t.Fatalf("fresh claim blocked by a receipted, unreadable claim: %v", err)
	}
	if _, err := os.Lstat(claimPath); err != nil {
		t.Fatalf("the kept file must stay: %v", err)
	}
}

// unopenableClaim plants a claim that cannot be opened, whoever runs the test:
// a symlink that points at itself. A directory would not do, because the claim
// scan skips those on purpose.
func unopenableClaim(t *testing.T, dir string) string {
	t.Helper()
	path := controlClaimPath(dir, 1, triageG1ID)
	if err := os.Symlink(filepath.Base(path), path); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	return path
}

func TestTriageG1PlanDoesNotRetainLandedClaimOps(t *testing.T) {
	dir := t.TempDir()
	claim := controlClaimPath(dir, 1, triageG1ID)
	if err := os.WriteFile(claim, []byte(`[{"op":"set","key":"node_name","value":"landed"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	receipts := &controlAppliedClaims{HighWater: 1, Receipts: []controlClaimReceipt{{Seq: 1, ID: triageG1ID}}}
	plan := planControlOverlay(dir, receipts)
	if plan.StopErr != nil || len(plan.Batches) != 1 {
		t.Fatalf("landed claim plan = %+v, stop = %v", plan.Batches, plan.StopErr)
	}
	if !plan.Batches[0].Landed || plan.Batches[0].Claim == nil || len(plan.Batches[0].Ops) != 0 {
		t.Fatalf("landed claim retained decoded ops: %+v", plan.Batches[0])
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
	// Older unapplied claims refuse a new claim for a second reason too, so
	// the error has to be the bound's own.
	want := fmt.Sprintf("at the bound of %d", maxLiveControlClaims)
	if _, err := claimControlQueue(queue, nil, nil); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("the bound of live claims did not hold: err = %v, want %q", err, want)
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
	home := withTempHome(t)
	queue := writePendingOverrides(t, home, `[{"op":"set","key":"node_name","value":"queued"}]`)
	before, _ := os.ReadFile(queue)
	state := newControlState()
	if resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "no_such_key", Value: "v"}); resp.OK {
		t.Fatal("set of an unknown key succeeded")
	}
	after, err := os.ReadFile(queue)
	if err != nil || string(after) != string(before) {
		t.Fatalf("the refused set changed the queue: before %q after %q (%v)", before, after, err)
	}
	if value, ok := state.get("node_name"); ok {
		t.Fatalf("the queue was drained before socket key validation: node_name=%q", value)
	}
}

// The drain keeps a receipted claim it cannot read and still applies the fresh
// queue behind it.
func TestTriageG1DrainKeepsAnUnreadableReceiptedClaimAndAppliesTheQueue(t *testing.T) {
	_, dir := queueTestHome(t)
	kept := unopenableClaim(t, dir)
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
	if _, err := os.Lstat(kept); err != nil {
		t.Fatalf("the unreadable receipted claim must be kept: %v", err)
	}
	if state.claimReceipts() == nil || len(state.claimReceipts().Receipts) < 1 {
		t.Fatal("the kept claim's receipt was dropped")
	}
}
