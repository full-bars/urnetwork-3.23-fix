package urnettools

import (
	"strings"
	"testing"
	"time"
)

// hotSwapProofTrigger is a fixed trigger instant for the proof tests so
// takeover-timestamp comparisons are deterministic.
var hotSwapProofTrigger = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

// TestTakeoverProofConfirms pins the pure comparison rule: a triggered
// HotSwap is confirmed only when the answering provider reports the target
// version AND (its instance differs from the pre-trigger snapshot OR it
// completed a takeover after the trigger).
func TestTakeoverProofConfirms(t *testing.T) {
	tag := "v3.23.0-fix.37.3"
	trig := hotSwapProofTrigger
	before := takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100}

	cases := []struct {
		name string
		now  takeoverProof
		want bool
	}{
		{"parent still serving", takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100}, false},
		{"instance changed", takeoverProof{BuildVersion: tag, InstanceID: "inst-candidate", PID: 200, TookOverHotSwap: true, TakeoverAt: trig.Add(time.Minute)}, true},
		{"instance changed without flag", takeoverProof{BuildVersion: tag, InstanceID: "inst-candidate", PID: 200}, true},
		{"wrong version", takeoverProof{BuildVersion: "v0.0.0-old", InstanceID: "inst-candidate", PID: 200, TookOverHotSwap: true, TakeoverAt: trig.Add(time.Minute)}, false},
		{"old provider no instance", takeoverProof{BuildVersion: tag, PID: 200}, false},
		{"takeover before trigger", takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100, TookOverHotSwap: true, TakeoverAt: trig.Add(-time.Hour)}, false},
		{"takeover after trigger", takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100, TookOverHotSwap: true, TakeoverAt: trig.Add(time.Minute)}, true},
	}
	for _, tc := range cases {
		if got := takeoverProofConfirms(tc.now, before, trig, tag); got != tc.want {
			t.Errorf("%s: takeoverProofConfirms = %v, want %v", tc.name, got, tc.want)
		}
	}

	// No pre-trigger snapshot (the query failed before the trigger): only
	// the takeover-after-trigger clause can confirm.
	now := takeoverProof{BuildVersion: tag, InstanceID: "inst-candidate", PID: 200, TookOverHotSwap: true, TakeoverAt: trig.Add(time.Minute)}
	if !takeoverProofConfirms(now, takeoverProof{}, trig, tag) {
		t.Error("takeover after trigger with empty snapshot: want true")
	}
	now.TookOverHotSwap = false
	if takeoverProofConfirms(now, takeoverProof{}, trig, tag) {
		t.Error("no takeover flag and no snapshot instance: want false")
	}
}

// TestUpdateVerification_HotSwapSameVersionConfirmedByInstanceChange is
// the reported bug: a same-version HotSwap lands, but verification says
// takeover is not confirmed because the (deduped) discovery view never
// shows a matchable candidate row. The successor's socket answer — same
// version, new instance — must confirm on its own.
func TestUpdateVerification_HotSwapSameVersionConfirmedByInstanceChange(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.3"
	trig := hotSwapProofTrigger
	p := testProvider("/home/user/.urnetwork", 100)
	cfg := testConfig(tag)
	recorded := false
	verifyRecordSuccessFn = func(string) { recorded = true }

	parentProof := takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100}
	successorProof := takeoverProof{BuildVersion: tag, InstanceID: "inst-candidate", PID: 200, TookOverHotSwap: true, TakeoverAt: trig.Add(30 * time.Second)}
	calls := 0
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		calls++
		if calls <= 2 {
			return parentProof, true // parent still serving (preflight/drain)
		}
		return successorProof, true
	}

	// Discovery only ever shows the retiring parent (binary deleted) —
	// the candidate is invisible to the loop, as in the shakedown log.
	verifyDiscoverFn = func() []Provider {
		rp := testProvider(p.StateDir, 100)
		rp.BinaryDeleted = true
		return []Provider{rp}
	}

	err := verifyRestartLoopWithProof(p, cfg, true, "", parentProof, trig)
	if err != nil {
		t.Fatalf("same-version takeover must confirm via socket instance change, got: %v", err)
	}
	if !recorded {
		t.Error("expected HotSwap success to be recorded")
	}
}

