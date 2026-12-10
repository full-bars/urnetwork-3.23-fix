package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// A failed persist must leave nothing of the batch in memory: if the values
// stayed, the next persist (a socket set, or the periodic write) would commit
// them without the receipt that proves the claimed batch landed, and the next
// start would apply the file again on top of the newer acknowledged value.
func TestMergeFailedPersistRollsBackValuesAndReceipts(t *testing.T) {
	home, dir := queueTestHome(t)
	writePendingOverrides(t, home, `[{"op":"set","key":"proxy_url_max","value":"7"}]`)
	// A directory where provider_state.json belongs makes persist's rename
	// fail deterministically, without depending on permissions the test user
	// may bypass.
	statePathAsDir := filepath.Join(dir, "provider_state.json")
	if err := os.Mkdir(statePathAsDir, 0o700); err != nil {
		t.Fatalf("plant state path directory: %v", err)
	}

	state := newControlState()
	if applied := mergePendingOverrides(state); len(applied) != 0 {
		t.Fatalf("a batch that could not be persisted reported %+v as applied", applied)
	}
	if v, ok := state.get("proxy_url_max"); ok {
		t.Fatalf("failed persist left the value in memory as %q", v)
	}
	if receipts := state.claimReceipts(); receipts != nil && len(receipts.Receipts) != 0 {
		t.Fatalf("failed persist left the receipt in memory: %+v", receipts)
	}
	claims, err := listControlClaims(dir)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claimed files after the failed persist = %+v (err %v), want the batch kept", claims, err)
	}

	// Clear the obstruction and persist the rolled-back state: it must carry
	// neither the batch's value nor a receipt for it.
	if err := os.Remove(statePathAsDir); err != nil {
		t.Fatalf("remove planted state path: %v", err)
	}
	if err := state.persist(); err != nil {
		t.Fatalf("persist after the rollback: %v", err)
	}
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if v, ok := reloaded.get("proxy_url_max"); ok {
		t.Fatalf("the rolled-back value was committed by a later persist: %q", v)
	}
	if reloaded.appliedClaims != nil && len(reloaded.appliedClaims.Receipts) != 0 {
		t.Fatalf("a receipt was committed without its values: %+v", reloaded.appliedClaims)
	}

	// The claimed file is still the record of the batch, so the next read
	// applies it and commits value and receipt together.
	if applied := mergePendingOverrides(state); len(applied) != 1 || applied[0].Value != "7" {
		t.Fatalf("retry applied %+v, want the queued op", applied)
	}
	reloaded, err = loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if v, ok := reloaded.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("value after the retry = %q (%v), want 7", v, ok)
	}
	if reloaded.appliedClaims == nil || len(reloaded.appliedClaims.Receipts) != 1 {
		t.Fatalf("receipt after the retry = %+v, want one", reloaded.appliedClaims)
	}
}

