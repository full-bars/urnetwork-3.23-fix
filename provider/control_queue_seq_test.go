package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// A claimed file whose contents were lost (a power cut, a hand edit) is a valid
// name at sequence 1 that does not parse as ops. The next claim must not reuse
// sequence 1: two files with one sequence wedged every later drain. The next
// start must still apply the valid claim that sits above it.
func TestMalformedClaimDoesNotWedgeTheQueue(t *testing.T) {
	_, dir := queueTestHome(t)
	const id = "00112233445566778899aabbccddeeff"
	if err := os.WriteFile(controlClaimPath(dir, 1, id), []byte("garbage"), 0o600); err != nil {
		t.Fatalf("write malformed claim: %v", err)
	}
	writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"x"}]`)

	// Crash after the claim: the new claim survives on disk, unapplied.
	controlClaimStageHook = func(stage string, _ *controlClaimFile) error {
		if stage == controlClaimAfterClaim {
			return errors.New("simulated crash")
		}
		return nil
	}
	t.Cleanup(func() { controlClaimStageHook = nil })
	mergePendingOverrides(newControlState())
	controlClaimStageHook = nil

	claims, err := listControlClaims(dir)
	if err != nil {
		t.Fatalf("listControlClaims after the crash: %v", err)
	}
	if len(claims) != 2 {
		t.Fatalf("claims = %+v, want the malformed file and the new claim above its sequence", claims)
	}
	for _, c := range claims {
		if c.Seq == 1 && c.ID != id {
			t.Fatalf("a new claim reused sequence 1 next to the malformed file: %+v", claims)
		}
	}

	for i := 0; i < 2; i++ {
		restarted, err := loadControlState()
		if err != nil {
			t.Fatalf("loadControlState: %v", err)
		}
		mergePendingOverrides(restarted)
		if v, ok := restarted.get("node_name"); !ok || v != "x" {
			t.Fatalf("restart %d: claimed node_name=x never applied (%q %v)", i, v, ok)
		}
	}
}

// A receipted claimed file is kept only until its refusals are archived, so it
// cannot replay. It must not count toward the bound of live claims, or a
// permanently broken archive would stop new batches after a few refusals.
func TestClaimBoundIgnoresReceiptedClaims(t *testing.T) {
	_, dir := queueTestHome(t)
	queue := writeQueueFile(t, dir, `[{"op":"set","key":"proxy_url_max","value":"7"}]`)
	receipts := &controlAppliedClaims{HighWater: maxLiveControlClaims}
	for seq := 1; seq <= maxLiveControlClaims; seq++ {
		id := fmt.Sprintf("%032x", seq)
		if err := os.WriteFile(controlClaimPath(dir, uint64(seq), id), []byte("[]"), 0o600); err != nil {
			t.Fatalf("write claim %d: %v", seq, err)
		}
		receipts.Receipts = append(receipts.Receipts, controlClaimReceipt{Seq: uint64(seq), ID: id})
	}
	claim, err := claimControlQueue(queue, receipts, nil)
	if err != nil {
		t.Fatalf("a receipted claimed file stopped a new claim: %v", err)
	}
	if claim.Seq != maxLiveControlClaims+1 {
		t.Fatalf("new claim sequence = %d, want %d", claim.Seq, maxLiveControlClaims+1)
	}
}

// A hand-made name in the claim namespace carries a sequence but is not a
// claimed file. It must neither stop the queue nor have its number reused.
func TestStrayClaimNameDoesNotWedgeTheQueue(t *testing.T) {
	_, dir := queueTestHome(t)
	stray := filepath.Join(dir, controlClaimPrefix+"00000000000000000007")
	if err := os.WriteFile(stray, []byte("junk"), 0o600); err != nil {
		t.Fatalf("write stray claim name: %v", err)
	}
	writeQueueFile(t, dir, `[{"op":"set","key":"node_name","value":"x"}]`)

	mergePendingOverrides(newControlState())
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if v, ok := reloaded.get("node_name"); !ok || v != "x" {
		t.Fatalf("a stray name with the claim prefix blocked the queue: node_name=%q %v", v, ok)
	}
	receipts := reloaded.appliedClaims
	if receipts == nil || len(receipts.Receipts) != 1 || receipts.Receipts[0].Seq != 8 {
		t.Fatalf("claim sequence = %+v, want 8 (past the stray name's 7)", receipts)
	}
	if _, err := os.Stat(stray); err != nil {
		t.Fatalf("the stray name was removed: %v", err)
	}
}