// TestUpdateVerification_HotSwapExecveSamePIDConfirmedByInstanceChange
// pins the Docker in-place execve path: the successor keeps the parent's
// PID, so every PID-based landmark (pid change, process start time) is
// blind. Only the fresh process instance on the socket proves takeover.
func TestUpdateVerification_HotSwapExecveSamePIDConfirmedByInstanceChange(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.3"
	trig := hotSwapProofTrigger
	p := testProvider("/home/user/.urnetwork", 100)
	cfg := testConfig(tag)

	before := takeoverProof{BuildVersion: tag, InstanceID: "inst-old-image", PID: 100}
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		// Same PID 100 (execve), new instance from the new process image.
		return takeoverProof{BuildVersion: tag, InstanceID: "inst-new-image", PID: 100, TookOverHotSwap: true, TakeoverAt: trig.Add(10 * time.Second)}, true
	}
	verifyDiscoverFn = func() []Provider {
		return []Provider{testProvider(p.StateDir, 100)}
	}
	// Image unreadable and every pre-existing fallback blind: same PID,
	// process start time predates the swap (execve preserves it).
	verifyRunningImageHandleFn = func(pid int) (string, error) {
		return "", errTestImageUnreadable
	}

	err := verifyRestartLoopWithProof(p, cfg, true, "", before, trig)
	if err != nil {
		t.Fatalf("execve same-PID takeover must confirm via socket instance change, got: %v", err)
	}
}

var errTestImageUnreadable = &testImageError{}

type testImageError struct{}

func (*testImageError) Error() string { return "image unreadable" }

// TestUpdateVerification_HotSwapPreflightCandidateNotConfirmed pins the
// false-success guard: while the candidate is still in preflight, its
// (readable) image already carries the target version, so image evidence
// alone must not confirm — the socket still answers from the parent.
func TestUpdateVerification_HotSwapPreflightCandidateNotConfirmed(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.3"
	trig := hotSwapProofTrigger
	p := testProvider("/home/user/.urnetwork", 100)
	cfg := testConfig(tag)
	declined := false
	verifyRecordDeclineFn = func(stateDir, reason string) {
		declined = true
		if reason != "takeover_failed" {
			t.Errorf("expected decline reason 'takeover_failed', got %q", reason)
		}
	}
	verifyPidIsAliveFn = func(pid int) bool { return true }

	parentProof := takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100}
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		return parentProof, true // parent still owns the socket
	}
	// The preflight candidate is visible with the target image.
	verifyDiscoverFn = func() []Provider {
		return []Provider{testProvider(p.StateDir, 200)}
	}
	verifyRunningImageHandleFn = func(pid int) (string, error) { return "/proc/200/exe", nil }
	verifyProviderVersionFn = func(binary string) string { return tag }

	err := verifyRestartLoopWithProof(p, cfg, true, "", parentProof, trig)
	if err == nil {
		t.Fatal("preflight candidate must not confirm takeover")
	}
	if !strings.Contains(err.Error(), "could not confirm HotSwap") {
		t.Fatalf("unexpected error: %v", err)
	}
	if !declined {
		t.Error("expected takeover_failed decline to be recorded")
	}
}

// TestUpdateVerification_HotSwapStaleTakeoverFlagNotConfirmed pins the
// case where the PARENT is itself an earlier HotSwap successor: its
// takeover flag is real but predates this trigger, so it must not
// confirm this handoff, and its socket answer must suppress the
// preflight candidate's image evidence.
func TestUpdateVerification_HotSwapStaleTakeoverFlagNotConfirmed(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.3"
	trig := hotSwapProofTrigger
	p := testProvider("/home/user/.urnetwork", 100)
	cfg := testConfig(tag)
	verifyPidIsAliveFn = func(pid int) bool { return true }

	parentProof := takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100, TookOverHotSwap: true, TakeoverAt: trig.Add(-time.Hour)}
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) { return parentProof, true }
	verifyDiscoverFn = func() []Provider {
		return []Provider{testProvider(p.StateDir, 200)}
	}
	verifyRunningImageHandleFn = func(pid int) (string, error) { return "/proc/200/exe", nil }
	verifyProviderVersionFn = func(binary string) string { return tag }

	err := verifyRestartLoopWithProof(p, cfg, true, "", parentProof, trig)
	if err == nil {
		t.Fatal("takeover predating the trigger must not confirm this handoff")
	}
	if !strings.Contains(err.Error(), "could not confirm HotSwap") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestUpdateVerification_HotSwapCandidateExitedNotConfirmed pins the
