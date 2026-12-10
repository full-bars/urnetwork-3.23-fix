package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A queue holds oom_cap=on then oom_cap=shadow and 800 stands in
// oom_cap.json. The merge stores every op before it runs any effect, so the
// live state holds the final shadow while the on op's effect runs. The effect
// took its own mode for the decision but the reporting helpers read the mode
// from the live state, so it said no automatic cap was standing while 800 was
// saved and would bind again as soon as the mode is on.
func TestListenTimeOomCapOnReportsTheStandingCapUnderShadow(t *testing.T) {
	withTempHome(t)
	t.Setenv("URNETWORK_OOM_CAP", "")

	oomDir, err := oomCapDir()
	if err != nil {
		t.Fatalf("oomCapDir: %v", err)
	}
	if err := os.MkdirAll(oomDir, 0o700); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(oomDir, "oom_cap.json")
	if err := oomWriteJSON(statePath, oomCapState{Cap: 800, Reductions: []int64{1000}}); err != nil {
		t.Fatal(err)
	}

	state := newControlState()
	orig := globalControlState
	globalControlState = state
	t.Cleanup(func() { globalControlState = orig })

	queuePath, err := providerStatePath("pending_overrides.json")
	if err != nil {
		t.Fatalf("pending path: %v", err)
	}
	queue := `[{"op":"set","key":"oom_cap","value":"on"},{"op":"set","key":"oom_cap","value":"shadow"}]`
	if err := os.WriteFile(queuePath, []byte(queue), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}

	var lines []string
	origHook := importantLogHook
	importantLogHook = func(line string) { lines = append(lines, line) }
	t.Cleanup(func() { importantLogHook = origHook })

	applyMergedOverrideEffects(state, mergePendingOverrides(state))

	if v, ok := state.get("oom_cap"); !ok || v != "shadow" {
		t.Fatalf("final queued value = %q (%v), want shadow", v, ok)
	}
	log := strings.Join(lines, "")
	if strings.Contains(log, "no automatic cap is standing") {
		t.Errorf("the on op reported no automatic cap while 800 stands in oom_cap.json: %q", log)
	}
	if !strings.Contains(log, "automatic cap 800") {
		t.Errorf("the on op did not name the standing 800 cap: %q", log)
	}
}
