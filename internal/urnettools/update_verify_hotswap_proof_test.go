package urnettools

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// hotSwapProofTrigger is a fixed trigger instant for the proof tests so
// takeover-timestamp comparisons are deterministic.
var hotSwapProofTrigger = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

// TestTakeoverProofConfirms pins the pure comparison rule: a triggered
// HotSwap is confirmed only when the answering provider reports the target
// version, took_over_hotswap=true, AND an instance id different from the
// pre-trigger snapshot. An instance change without the flag (a plain
// systemd restart) never confirms. Wall-clock takeover times are never
// compared.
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
		{"instance changed with flag", takeoverProof{BuildVersion: tag, InstanceID: "inst-candidate", PID: 200, TookOverHotSwap: true, TakeoverAt: trig.Add(time.Minute)}, true},
		{"instance changed without flag", takeoverProof{BuildVersion: tag, InstanceID: "inst-candidate", PID: 200}, false},
		{"same instance with flag after trigger", takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 200, TookOverHotSwap: true, TakeoverAt: trig.Add(time.Minute)}, false},
		{"wrong version", takeoverProof{BuildVersion: "v0.0.0-old", InstanceID: "inst-candidate", PID: 200, TookOverHotSwap: true, TakeoverAt: trig.Add(time.Minute)}, false},
		{"old provider no instance", takeoverProof{BuildVersion: tag, PID: 200}, false},
		{"takeover before trigger same instance", takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100, TookOverHotSwap: true, TakeoverAt: trig.Add(-time.Hour)}, false},
	}
	for _, tc := range cases {
		if got := takeoverProofConfirms(tc.now, before, tag); got != tc.want {
			t.Errorf("%s: takeoverProofConfirms = %v, want %v", tc.name, got, tc.want)
		}
	}

	// No pre-trigger instance snapshot (the query failed before the
	// trigger): the parent PID known before the trigger is the anchor.
	// The takeover timestamp must not be consulted — here it predates
	// the trigger (wall clock stepped back) and the answer still
	// confirms on flag + changed PID.
	anchor := takeoverProof{PID: 100}
	now := takeoverProof{BuildVersion: tag, InstanceID: "inst-candidate", PID: 200, TookOverHotSwap: true, TakeoverAt: trig.Add(-time.Hour)}
	if !takeoverProofConfirms(now, anchor, tag) {
		t.Error("flag + PID anchor with empty instance snapshot: want true")
	}
	now.PID = 100 // same PID (execve) and no instance anchor to compare
	if takeoverProofConfirms(now, anchor, tag) {
		t.Error("flag + same PID with empty instance snapshot: want false")
	}
	now.PID = 200
	now.TookOverHotSwap = false
	if takeoverProofConfirms(now, anchor, tag) {
		t.Error("no takeover flag and empty instance snapshot: want false")
	}
	now.TookOverHotSwap = true
	if takeoverProofConfirms(now, takeoverProof{}, tag) {
		t.Error("no anchor at all in the pure check: want false (the loop supplies the parent PID anchor)")
	}

	// A pre-trigger snapshot that answered from a legacy provider (no
	// proof fields) anchors on the proof-capable reply itself: the
	// successor that now carries an instance id and the flag is post-trigger,
	// even when it kept the parent PID across a Docker execve.
	legacy := takeoverProof{BuildVersion: tag, snapshotAnswered: true, PID: 100}
	now = takeoverProof{BuildVersion: tag, InstanceID: "inst-new-image", PID: 100, TookOverHotSwap: true}
	if !takeoverProofConfirms(now, legacy, tag) {
		t.Error("legacy answered snapshot + proof-capable successor on the same PID: want true")
	}
	if takeoverProofConfirms(takeoverProof{BuildVersion: tag, PID: 100}, legacy, tag) {
		t.Error("legacy answered snapshot + legacy reply without proof fields: want false")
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

	err := verifyRestartLoopWithProof(p, cfg, true, "", parentProof)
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

	err := verifyRestartLoopWithProof(p, cfg, true, "", before)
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

	err := verifyRestartLoopWithProof(p, cfg, true, "", parentProof)
	if err == nil {
		t.Fatal("preflight candidate must not confirm takeover")
	}
	if !strings.Contains(err.Error(), "takeover is not confirmed") {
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

	err := verifyRestartLoopWithProof(p, cfg, true, "", parentProof)
	if err == nil {
		t.Fatal("takeover predating the trigger must not confirm this handoff")
	}
	if !strings.Contains(err.Error(), "takeover is not confirmed") {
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
	p := testProvider("/home/user/.urnetwork", 100)
	cfg := testConfig(tag)
	verifyPidIsAliveFn = func(pid int) bool { return false }
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) { return takeoverProof{}, false }
	verifyDiscoverFn = func() []Provider { return nil }

	before := takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100}
	err := verifyRestartLoopWithProof(p, cfg, true, "", before)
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

	err := verifyRestartLoopWithProof(p, cfg, true, "", parentProof)
	if err == nil {
		t.Fatal("hung candidate (parent still serving) must not confirm takeover")
	}
	if !strings.Contains(err.Error(), "takeover is not confirmed") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestUpdateVerification_HotSwapNoSnapshotConfirmsByPIDAnchorWithoutWallClock
// pins the empty-snapshot path: when the pre-trigger query failed, a
// successor confirms on took_over_hotswap plus a PID different from the
// parent PID known before the trigger — never on a wall-clock comparison.
// The takeover timestamp here predates the trigger (the wall clock stepped
// backwards between trigger and socket bind) and must not matter.
func TestUpdateVerification_HotSwapNoSnapshotConfirmsByPIDAnchorWithoutWallClock(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.3"
	trig := hotSwapProofTrigger
	p := testProvider("/home/user/.urnetwork", 100)
	cfg := testConfig(tag)

	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		return takeoverProof{BuildVersion: tag, InstanceID: "inst-candidate", PID: 200, TookOverHotSwap: true, TakeoverAt: trig.Add(-time.Hour)}, true
	}
	verifyDiscoverFn = func() []Provider {
		rp := testProvider(p.StateDir, 100)
		rp.BinaryDeleted = true
		return []Provider{rp}
	}

	err := verifyRestartLoopWithProof(p, cfg, true, "", takeoverProof{})
	if err != nil {
		t.Fatalf("flag + changed PID must confirm without a snapshot and without wall-clock comparison, got: %v", err)
	}
}

