package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// controlOverlayFixture lays out the three sources the planner has to combine:
// a persisted envelope with one batch already receipted, two claimed files (the
// first receipted, the second not) and a fresh queue. The effective overlay is
// proxy_url_max=11 from the queue, node_name=nyc from the late claim, gogc
// cleared by it, and profile kept from the envelope: only the receipted claim
// also sets it, so a replay of that claim would show.
func controlOverlayFixture(t *testing.T) (home, dir string) {
	t.Helper()
	home, dir = queueTestHome(t)
	envelope := `{"version":2,"values":{"proxy_url_max":"3","gogc":"50","profile":"lowmem"},` +
		`"applied_claims":{"high_water":1,"receipts":[{"seq":1,"id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]}}`
	if err := os.WriteFile(filepath.Join(dir, "provider_state.json"), []byte(envelope), 0o600); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if err := os.WriteFile(controlClaimPath(dir, 1, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		[]byte(`[{"op":"set","key":"proxy_url_max","value":"9"},{"op":"set","key":"profile","value":"eco"}]`), 0o600); err != nil {
		t.Fatalf("write receipted claim: %v", err)
	}
	if err := os.WriteFile(controlClaimPath(dir, 2, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
		[]byte(`[{"op":"set","key":"node_name","value":"nyc"},{"op":"clear","key":"gogc"}]`), 0o600); err != nil {
		t.Fatalf("write late claim: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pending_overrides.json"),
		[]byte(`[{"op":"set","key":"proxy_url_max","value":"11"},{"op":"set","key":"ramlogs","value":"on"}]`), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}
	return home, dir
}

func controlOverlayFixtureEnvelope(t *testing.T, dir string) (map[string]string, *controlAppliedClaims) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "provider_state.json"))
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var envelope controlStateEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatalf("parse state: %v", err)
	}
	return envelope.Values, envelope.AppliedClaims
}

// The read-only planner must not touch the files it plans, and the startup env
// seed must show the operator the same overlay the mutating merge would apply:
// one shared plan, so the value the log prints at boot is the value the merge
// commits.
func TestControlOverlayPlanIsReadOnlyAndAgreesWithTheSeed(t *testing.T) {
	_, dir := controlOverlayFixture(t)
	values, applied := controlOverlayFixtureEnvelope(t, dir)
	before := map[string][]byte{}
	for _, name := range []string{"provider_state.json", "pending_overrides.json",
		controlClaimPrefix + "00000000000000000001.aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		controlClaimPrefix + "00000000000000000002.bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		before[name] = data
	}

	overlay := controlOverlayValues(values, planControlOverlay(dir, applied), nil, nil)
	want := map[string]string{
		"proxy_url_max": "11",
		"node_name":     "nyc",
		"profile":       "lowmem",
		"ramlogs":       "on",
	}
	if !reflect.DeepEqual(overlay, want) {
		t.Fatalf("planned overlay = %v, want %v", overlay, want)
	}
	for name, data := range before {
		after, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("%s was removed by the planner: %v", name, err)
		}
		if string(after) != string(data) {
			t.Fatalf("the planner rewrote %s: %s", name, after)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "pending_overrides.rejected.json")); !os.IsNotExist(err) {
		t.Fatalf("the planner wrote an archive: %v", err)
	}

	// The seed reads the same plan.
	t.Setenv("URNETWORK_PROFILE", "")
	t.Setenv("URNETWORK_RAMLOGS", "")
	seedEnvFromControlState()
	if got := os.Getenv("URNETWORK_PROFILE"); got != "lowmem" {
		t.Fatalf("URNETWORK_PROFILE seeded as %q, want lowmem", got)
	}
	if got := os.Getenv("URNETWORK_RAMLOGS"); got != "1" {
		t.Fatalf("URNETWORK_RAMLOGS seeded as %q, want 1", got)
	}
}

// The mutating merge executes the same plan the seed folded, so the values it
// commits are exactly the overlay the seed showed. This is the agreement test
// between the read-only path and the real one.
func TestControlOverlayPlanAgreesWithTheMerge(t *testing.T) {
	_, dir := controlOverlayFixture(t)
	values, applied := controlOverlayFixtureEnvelope(t, dir)
	overlay := controlOverlayValues(values, planControlOverlay(dir, applied), nil, nil)

	state, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverrides(state)

	merged := map[string]string{}
	for key := range overlay {
		if v, ok := state.get(key); ok {
			merged[key] = v
		}
	}
	if !reflect.DeepEqual(merged, overlay) {
		t.Fatalf("merge result = %v, want the planned overlay %v", merged, overlay)
	}
	if v, ok := state.get("gogc"); ok {
		t.Fatalf("the plan cleared gogc but the merge kept %q", v)
	}
	// The receipted batch contributed nothing and its file is gone.
	if v, ok := state.get("profile"); !ok || v != "lowmem" {
		t.Fatalf("profile = %q (%v), want the persisted lowmem, not the receipted eco", v, ok)
	}
	if v, ok := state.get("proxy_url_max"); !ok || v != "11" {
		t.Fatalf("proxy_url_max = %q (%v), want the queue's 11, not the receipted 9", v, ok)
	}
	if claims, err := listControlClaims(dir); err != nil || len(claims) != 0 {
		t.Fatalf("claimed files after the merge = %+v (err %v), want none", claims, err)
	}

	// A restart agrees too: nothing is left to apply.
	restarted, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	if applied := mergePendingOverrides(restarted); len(applied) != 0 {
		t.Fatalf("restart replayed %+v", applied)
	}
	if v, ok := restarted.get("proxy_url_max"); !ok || v != "11" {
		t.Fatalf("restart proxy_url_max = %q (%v), want 11", v, ok)
	}
}