// The archive is keyed by (claim id, index) and written before the persist, so
// a batch that archives and then fails to persist is retried without appending
// its refusals twice.
func TestRefusalArchiveIsIdempotentAcrossAPersistRetry(t *testing.T) {
	home, dir := queueTestHome(t)
	writePendingOverrides(t, home,
		`[{"op":"set","key":"proxy_url_max","value":"7"},{"op":"set","key":"not-a-real-key","value":"x"}]`)
	statePathAsDir := filepath.Join(dir, "provider_state.json")
	if err := os.Mkdir(statePathAsDir, 0o700); err != nil {
		t.Fatalf("plant state path directory: %v", err)
	}

	state := newControlState()
	mergePendingOverrides(state)
	recorded := readRejectedArchive(t, dir)
	if len(recorded) != 1 || recorded[0].Key != "not-a-real-key" || recorded[0].Index != 1 || recorded[0].ClaimID == "" {
		t.Fatalf("archive after the failed persist = %+v, want the one refusal keyed by claim and index", recorded)
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 1 {
		t.Fatalf("claimed files after the failed persist = %+v (err %v), want the batch kept", claims, err)
	}

	// The retry archives the same batch again. The entry must not double.
	if err := os.Remove(statePathAsDir); err != nil {
		t.Fatalf("remove planted state path: %v", err)
	}
	mergePendingOverrides(state)
	recorded = readRejectedArchive(t, dir)
	if len(recorded) != 1 {
		t.Fatalf("archive after the retry = %+v, want the single entry", recorded)
	}
	if recorded[0].ClaimID == "" || recorded[0].Index != 1 {
		t.Fatalf("archive entry lost its claim identity: %+v", recorded[0])
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 0 {
		t.Fatalf("claimed files after the committed retry = %+v (err %v), want none", claims, err)
	}
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("value after the committed retry = %q (%v), want 7", v, ok)
	}
}

// A delete that fails leaves a receipted claimed file. The next merge must
// remove it without applying it again: the receipt is the proof it landed.
func TestClaimDeleteFailureLeavesAReceiptedFileTheNextMergeRemoves(t *testing.T) {
	home, dir := queueTestHome(t)
	writePendingOverrides(t, home, `[{"op":"set","key":"proxy_url_max","value":"7"}]`)

	attempts := 0
	controlClaimStageHook = func(stage string, claim *controlClaimFile) error {
		if stage == controlClaimBeforeDelete {
			attempts++
			return os.ErrPermission
		}
		return nil
	}
	t.Cleanup(func() { controlClaimStageHook = nil })

	state := newControlState()
	if applied := mergePendingOverrides(state); len(applied) != 1 {
		t.Fatalf("applied = %+v, want the queued op", applied)
	}
	if attempts != 1 {
		t.Fatalf("delete injection ran %d times, want 1", attempts)
	}
	claimPath := onlyClaimPath(t, dir)

	// The value and the receipt are durable, so a restart deletes the file
	// instead of replaying it.
	controlClaimStageHook = nil
	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("persisted value = %q (%v), want 7", v, ok)
	}
	if applied := mergePendingOverrides(restarted); len(applied) != 0 {
		t.Fatalf("restart replayed the receipted batch: %+v", applied)
	}
	if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
		t.Fatalf("receipted claimed file survived the restart merge: %v", err)
	}
	if receipts := restarted.claimReceipts(); receipts != nil && len(receipts.Receipts) != 0 {
		t.Fatalf("receipt for a removed file was kept in memory: %+v", receipts)
	}
}

// No more than maxLiveControlClaims claimed files may be live at once; at the
// bound the merge refuses to claim and leaves the fresh queue where it is.
func TestClaimBoundOfEightRefusesANewClaim(t *testing.T) {
	home, dir := queueTestHome(t)
	queue := writePendingOverrides(t, home, `[{"op":"set","key":"proxy_url_max","value":"7"}]`)
	for seq := 1; seq <= maxLiveControlClaims; seq++ {
		id := fmt.Sprintf("%032x", seq)
		if err := os.WriteFile(controlClaimPath(dir, uint64(seq), id), []byte("[]"), 0o600); err != nil {
			t.Fatalf("write claim %d: %v", seq, err)
		}
	}
	if _, err := claimControlQueue(queue, nil, nil); err == nil {
		t.Fatal("claimed a batch at the bound of live claimed files")
	} else if !strings.Contains(err.Error(), "bound of 8") {
		t.Fatalf("refusal does not name the bound: %v", err)
	}
	if _, err := os.Stat(queue); err != nil {
		t.Fatalf("the fresh queue was moved at the bound: %v", err)
	}

	// Below the bound the reason is the ordering invariant, not the bound.
	if err := os.Remove(controlClaimPath(dir, 8, fmt.Sprintf("%032x", 8))); err != nil {
		t.Fatalf("remove claim: %v", err)
	}
	if _, err := claimControlQueue(queue, nil, nil); err == nil {
		t.Fatal("claimed a batch while an older claimed file remained")
	} else if !strings.Contains(err.Error(), "older claimed queue files remain") {
		t.Fatalf("refusal does not name the older claim: %v", err)
	}
}