// TestUpdateVerification_HotSwapOldProviderKeepsTodayBehavior pins the
// fallback: a provider that predates the proof fields (socket answers
// with an empty instance) verifies exactly as before, here through the
// readable-image path.
func TestUpdateVerification_HotSwapOldProviderKeepsTodayBehavior(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.3"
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

	err := verifyRestartLoopWithProof(p, cfg, true, "", takeoverProof{snapshotAnswered: true})
	if err != nil {
		t.Fatalf("old provider without proof fields must keep today's behavior, got: %v", err)
	}
}

// TestUpdateVerification_HotSwapRestartWithoutFlagNotConfirmed pins rule
// 1 at the loop level: systemd restarts the provider after the trigger
// window opens, so a normally started replacement answers with a new
// instance id and the target version — but took_over_hotswap is false.
// That is a restart, never a HotSwap success: no success recorded, no
// backup prune, verification fails.
func TestUpdateVerification_HotSwapRestartWithoutFlagNotConfirmed(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.3"
	p := testProvider("/home/user/.urnetwork", 100)
	cfg := testConfig(tag)
	recorded := false
	verifyRecordSuccessFn = func(string) { recorded = true }
	verifyPidIsAliveFn = func(pid int) bool { return true }

	parentProof := takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100}
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		// Fresh instance from the restart, but no takeover flag.
		return takeoverProof{BuildVersion: tag, InstanceID: "inst-restarted", PID: 200}, true
	}
	verifyDiscoverFn = func() []Provider {
		return []Provider{testProvider(p.StateDir, 200)}
	}
	verifyRunningImageHandleFn = func(pid int) (string, error) { return "/proc/200/exe", nil }
	verifyProviderVersionFn = func(binary string) string { return tag }

	err := verifyRestartLoopWithProof(p, cfg, true, "", parentProof)
	if err == nil {
		t.Fatal("a restart without took_over_hotswap must never confirm a HotSwap")
	}
	if recorded {
		t.Error("HotSwap success must not be recorded for a plain restart")
	}
}

