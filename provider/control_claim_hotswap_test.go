package main

import (
	"os"
	"testing"
)

// A hot-swap hands the state directory to a successor that loads
// provider_state.json fresh. The receipts have to survive that reload and every
// persist on the way, or the successor sees a claimed file with no proof it
// landed and either replays it over a newer acknowledged value or leaves it in
// place forever.
func TestHotSwapReloadKeepsClaimReceipts(t *testing.T) {
	home, dir := queueTestHome(t)
	writePendingOverrides(t, home, `[{"op":"set","key":"proxy_url_max","value":"7"}]`)

	// A failed delete leaves the receipted claimed file behind, which is the
	// state a handoff can catch: the successor's merge has to remove it
	// without applying it again.
	controlClaimStageHook = func(stage string, claim *controlClaimFile) error {
		if stage == controlClaimBeforeDelete {
			return os.ErrPermission
		}
		return nil
	}
	t.Cleanup(func() { controlClaimStageHook = nil })
	parent := newControlState()
	mergePendingOverrides(parent)
	claimPath := onlyClaimPath(t, dir)
	if parent.appliedClaims == nil || len(parent.appliedClaims.Receipts) != 1 {
		t.Fatalf("parent receipts = %+v, want one", parent.appliedClaims)
	}

	// The successor loads the state the parent persisted. This is the hot-swap
	// reload: the receipts are part of the envelope, not of the process.
	controlClaimStageHook = nil
	successor, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if successor.appliedClaims == nil || successor.appliedClaims.HighWater != 1 ||
		len(successor.appliedClaims.Receipts) != 1 {
		t.Fatalf("successor receipts after the reload = %+v, want the parent's", successor.appliedClaims)
	}
	if v, ok := successor.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("successor value = %q (%v), want 7", v, ok)
	}

	// The takeover adopts the reloaded state in place (replaceAllWithMeta),
	// exactly as main.go does, and that adoption has to carry the receipts.
	live := newControlState()
	live.replaceAllWithMeta(successor.values, successor.meta, successor.appliedClaims)
	if live.appliedClaims == nil || len(live.appliedClaims.Receipts) != 1 {
		t.Fatalf("replaceAllWithMeta dropped the receipts: %+v", live.appliedClaims)
	}

	// A persist after the reload writes the successor's whole envelope,
	// receipts included: that is the half of the handoff a crash between two
	// persists would expose.
	if err := successor.persist(); err != nil {
		t.Fatalf("persist: %v", err)
	}
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if reloaded.appliedClaims == nil || len(reloaded.appliedClaims.Receipts) != 1 {
		t.Fatalf("receipts after a persist = %+v, want the claim receipt", reloaded.appliedClaims)
	}

	// A socket mutation now drains the receipted file itself: it is removed
	// without its ops being applied again, and the committed value stays.
	if resp := handleControlRequest(reloaded, controlRequest{Cmd: "set", Key: "node_name", Value: "nyc-1"}); !resp.OK {
		t.Fatalf("set after the reload was refused: %+v", resp)
	}
	if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
		t.Fatalf("the socket mutation left the receipted claimed file on disk: %v", err)
	}

	// The next merge has nothing to replay, and the values are the ones the
	// batches committed.
	if applied := mergePendingOverrides(reloaded); len(applied) != 0 {
		t.Fatalf("the successor replayed the receipted batch: %+v", applied)
	}
	if v, ok := reloaded.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("value after the successor's merge = %q (%v), want 7", v, ok)
	}
	if v, ok := reloaded.get("node_name"); !ok || v != "nyc-1" {
		t.Fatalf("node_name after the successor's merge = %q (%v), want nyc-1", v, ok)
	}

	// And a second restart still agrees: no claims, no queue, same values.
	second, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if applied := mergePendingOverrides(second); len(applied) != 0 {
		t.Fatalf("second restart replayed %+v", applied)
	}
	if v, ok := second.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("second restart proxy_url_max = %q (%v), want 7", v, ok)
	}
}