// A receipt is kept exactly as long as its claimed file exists. Once the file is
// gone the high-water mark alone keeps the sequence monotonic, so the receipt is
// dropped and the envelope cannot grow with every batch ever applied.
func TestClaimReceiptsAreKeptOnlyWhileTheFileExists(t *testing.T) {
	_, dir := queueTestHome(t)
	const idLive = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const idGone = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if err := os.WriteFile(controlClaimPath(dir, 1, idLive), []byte("[]"), 0o600); err != nil {
		t.Fatalf("write live claim: %v", err)
	}
	state := newControlState()
	state.appliedClaims = &controlAppliedClaims{
		HighWater: 2,
		Receipts:  []controlClaimReceipt{{Seq: 1, ID: idLive}, {Seq: 2, ID: idGone}},
	}
	if dropped := state.pruneClaimReceipts(dir); dropped != 1 {
		t.Fatalf("pruned %d receipts, want only the one whose file is gone", dropped)
	}
	if receipts := state.claimReceipts(); len(receipts.Receipts) != 1 || receipts.Receipts[0].ID != idLive {
		t.Fatalf("receipts after the prune = %+v, want only the live file's", receipts)
	}

	// The merge commits nothing here, but it removes the receipted live file
	// and its receipt with it.
	if applied := mergePendingOverrides(state); len(applied) != 0 {
		t.Fatalf("merge applied %+v, want nothing", applied)
	}
	if receipts := state.claimReceipts(); receipts != nil && len(receipts.Receipts) != 0 {
		t.Fatalf("receipts after the file was removed = %+v, want none", receipts)
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 0 {
		t.Fatalf("claimed files = %+v (err %v), want none", claims, err)
	}
	if err := state.persist(); err != nil {
		t.Fatalf("persist: %v", err)
	}
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if reloaded.appliedClaims == nil || reloaded.appliedClaims.HighWater != 2 {
		t.Fatalf("high-water after the prune = %+v, want 2", reloaded.appliedClaims)
	}
	if len(reloaded.appliedClaims.Receipts) != 0 {
		t.Fatalf("persisted receipts = %+v, want none", reloaded.appliedClaims.Receipts)
	}
}

// Claimed files are applied in sequence order, not in readdir or name order,
// and the fresh queue is claimed and applied last. An operator's two batches
// therefore land in the order the commands were accepted.
func TestMergeAppliesClaimedFilesInSequenceOrder(t *testing.T) {
	home, dir := queueTestHome(t)
	const idEarly = "11111111111111111111111111111111"
	const idLate = "22222222222222222222222222222222"
	if err := os.WriteFile(controlClaimPath(dir, 2, idLate),
		[]byte(`[{"op":"set","key":"proxy_url_max","value":"9"}]`), 0o600); err != nil {
		t.Fatalf("write second claim: %v", err)
	}
	if err := os.WriteFile(controlClaimPath(dir, 1, idEarly),
		[]byte(`[{"op":"set","key":"proxy_url_max","value":"7"}]`), 0o600); err != nil {
		t.Fatalf("write first claim: %v", err)
	}
	writePendingOverrides(t, home, `[{"op":"set","key":"proxy_url_max","value":"11"}]`)

	state := newControlState()
	applied := mergePendingOverrides(state)

	var values []string
	for _, op := range applied {
		values = append(values, op.Value)
	}
	if len(values) != 3 || values[0] != "7" || values[1] != "9" || values[2] != "11" {
		t.Fatalf("applied order = %v, want 7, 9, 11", values)
	}
	if v, ok := state.get("proxy_url_max"); !ok || v != "11" {
		t.Fatalf("final value = %q (%v), want the last batch's 11", v, ok)
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 0 {
		t.Fatalf("claimed files after the batches = %+v (err %v), want none", claims, err)
	}
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if reloaded.appliedClaims == nil || reloaded.appliedClaims.HighWater != 3 {
		t.Fatalf("high-water after three batches = %+v, want 3", reloaded.appliedClaims)
	}
}