// TestUpdateVerification_HotSwapProofCapableLaterTimeoutsNeverConfirmByImage
// pins rule 2: the pre-trigger reply carried an instance id, so this
// provider supports proof. When later proof queries time out, the
// candidate's readable target image must not confirm either — only a
// provider without the field uses the old behavior.
func TestUpdateVerification_HotSwapProofCapableLaterTimeoutsNeverConfirmByImage(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.3"
	p := testProvider("/home/user/.urnetwork", 100)
	cfg := testConfig(tag)
	verifyPidIsAliveFn = func(pid int) bool { return true }

	parentProof := takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100}
	calls := 0
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		calls++
		if calls <= 2 {
			return parentProof, true
		}
		return takeoverProof{}, false // socket queries time out from now on
	}
	verifyDiscoverFn = func() []Provider {
		return []Provider{testProvider(p.StateDir, 200)}
	}
	verifyRunningImageHandleFn = func(pid int) (string, error) { return "/proc/200/exe", nil }
	verifyProviderVersionFn = func(binary string) string { return tag }

	err := verifyRestartLoopWithProof(p, cfg, true, "", parentProof)
	if err == nil {
		t.Fatal("image evidence alone must never confirm for a proof-capable provider, even when later queries time out")
	}
	if !strings.Contains(err.Error(), "not confirmed") {
		t.Fatalf("expected a not-confirmed report, got: %v", err)
	}
}

// TestUpdateVerification_HotSwapProofCapableLaterTimeoutsNeverConfirmByStamp
// pins rule 2 for the stamp/socket-version fallback: same proof-capable
// pre-trigger snapshot and later proof timeouts, but now the running
// image is unreadable and only the started-after-swap + stamp evidence
// could confirm. It must not.
func TestUpdateVerification_HotSwapProofCapableLaterTimeoutsNeverConfirmByStamp(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.3"
	p := testProvider("/home/user/.urnetwork", 100)
	// A real installed binary so its mtime (swapTime) is known and the
	// stamp fallback can actually fire.
	p, _ = setupHotSwapRollbackFiles(t, p)
	cfg := testConfig(tag)
	verifyPidIsAliveFn = func(pid int) bool { return true }

	parentProof := takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100}
	calls := 0
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		calls++
		if calls <= 2 {
			return parentProof, true
		}
		return takeoverProof{}, false
	}
	verifyDiscoverFn = func() []Provider {
		return []Provider{testProvider(p.StateDir, 200)}
	}
	verifyRunningImageHandleFn = func(pid int) (string, error) {
		return "", errTestImageUnreadable
	}
	verifyProcessStartedAfterFn = func(pid int, swapTime time.Time) (bool, error) { return true, nil }
	verifyProviderVersionReadOnlyFn = func(binary string) string { return tag }

	err := verifyRestartLoopWithProof(p, cfg, true, "", parentProof)
	if err == nil {
		t.Fatal("stamp evidence alone must never confirm for a proof-capable provider, even when later queries time out")
	}
	if !strings.Contains(err.Error(), "not confirmed") {
		t.Fatalf("expected a not-confirmed report, got: %v", err)
	}
}