// dead-candidate case: the socket goes silent and no provider row ever
// matches, so verification must fail (and, the old PID's probe failing,
// must not roll back).
func TestUpdateVerification_HotSwapCandidateExitedNotConfirmed(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.3"
	trig := hotSwapProofTrigger
	p := testProvider("/home/user/.urnetwork", 100)
	cfg := testConfig(tag)
	verifyPidIsAliveFn = func(pid int) bool { return false }
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) { return takeoverProof{}, false }
	verifyDiscoverFn = func() []Provider { return nil }

	before := takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100}
	err := verifyRestartLoopWithProof(p, cfg, true, "", before, trig)
	if err == nil {
		t.Fatal("exited candidate must not confirm takeover")
	}
	if !strings.Contains(err.Error(), "takeover is not confirmed") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestUpdateVerification_HotSwapHungCandidateNotConfirmed pins the hung
// case: the parent keeps serving (socket answers with the pre-trigger
// instance) forever, so verification times out unconfirmed.
func TestUpdateVerification_HotSwapHungCandidateNotConfirmed(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.3"
	trig := hotSwapProofTrigger
	p := testProvider("/home/user/.urnetwork", 100)
	cfg := testConfig(tag)
	verifyPidIsAliveFn = func(pid int) bool { return true }

	parentProof := takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100}
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) { return parentProof, true }
	verifyDiscoverFn = func() []Provider {
		rp := testProvider(p.StateDir, 100)
		rp.BinaryDeleted = true
		return []Provider{rp}
	}

	err := verifyRestartLoopWithProof(p, cfg, true, "", parentProof, trig)
	if err == nil {
		t.Fatal("hung candidate (parent still serving) must not confirm takeover")
	}
	if !strings.Contains(err.Error(), "could not confirm HotSwap") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestUpdateVerification_HotSwapTakeoverTimestampConfirmsWithoutSnapshot
// pins the empty-snapshot path: when the pre-trigger query failed, a
// successor whose takeover completed after the trigger still confirms.
func TestUpdateVerification_HotSwapTakeoverTimestampConfirmsWithoutSnapshot(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.3"
	trig := hotSwapProofTrigger
	p := testProvider("/home/user/.urnetwork", 100)
	cfg := testConfig(tag)

	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		return takeoverProof{BuildVersion: tag, InstanceID: "inst-candidate", PID: 200, TookOverHotSwap: true, TakeoverAt: trig.Add(30 * time.Second)}, true
	}
	verifyDiscoverFn = func() []Provider {
		rp := testProvider(p.StateDir, 100)
		rp.BinaryDeleted = true
		return []Provider{rp}
	}

	err := verifyRestartLoopWithProof(p, cfg, true, "", takeoverProof{}, trig)
	if err != nil {
		t.Fatalf("takeover after trigger must confirm without a snapshot, got: %v", err)
	}
}

// TestUpdateVerification_HotSwapOldProviderKeepsTodayBehavior pins the
// fallback: a provider that predates the proof fields (socket answers
// with an empty instance) verifies exactly as before, here through the
// readable-image path.
func TestUpdateVerification_HotSwapOldProviderKeepsTodayBehavior(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.3"
	trig := hotSwapProofTrigger
	p := testProvider("/home/user/.urnetwork", 100)
	cfg := testConfig(tag)

	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		return takeoverProof{BuildVersion: tag, PID: 200}, true // no instance field
	}
	verifyDiscoverFn = func() []Provider {
		return []Provider{testProvider(p.StateDir, 200)}
	}
	verifyRunningImageHandleFn = func(pid int) (string, error) { return "/proc/200/exe", nil }
	verifyProviderVersionFn = func(binary string) string { return tag }

	err := verifyRestartLoopWithProof(p, cfg, true, "", takeoverProof{}, trig)
	if err != nil {
		t.Fatalf("old provider without proof fields must keep today's behavior, got: %v", err)
	}
}
