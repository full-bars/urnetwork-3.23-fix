package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The reviewer's case: a valid claimed batch sits before a fresh queue that
// cannot parse. The start's read-only seed folds the batch, so the merge must
// apply it too; before this the merge applied nothing and the environment the
// process started with named a profile the state did not have.
func TestSeedAndMergeAgreeOnAStoppedPlan(t *testing.T) {
	_, dir := queueTestHome(t)
	if err := os.WriteFile(controlClaimPath(dir, 1, "00112233445566778899aabbccddeeff"), []byte(`[{"op":"set","key":"profile","value":"lowmem"}]`), 0o600); err != nil {
		t.Fatalf("write claim: %v", err)
	}
	writeQueueFile(t, dir, `not json`)
	t.Setenv("URNETWORK_PROFILE", "")
	seedEnvFromControlState()
	state := newControlState()
	mergePendingOverrides(state)
	merged, _ := state.get("profile")
	seeded := os.Getenv("URNETWORK_PROFILE")
	if merged != "lowmem" {
		t.Fatalf("merge profile = %q, want lowmem", merged)
	}
	if merged != seeded {
		t.Fatalf("seed URNETWORK_PROFILE=%q but merge profile=%q", seeded, merged)
	}
}

// The agreement test's stopped-plan case: the plan stops at a malformed fresh
// queue, and the read-only overlay and the mutating merge must agree on every
// batch before the stop. Before this the seed folded the batch and the merge
// skipped it.
func TestControlOverlayPlanAgreesWithTheMergeOnAStoppedPlan(t *testing.T) {
	_, dir := queueTestHome(t)
	if err := os.WriteFile(filepath.Join(dir, "provider_state.json"),
		[]byte(`{"version":2,"values":{"proxy_url_max":"3"}}`), 0o600); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if err := os.WriteFile(controlClaimPath(dir, 1, "11111111111111111111111111111111"),
		[]byte(`[{"op":"set","key":"profile","value":"lowmem"},{"op":"clear","key":"proxy_url_max"}]`), 0o600); err != nil {
		t.Fatalf("write claim: %v", err)
	}
	writeQueueFile(t, dir, `not json`)

	data, err := os.ReadFile(filepath.Join(dir, "provider_state.json"))
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var envelope controlStateEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatalf("parse state: %v", err)
	}
	overlay := controlOverlayValues(envelope.Values, planControlOverlay(dir, envelope.AppliedClaims), envelope.Superseded, envelope.SupersededKeys)
	if got := overlay["profile"]; got != "lowmem" {
		t.Fatalf("planned profile = %q, want lowmem", got)
	}
	if v, ok := overlay["proxy_url_max"]; ok {
		t.Fatalf("planned proxy_url_max = %q, want the claim's clear", v)
	}

	t.Setenv("URNETWORK_PROFILE", "")
	seedEnvFromControlState()
	if seeded := os.Getenv("URNETWORK_PROFILE"); seeded != overlay["profile"] {
		t.Fatalf("seed profile = %q, want the planned %q", seeded, overlay["profile"])
	}

	state, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(state)
	if got, _ := state.get("profile"); got != overlay["profile"] {
		t.Fatalf("merge profile = %q, want the planned %q", got, overlay["profile"])
	}
	if v, ok := state.get("proxy_url_max"); ok {
		t.Fatalf("merge kept proxy_url_max = %q, the plan cleared it", v)
	}
	// The malformed queue is still the stop, and the older batch was consumed
	// exactly once.
	if _, err := os.Stat(filepath.Join(dir, controlQueueFile)); err != nil {
		t.Fatalf("the malformed queue was removed: %v", err)
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 0 {
		t.Fatalf("claims after the merge = %+v (err %v), want none", claims, err)
	}
	if applied := mergePendingOverrides(state); len(applied) != 0 {
		t.Fatalf("second merge replayed %+v", applied)
	}
}