// setupHotSwapRollbackFiles creates a real installed binary (new content)
// and a real backup (old content) so a rollback would visibly replace the
// installed binary. It returns the provider with Binary pointing at the
// installed file plus the backup path.
func setupHotSwapRollbackFiles(t *testing.T, p Provider) (Provider, string) {
	t.Helper()
	dir := t.TempDir()
	binPath := filepath.Join(dir, "provider")
	backupPath := filepath.Join(dir, "provider.bak")
	if err := os.WriteFile(binPath, []byte("new-binary\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backupPath, []byte("old-binary\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	p.Binary = binPath
	return p, backupPath
}

func assertBinaryNotRolledBack(t *testing.T, binPath string) {
	t.Helper()
	got, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new-binary\n" {
		t.Errorf("installed binary was rolled back (content %q); want it untouched", got)
	}
}

func TestUpdateVerification_HotSwapFailedSnapshotOldOrTimeoutNoRollback(t *testing.T) {
	for _, reachable := range []bool{false, true} {
		t.Run(fmt.Sprintf("reachable=%t", reachable), func(t *testing.T) {
			stubVerifyLoop(t)
			tag := "v3.23.0-fix.37.3"
			p, backup := setupHotSwapRollbackFiles(t, testProvider("/home/user/.urnetwork", 100))
			recorded, pruned := false, false
			verifyRecordSuccessFn = func(string) { recorded = true }
			verifyPruneBackupsFn = func(string, int) { pruned = true }
			verifyPidIsAliveFn = func(int) bool { return true }
			verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
				return takeoverProof{BuildVersion: tag, PID: 100}, reachable
			}
			verifyDiscoverFn = func() []Provider { return []Provider{testProvider(p.StateDir, 200)} }
			verifyRunningImageHandleFn = func(int) (string, error) { return "/proc/200/exe", nil }
			verifyProviderVersionFn = func(string) string { return tag }

			err := verifyRestartLoopWithProof(p, testConfig(tag), true, backup, takeoverProof{})
			if err == nil || !strings.Contains(err.Error(), "takeover is not confirmed") || !strings.Contains(err.Error(), "not rolled back") {
				t.Errorf("expected not confirmed without rollback, got %v", err)
			}
			if recorded || pruned {
				t.Errorf("unconfirmed takeover recorded=%t pruned=%t", recorded, pruned)
			}
			assertBinaryNotRolledBack(t, p.Binary)
		})
	}
}

// TestUpdateVerification_HotSwapProofCapableUnreachableNotConfirmedNoRollback
// pins rule 3: the provider supports proof (pre-trigger instance id) but
// its socket cannot be reached at the end of the window — the successor
// took traffic but its socket bind failed, or it is still draining. The
// takeover is reported not confirmed WITHOUT rolling back the binary,
// and the message says to check urnet-tools status.
func TestUpdateVerification_HotSwapProofCapableUnreachableNotConfirmedNoRollback(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.3"
	p := testProvider("/home/user/.urnetwork", 100)
	p, backup := setupHotSwapRollbackFiles(t, p)
	cfg := testConfig(tag)
	verifyPidIsAliveFn = func(pid int) bool { return true }
	verifyProviderVersionFn = func(binary string) string { return tag }

	parentProof := takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100}
	calls := 0
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		calls++
		if calls == 1 {
			return parentProof, true
		}
		return takeoverProof{}, false // unreachable for the rest of the window
	}
	verifyDiscoverFn = func() []Provider { return nil }

	err := verifyRestartLoopWithProof(p, cfg, true, backup, parentProof)
	if err == nil {
		t.Fatal("unreachable proof-capable provider must not confirm")
	}
	for _, want := range []string{"takeover is not confirmed", "not rolled back", "urnet-tools status"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in error: %v", want, err)
		}
	}
	assertBinaryNotRolledBack(t, p.Binary)
}

