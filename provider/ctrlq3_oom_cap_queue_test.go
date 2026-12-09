package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A queue holds oom_cap=off then oom_cap=on. The merge stores every op before
// it runs any live effect, so by the time the off effect runs the control state
// already holds the final on. Two socket commands act on off while off is the
// state, and that is what forgets the standing automatic cap; reading the state
// in the effect skipped the reset and left a days-old cap to bind again on the
// next on. The effect has to read the value its own op landed under.
func TestListenTimeOomCapOffThenOnForgetsTheStandingCap(t *testing.T) {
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
	queue := `[{"op":"set","key":"oom_cap","value":"off"},{"op":"set","key":"oom_cap","value":"on"}]`
	if err := os.WriteFile(queuePath, []byte(queue), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}
	applyMergedOverrideEffects(state, mergePendingOverrides(state))

	if v, ok := state.get("oom_cap"); !ok || v != "on" {
		t.Fatalf("final queued value = %q (%v), want on", v, ok)
	}
	var st oomCapState
	if !oomReadJSON(statePath, &st) {
		t.Fatal("oom_cap.json must stay readable")
	}
	if st.Cap != 0 {
		t.Fatalf("a queued off then on must forget the standing cap 800 the way two socket commands do; cap is %d", st.Cap)
	}
}

// The startup merge runs no live effects: the replays that follow it read the
// final stored values. The reset an off performs is not in any stored value, so
// the startup path has to run it itself.
func TestStartupMergeOomCapOffThenOnForgetsTheStandingCap(t *testing.T) {
	for name, tc := range map[string]struct {
		queue string
		want  int
	}{
		"off then on":    {`[{"op":"set","key":"oom_cap","value":"off"},{"op":"set","key":"oom_cap","value":"on"}]`, 0},
		"off then clear": {`[{"op":"set","key":"oom_cap","value":"off"},{"op":"clear","key":"oom_cap"}]`, 0},
		"on only":        {`[{"op":"set","key":"oom_cap","value":"on"}]`, 800},
	} {
		t.Run(name, func(t *testing.T) {
			_, dir := queueTestHome(t)
			t.Setenv("URNETWORK_OOM_CAP", "")
			statePath := filepath.Join(dir, "oom_cap.json")
			if err := oomWriteJSON(statePath, oomCapState{Cap: 800, Reductions: []int64{1000}}); err != nil {
				t.Fatal(err)
			}
			writeQueueFile(t, dir, tc.queue)
			mergePendingOverridesAtStartup(newControlState())
			var st oomCapState
			if !oomReadJSON(statePath, &st) {
				t.Fatal("oom_cap.json must stay readable")
			}
			if st.Cap != tc.want {
				t.Fatalf("standing cap = %d, want %d", st.Cap, tc.want)
			}
		})
	}
}
