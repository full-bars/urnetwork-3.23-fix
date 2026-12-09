package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The startup overlay must hold to the grammar the merge enforces. A queued
// value the merge refuses leaves the stored value in place, so the env the seed
// writes must come from the stored value too.
func TestSeedEnvSkipsQueuedOpsTheMergeRefuses(t *testing.T) {
	for name, queued := range map[string]string{
		"invalid value":  `[{"op":"set","key":"ramlogs","value":"invalid"}]`,
		"oversize value": `[{"op":"set","key":"ramlogs","value":"` + strings.Repeat("x", maxControlSetValue+1) + `"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := withTempHome(t)
			clearProfileRamlogsEnv(t)
			writeJSONFile(t, filepath.Join(dir, ".urnetwork", "provider_state.json"),
				`{"version":2,"values":{"ramlogs":"on"},"meta":{"ramlogs":{"source":"socket"}}}`)
			writeJSONFile(t, filepath.Join(dir, ".urnetwork", "pending_overrides.json"), queued)

			seedEnvFromControlState()

			if v := os.Getenv("URNETWORK_RAMLOGS"); v != "1" {
				t.Fatalf("URNETWORK_RAMLOGS = %q, want %q (the merge refuses the queued value and keeps ramlogs=on)", v, "1")
			}
		})
	}
}

// A valid queued value must still override the stored one.
func TestSeedEnvStillAppliesAValidQueuedOp(t *testing.T) {
	dir := withTempHome(t)
	clearProfileRamlogsEnv(t)
	writeJSONFile(t, filepath.Join(dir, ".urnetwork", "provider_state.json"),
		`{"version":2,"values":{"ramlogs":"on"},"meta":{"ramlogs":{"source":"socket"}}}`)
	writeJSONFile(t, filepath.Join(dir, ".urnetwork", "pending_overrides.json"), `[{"op":"set","key":"ramlogs","value":"off"}]`)

	seedEnvFromControlState()

	if v := os.Getenv("URNETWORK_RAMLOGS"); v != "0" {
		t.Fatalf("URNETWORK_RAMLOGS = %q, want %q", v, "0")
	}
}