// TestUpdateVerification_HotSwapNoSnapshotSamePIDNotConfirmedNoRollback
// pins rule 4's fallback branch: the pre-trigger snapshot failed (empty
// proof), and the answering successor kept the parent PID (execve) with
// took_over_hotswap set. With no parent instance to compare and no PID
// change, wall clocks must not be consulted to force a confirmation —
// the takeover is reported not confirmed without rolling back.
func TestUpdateVerification_HotSwapNoSnapshotSamePIDNotConfirmedNoRollback(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.3"
	trig := hotSwapProofTrigger
	p := testProvider("/home/user/.urnetwork", 100)
	p, backup := setupHotSwapRollbackFiles(t, p)
	cfg := testConfig(tag)
	verifyPidIsAliveFn = func(pid int) bool { return true }
	verifyProviderVersionFn = func(binary string) string { return tag }

	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		// Same PID as the parent (execve), flag set, but the wall-clock
		// takeover time predates the trigger and no instance anchor was
		// captured before the trigger.
		return takeoverProof{BuildVersion: tag, InstanceID: "inst-new-image", PID: 100, TookOverHotSwap: true, TakeoverAt: trig.Add(-time.Hour)}, true
	}
	verifyDiscoverFn = func() []Provider {
		rp := testProvider(p.StateDir, 100)
		rp.BinaryDeleted = true
		return []Provider{rp}
	}

	err := verifyRestartLoopWithProof(p, cfg, true, backup, takeoverProof{})
	if err == nil {
		t.Fatal("same-PID successor with no pre-trigger instance anchor must not confirm on wall-clock comparison")
	}
	for _, want := range []string{"takeover is not confirmed", "not rolled back", "urnet-tools status"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in error: %v", want, err)
		}
	}
	assertBinaryNotRolledBack(t, p.Binary)
}

// A legacy (pre-proof) provider answering the pre-trigger snapshot, then a
// Docker in-place execve to a proof-capable binary on the same PID: the
// successor's socket reply (new instance id + flag) must confirm.
func TestUpdateVerification_HotSwapLegacySnapshotSamePIDExecveConfirms(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.4"
	p := testProvider("/home/user/.urnetwork", 100)
	cfg := testConfig(tag)
	recorded := false
	verifyRecordSuccessFn = func(string) { recorded = true }
	verifyDiscoverFn = func() []Provider {
		rp := testProvider(p.StateDir, 100)
		rp.BinaryDeleted = true
		return []Provider{rp}
	}
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		return takeoverProof{BuildVersion: tag, InstanceID: "inst-new-image", PID: 100, TookOverHotSwap: true}, true
	}
	legacySnapshot := takeoverProof{BuildVersion: tag, snapshotAnswered: true, PID: 100}
	if err := verifyRestartLoopWithProof(p, cfg, true, "", legacySnapshot); err != nil {
		t.Fatalf("legacy snapshot -> proof-capable same-PID execve: %v", err)
	}
	if !recorded {
		t.Fatal("success was not recorded")
	}
}

// A takeover that lands after the main verification loop's last poll (the
// successor ACKs while the retiring parent is draining) must still confirm
// during the bounded settle window instead of rolling the binary back.
func TestUpdateVerification_HotSwapLateConfirmationAfterWindow(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.4"
	p, backup := setupHotSwapRollbackFiles(t, testProvider("/home/user/.urnetwork", 100))
	cfg := testConfig(tag)
	recorded := false
	verifyRecordSuccessFn = func(string) { recorded = true }
	parentProof := takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100}
	successorProof := takeoverProof{BuildVersion: tag, InstanceID: "inst-candidate", PID: 200, TookOverHotSwap: true}
	calls := 0
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		calls++
		if calls <= 40 {
			return parentProof, true
		}
		return successorProof, true
	}
	verifyDiscoverFn = func() []Provider { return nil }

	if err := verifyRestartLoopWithProof(p, cfg, true, backup, parentProof); err != nil {
		t.Fatalf("late takeover after the main window must confirm, got: %v", err)
	}
	if calls != 41 {
		t.Fatalf("expected the confirmation on the first settle poll (call 41), got %d calls", calls)
	}
	if !recorded {
		t.Error("expected late HotSwap success to be recorded")
	}
	assertBinaryNotRolledBack(t, p.Binary)
}

// A downgrade from a proof-capable provider to an older target that predates
// the takeover-proof fields: the legacy successor's socket reply names the
// target version without proof fields and must confirm the handoff.
func TestUpdateVerification_HotSwapDowngradeToLegacyTargetConfirms(t *testing.T) {
	stubVerifyLoop(t)

	parentTag := "v3.23.0-fix.37.4"
	targetTag := "v3.23.0-fix.37.3"
	p := testProvider("/home/user/.urnetwork", 100)
	cfg := testConfig(targetTag)
	recorded := false
	verifyRecordSuccessFn = func(string) { recorded = true }
	parentProof := takeoverProof{BuildVersion: parentTag, InstanceID: "inst-parent", PID: 100}
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		return takeoverProof{BuildVersion: targetTag, PID: 200}, true
	}
	verifyDiscoverFn = func() []Provider { return nil }

	if err := verifyRestartLoopWithProof(p, cfg, true, "", parentProof); err != nil {
		t.Fatalf("downgrade to a legacy target must confirm from the legacy socket reply, got: %v", err)
	}
	if !recorded {
		t.Error("expected downgrade success to be recorded")
	}
}

// A legacy successor reply without a PID must not report the retiring parent's
// PID as the successor PID; the message says the PID is unknown instead.
func TestUpdateVerification_HotSwapDowngradeLegacyWithoutPID(t *testing.T) {
	stubVerifyLoop(t)

	parentTag := "v3.23.0-fix.37.4"
	targetTag := "v3.23.0-fix.37.3"
	p := testProvider("/home/user/.urnetwork", 100)
	cfg := testConfig(targetTag)
	parentProof := takeoverProof{BuildVersion: parentTag, InstanceID: "inst-parent", PID: 100}
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		return takeoverProof{BuildVersion: targetTag}, true
	}
	verifyDiscoverFn = func() []Provider { return nil }

	var err error
	out := captureStdout(t, func() {
		err = verifyRestartLoopWithProof(p, cfg, true, "", parentProof)
	})
	if err != nil {
		t.Fatalf("downgrade without successor PID must still confirm, got: %v", err)
	}
	if !strings.Contains(out, "pid unknown") {
		t.Errorf("expected pid unknown in output, got: %s", out)
	}
	if strings.Contains(out, "pid 100;") {
		t.Errorf("reported retiring parent PID as successor PID: %s", out)
	}
}

// The candidate never took over (a new binary that dies in preflight): the
// parent answers every poll, the last one included, with the instance the
// pre-trigger snapshot saw. The binary on disk is what the next restart runs,
// so the previous one is restored, for a provider with takeover proof as for
// one without it.
func TestUpdateVerification_HotSwapParentStillServingRollsBack(t *testing.T) {
	stubVerifyLoop(t)

	parentTag, tag := "v3.23.0-fix.37.4", "v3.23.0-fix.37.5"
	p, backup := setupHotSwapRollbackFiles(t, testProvider("/home/user/.urnetwork", 100))
	cfg := testConfig(tag)
	verifyProviderVersionFn = func(string) string { return parentTag }
	recorded, pruned, declined := false, false, ""
	verifyRecordSuccessFn = func(string) { recorded = true }
	verifyPruneBackupsFn = func(string, int) { pruned = true }
	verifyRecordDeclineFn = func(_, reason string) { declined = reason }
	parentProof := takeoverProof{snapshotAnswered: true, BuildVersion: parentTag, InstanceID: "inst-parent", PID: 100}
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) { return parentProof, true }
	verifyDiscoverFn = func() []Provider { return nil }

	err := verifyRestartLoopWithProof(p, cfg, true, backup, parentProof)
	if err == nil || !strings.Contains(err.Error(), "takeover is not confirmed") || !strings.Contains(err.Error(), "previous binary restored") {
		t.Fatalf("want an unconfirmed takeover with the previous binary restored, got: %v", err)
	}
	if got, err := os.ReadFile(p.Binary); err != nil || string(got) != "old-binary\n" {
		t.Errorf("installed binary = %q, %v; want the previous one, the parent still serves on it", got, err)
	}
	if recorded || pruned || declined != "takeover_failed" {
		t.Errorf("recorded=%t pruned=%t declined=%q; want only a takeover_failed decline", recorded, pruned, declined)
	}
}

// A parent that answered earlier polls is no evidence once the socket goes
// silent: the successor may have taken traffic without its socket. Only the
// newest answer decides the rollback.
func TestUpdateVerification_HotSwapParentThenSilentNoRollback(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.5"
	p, backup := setupHotSwapRollbackFiles(t, testProvider("/home/user/.urnetwork", 100))
	parentProof := takeoverProof{snapshotAnswered: true, BuildVersion: "v3.23.0-fix.37.4", InstanceID: "inst-parent", PID: 100}
	calls := 0
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		calls++
		return parentProof, calls <= 44 // 40 window polls, then all but the last of 5 settle polls
	}
	verifyDiscoverFn = func() []Provider { return nil }

	err := verifyRestartLoopWithProof(p, testConfig(tag), true, backup, parentProof)
	if calls != 45 {
		t.Fatalf("the socket was asked %d times, want 45: the silent poll must be the last", calls)
	}
	if err == nil || !strings.Contains(err.Error(), "not rolled back") {
		t.Fatalf("want an unconfirmed takeover without a rollback, got: %v", err)
	}
	assertBinaryNotRolledBack(t, p.Binary)
}

// A provider without takeover proof, updated to a version without it too: the
// version string on the socket has no pid or instance behind it, so it does not
// confirm by itself. The peer-checked evidence still does.
func TestUpdateVerification_HotSwapLegacyToLegacyNeedsPeerEvidence(t *testing.T) {
	targetTag := "v3.23.0-fix.37.3"
	legacySnapshot := takeoverProof{snapshotAnswered: true, BuildVersion: "v3.23.0-fix.37.2"}
	for _, peerProved := range []bool{false, true} {
		t.Run(fmt.Sprintf("peerProved=%t", peerProved), func(t *testing.T) {
			stubVerifyLoop(t)
			p := testProvider("/home/user/.urnetwork", 100)
			recorded := false
			verifyRecordSuccessFn = func(string) { recorded = true }
			verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
				return takeoverProof{BuildVersion: targetTag}, true
			}
			verifyDiscoverFn = func() []Provider { return []Provider{testProvider(p.StateDir, 200)} }
			verifyRunningImageHandleFn = func(int) (string, error) { return "", errTestImageUnreadable }
			verifySocketVersionFn = func(Provider, int) (string, bool) { return targetTag, peerProved }

			err := verifyRestartLoopWithProof(p, testConfig(targetTag), true, "", legacySnapshot)
			if confirmed := err == nil; confirmed != peerProved || recorded != peerProved {
				t.Fatalf("confirmed=%t recorded=%t, want both %t (err %v)", confirmed, recorded, peerProved, err)
			}
		})
	}
}

// A different provider instance already answering the socket must prevent a
// rollback even while the old PID is still alive and verification timed out.
func TestUpdateVerification_HotSwapDifferentInstanceNoRollback(t *testing.T) {
	stubVerifyLoop(t)

	tag := "v3.23.0-fix.37.4"
	p := testProvider("/home/user/.urnetwork", 100)
	p, backup := setupHotSwapRollbackFiles(t, p)
	cfg := testConfig(tag)
	verifyPidIsAliveFn = func(pid int) bool { return true }
	verifyProviderVersionFn = func(binary string) string { return tag }
	parentProof := takeoverProof{BuildVersion: tag, InstanceID: "inst-parent", PID: 100}
	verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) {
		// Another instance owns the socket but did not report a completed
		// takeover (for example a restarted successor), so verification
		// cannot confirm yet.
		return takeoverProof{BuildVersion: tag, InstanceID: "inst-other", PID: 200}, true
	}
	verifyDiscoverFn = func() []Provider { return nil }

	err := verifyRestartLoopWithProof(p, cfg, true, backup, parentProof)
	if err == nil {
		t.Fatal("unconfirmed takeover must fail")
	}
	if !strings.Contains(err.Error(), "different provider instance") || !strings.Contains(err.Error(), "not rolled back") {
		t.Fatalf("want different-instance no-rollback error, got: %v", err)
	}
	assertBinaryNotRolledBack(t, p.Binary)
}

// providerTakeoverProofFromSocket decodes a proof-capable version reply and a
// legacy reply without proof fields over a real local unix socket.
func TestProviderTakeoverProofFromSocketRoundTrip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix control socket round trip is not used on Windows")
	}
	for _, tc := range []struct {
		name     string
		reply    string
		wantID   string
		wantFlag bool
	}{
		{"proof capable", `{"ok":true,"build_version":"v3.23.0-fix.37.4","instance_id":"inst-1","pid":42,"took_over_hotswap":true}` + "\n", "inst-1", true},
		{"missing version", `{"ok":true}` + "\n", "", false},
		{"legacy", `{"ok":true,"build_version":"v3.23.0-fix.31.2"}` + "\n", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ln, err := net.Listen("unix", filepath.Join(dir, "provider.sock"))
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				line, _ := bufio.NewReader(conn).ReadString('\n')
				if !strings.Contains(line, `"version"`) {
					return
				}
				_, _ = conn.Write([]byte(tc.reply))
			}()
			proof, ok := providerTakeoverProofFromSocket(Provider{StateDir: dir})
			<-done
			if tc.name == "missing version" {
				if ok {
					t.Fatal("empty answer accepted as a legacy snapshot")
				}
				return
			}
			if !ok {
				t.Fatal("providerTakeoverProofFromSocket returned ok=false")
			}
			if proof.InstanceID != tc.wantID || proof.TookOverHotSwap != tc.wantFlag {
				t.Fatalf("proof = %+v, want instance %q flag %t", proof, tc.wantID, tc.wantFlag)
			}
			if tc.name == "proof capable" && proof.PID != 42 {
				t.Fatalf("PID = %d, want 42", proof.PID)
			}
		})
	}
}

func TestUpdateVerification_LegacyParentNeedsPeerEvidenceToRestore(t *testing.T) {
	const old, target = "v3.23.0-fix.37.2", "v3.23.0-fix.37.3"
	for _, tc := range []struct {
		name, peer string
		restore    bool
	}{
		{"silent", "", false}, {"successor", target, false}, {"parent", old, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubVerifyLoop(t)
			p, backup := setupHotSwapRollbackFiles(t, testProvider(t.TempDir(), 100))
			verifyDiscoverFn = func() []Provider { return nil }
			verifyPidIsAliveFn = func(int) bool { return true }
			verifyProviderVersionFn = func(string) string { return old }
			verifyTakeoverProofFn = func(Provider) (takeoverProof, bool) { return takeoverProof{BuildVersion: tc.peer}, tc.peer != "" }
			verifySocketVersionFn = func(_ Provider, pid int) (string, bool) { return tc.peer, pid == 100 && tc.peer != "" }
			err := verifyRestartLoopWithProof(p, testConfig(target), true, backup, takeoverProof{snapshotAnswered: true, BuildVersion: old})
			if err == nil || strings.Contains(err.Error(), "previous binary restored") != tc.restore {
				t.Fatalf("restore=%v, got %v", tc.restore, err)
			}
			if !tc.restore {
				assertBinaryNotRolledBack(t, p.Binary)
			}
		})
	}
}

func TestUpdateVerification_StampCannotOverridePeer(t *testing.T) {
	stubVerifyLoop(t)
	p, _ := setupHotSwapRollbackFiles(t, testProvider(t.TempDir(), 100))
	cfg := testConfig("v3.23.0-fix.37.3")
	verifyDiscoverFn = func() []Provider { return []Provider{testProvider(p.StateDir, 200)} }
	verifyRunningImageHandleFn = func(int) (string, error) { return "", errTestImageUnreadable }
	verifyProcessStartedAfterFn = func(int, time.Time) (bool, error) { return true, nil }
	verifyProviderVersionReadOnlyFn = func(string) string { return cfg.Tag }
	verifySocketVersionFn = func(Provider, int) (string, bool) { return "older", true }
	if err := verifyRestartLoop(p, cfg, false, ""); err == nil {
		t.Fatal("disk stamp overrode running version")
	}
}
