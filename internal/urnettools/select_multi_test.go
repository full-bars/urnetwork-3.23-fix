package urnettools

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// threeProviders is the canonical multi-provider fixture: taco's native,
// our beta, and our alpha — the exact shape of a busy taco box.
func threeProviders() []Provider {
	return []Provider{
		{User: "urnet", Unit: "urnetwork-native.service", Network: "mynetwork", StateDir: "/home/urnet/.urnetwork"},
		{User: "urnetwork-beta", Unit: "urnetwork-beta.service", Network: "beta-test", StateDir: "/home/urnetwork-beta/.urnetwork"},
		{User: "urnetwork-alpha", Unit: "urnetwork-alpha.service", Network: "mesocyclone", StateDir: "/home/urnetwork-alpha/.urnetwork"},
	}
}

// TestSelectTargetsIncludePicksSubset: --include A,B updates exactly those
// and skips D — the checkbox-style selection via labels.
func TestSelectTargetsIncludePicksSubset(t *testing.T) {
	ps := threeProviders()
	got, err := selectTargets(ps, Target{}, []string{"urnetwork-native.service", "urnetwork-alpha.service"}, nil, false)
	if err != nil {
		t.Fatalf("selectTargets: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 providers, got %d", len(got))
	}
	for _, p := range got {
		if p.Network == "beta-test" {
			t.Error("beta was included but should be skipped")
		}
	}
}

// TestSelectTargetsExcludeSubtracts: --exclude removes from the chosen set.
func TestSelectTargetsExcludeSubtracts(t *testing.T) {
	ps := threeProviders()
	// Include all three, exclude beta -> two remain.
	got, err := selectTargets(ps, Target{}, []string{"urnetwork-native.service", "urnetwork-beta.service", "urnetwork-alpha.service"}, []string{"urnetwork-beta.service"}, false)
	if err != nil {
		t.Fatalf("selectTargets: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 after exclude, got %d", len(got))
	}
	for _, p := range got {
		if p.Network == "beta-test" {
			t.Error("beta should have been excluded")
		}
	}
}

// TestSelectTargetsSoleProviderAutoPicksEvenInteractive: with exactly ONE
// candidate, selection must never prompt — the picker is noise. Regression
// for a 2026-09-20 fleet report: on a single-provider box, `proxy paste` /
// `update` / `clear` popped "Select providers [1] urnetwork.service" because
// the interactive case ran before the len(providers)==1 case. The sole
// provider must short-circuit ahead of any interactive read.
func TestSelectTargetsSoleProviderAutoPicksEvenInteractive(t *testing.T) {
	ps := []Provider{
		{User: "user", Unit: "urnetwork.service", Network: "mesocyclone", StateDir: "/home/user/.urnetwork"},
	}
	got, err := selectTargets(ps, Target{}, nil, nil, true)
	if err != nil {
		t.Fatalf("sole provider + interactive should auto-pick, got error: %v", err)
	}
	if len(got) != 1 || got[0].Unit != "urnetwork.service" {
		t.Fatalf("want the sole provider auto-picked, got %+v", got)
	}
}

// TestSelectTargetsSoleProviderAutoPicksNonInteractive: same short-circuit
// with interactive=false (the non-TTY case that already worked — kept as a
// guard so the ordering fix can't regress either direction).
func TestSelectTargetsSoleProviderAutoPicksNonInteractive(t *testing.T) {
	ps := []Provider{
		{User: "user", Unit: "urnetwork.service", Network: "mesocyclone", StateDir: "/home/user/.urnetwork"},
	}
	got, err := selectTargets(ps, Target{}, nil, nil, false)
	if err != nil {
		t.Fatalf("sole provider should auto-pick, got error: %v", err)
	}
	if len(got) != 1 || got[0].Unit != "urnetwork.service" {
		t.Fatalf("want the sole provider auto-picked, got %+v", got)
	}
}

// TestSelectTargetsAmbiguousRefuses: multiple providers (none running for the
// current user), no criteria, not interactive -> refuse with inventory.
func TestSelectTargetsAmbiguousRefuses(t *testing.T) {
	// threeProviders() are all OTHER users and none Running, so there is no
	// current-user default to pick -> the inventory refusal still applies.
	_, err := selectTargets(threeProviders(), Target{}, nil, nil, false)
	if err == nil {
		t.Fatal("expected refusal with multiple non-current-user providers")
	}
	if !contains(err.Error(), "specify a target") {
		t.Errorf("refusal should mention targeting, got: %s", err)
	}
}

// TestSelectTargetsNoCurrentUserProviderFallsBackToInventory: providers exist
// but none run for the current user -> the default path finds nothing and the
// inventory refusal is shown with the reason attached.
func TestSelectTargetsNoCurrentUserProviderFallsBackToInventory(t *testing.T) {
	if isPrivileged() {
		t.Skip("default-provider fallback only applies to unprivileged callers")
	}
	ps := []Provider{
		{User: "other-user", Unit: "a.service", Network: "a", Running: true},
		{User: "another-user", Unit: "b.service", Network: "b", Running: true},
	}
	_, err := selectTargets(ps, Target{}, nil, nil, false)
	if err == nil {
		t.Fatal("expected refusal when no current-user provider exists")
	}
	if !contains(err.Error(), "specify a target") {
		t.Errorf("refusal should mention targeting, got: %s", err)
	}
	// The reason the default failed must be visible (not silently discarded).
	if !contains(err.Error(), "no running provider") {
		t.Errorf("refusal should carry the default failure reason, got: %s", err)
	}
}

// TestSelectTargetsDefaultsToCurrentUserProvider: the current user owns one
// running provider among several -> default picks it (old-tool behavior).
func TestSelectTargetsDefaultsToCurrentUserProvider(t *testing.T) {
	orig := isPrivileged
	isPrivileged = func() bool { return false } // unprivileged caller
	defer func() { isPrivileged = orig }()
	ps := []Provider{
		{User: currentUserName(), Unit: "urnetwork.service", Network: "mesocyclone", Running: true},
		{User: "urnetwork-beta", Unit: "urnetwork-beta.service", Network: "beta-test", Running: true},
	}
	got, err := selectTargets(ps, Target{}, nil, nil, false)
	if err != nil {
		t.Fatalf("expected default to current-user provider, got: %v", err)
	}
	if len(got) != 1 || got[0].Network != "mesocyclone" {
		t.Errorf("want current user's provider, got %+v", got)
	}
}

// TestSelectTargetsSameUserAmbiguousRefuses: two running providers for the
// current user and no criteria -> refuse (genuine ambiguity).
func TestSelectTargetsSameUserAmbiguousRefuses(t *testing.T) {
	ps := []Provider{
		{User: currentUserName(), Unit: "urnetwork.service", Network: "mesocyclone", Running: true},
		{User: currentUserName(), Unit: "urnetwork-test.service", Network: "othernet", Running: true},
	}
	_, err := selectTargets(ps, Target{}, nil, nil, false)
	if err == nil {
		t.Fatal("expected refusal with two running current-user providers")
	}
	if !contains(err.Error(), "specify a target") {
		t.Errorf("refusal should mention targeting, got: %s", err)
	}
}

// TestSelectTargetsSingleProviderDefaults: one provider, no criteria -> it.
func TestSelectTargetsSingleProviderDefaults(t *testing.T) {
	ps := []Provider{{User: "urnet", Unit: "urnetwork-native.service", Network: "mynetwork"}}
	got, err := selectTargets(ps, Target{}, nil, nil, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 || got[0].Network != "mynetwork" {
		t.Errorf("want the single provider, got %+v", got)
	}
}

// TestSelectTargetsUnknownLabel: a label matching nothing is an error.
func TestSelectTargetsUnknownLabel(t *testing.T) {
	_, err := selectTargets(threeProviders(), Target{}, []string{"nosuchunit"}, nil, false)
	if err == nil {
		t.Fatal("expected error for unknown label")
	}
}

// TestSelectTargetsAmbiguousLabel: a label matching multiple is an error.
func TestSelectTargetsAmbiguousLabel(t *testing.T) {
	ps := []Provider{
		{User: "urnet", Unit: "a.service", Network: "net1", StateDir: "/home/x/.urnetwork"},
		{User: "urnet", Unit: "b.service", Network: "net2", StateDir: "/home/x/.urnetwork"},
	}
	// Label "urnet" (user) matches both -> ambiguous.
	_, err := selectTargets(ps, Target{}, []string{"urnet"}, nil, false)
	if err == nil {
		t.Fatal("expected ambiguity error for user label matching two providers")
	}
}

// TestSelectTargetsExplicitTargetStillSingle: an explicit --network target
// still resolves to exactly one provider even with batch flags present.
func TestSelectTargetsExplicitTargetStillSingle(t *testing.T) {
	got, err := selectTargets(threeProviders(), Target{Network: "mynetwork"}, nil, nil, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 || got[0].User != "urnet" {
		t.Errorf("want exactly taco's native provider, got %+v", got)
	}
}

// TestSelectTargetsExcludeLeavesEmpty: excluding everything yields an error.
func TestSelectTargetsExcludeLeavesEmpty(t *testing.T) {
	_, err := selectTargets(threeProviders(), Target{}, []string{"urnetwork-native.service"}, []string{"urnetwork-native.service"}, false)
	if err == nil {
		t.Fatal("expected error when selection is empty after exclude")
	}
}

// TestSelectTargetsForceRefusesMulti: -f mode (non-interactive) with
// multiple providers and no criteria must refuse — force never auto-selects
// everything; that requires an explicit --all.
func TestSelectTargetsForceRefusesMulti(t *testing.T) {
	// Non-interactive (what -f implies) with 3 providers and no criteria.
	_, err := selectTargets(threeProviders(), Target{}, nil, nil, false)
	if err == nil {
		t.Fatal("expected refusal: -f alone must not update a multi-provider box")
	}
	if !contains(err.Error(), "specify a target") {
		t.Errorf("refusal should demand a target, got: %s", err)
	}
}

// TestSelectTargetsAllSemantics documents that --all maps to every provider
// (handled in cmdUpdate, but the contract is: all three come back).
func TestSelectTargetsAllSemantics(t *testing.T) {
	ps := threeProviders()
	// selectTargets has no --all; cmdUpdate expands it. Simulate the same
	// contract: an explicit include of all three labels yields all three.
	got, err := selectTargets(ps, Target{}, []string{"urnetwork-native.service", "urnetwork-beta.service", "urnetwork-alpha.service"}, nil, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("want all 3, got %d", len(got))
	}
}

// twoSameNetwork is the duplicate-network fixture: the same account name on
// two providers (e.g. one mainnet, one beta) with different network IDs and
// state dirs — the scenario the user asked about.
func twoSameNetwork() []Provider {
	return []Provider{
		{User: "urnet", Unit: "urnetwork-native.service", Network: "mynetwork", NetworkID: "019c3c0c-436c-6b8b-68a3-2d21dd48a50c", StateDir: "/home/urnet/.urnetwork"},
		{User: "urnetwork-beta", Unit: "urnetwork-beta.service", Network: "mynetwork", NetworkID: "019f1234-aaaa-bbbb-cccc-dddddddddddd", StateDir: "/home/urnetwork-beta/.urnetwork"},
	}
}

// TestSelectTargetSameNetworkNameAmbiguous: --network with a duplicate name
// must refuse (can't tell which one) — the operator must add --network-id.
func TestSelectTargetSameNetworkNameAmbiguous(t *testing.T) {
	_, err := selectTarget(twoSameNetwork(), Target{Network: "mynetwork"})
	if err == nil {
		t.Fatal("expected ambiguity error: same network name on two providers")
	}
	if !contains(err.Error(), "ambiguous") {
		t.Errorf("error should say ambiguous, got: %s", err)
	}
}

// TestSelectTargetByNetworkID: the TRUE unique identity (network_id) breaks
// the tie and resolves exactly one.
func TestSelectTargetByNetworkID(t *testing.T) {
	p, err := selectTarget(twoSameNetwork(), Target{NetworkID: "019f1234-aaaa-bbbb-cccc-dddddddddddd"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.User != "urnetwork-beta" {
		t.Errorf("selected user %s, want urnetwork-beta (the beta copy)", p.User)
	}
}

// TestSelectTargetsIncludeSameNetworkKeepsBoth: batch selection by labels
// must keep BOTH providers even when they share a network name (the matchKey
// uniqueness fix).
func TestSelectTargetsIncludeSameNetworkKeepsBoth(t *testing.T) {
	ps := twoSameNetwork()
	got, err := selectTargets(ps, Target{}, []string{"urnetwork-native.service", "urnetwork-beta.service"}, nil, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want both providers, got %d (dedup bug if 1)", len(got))
	}
}

// TestRootHintUsesResolvedExecutablePath: the hint must be an actually
// runnable command, not the bare "urnet-tools" name — plain `sudo
// urnet-tools` fails for operators because the binary installs to a
// per-user path that's never on root's $PATH (the exact complaint this
// hint exists to answer).
func TestRootHintUsesResolvedExecutablePath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("hint is empty for root — nothing to check")
	}
	if runtime.GOOS == "windows" {
		t.Skip("hint is always empty on Windows — no sudo to hint at")
	}
	hint := rootHint()
	if hint == "" {
		t.Fatal("expected a non-empty root hint when unprivileged")
	}
	if !strings.HasPrefix(hint, "sudo ") {
		t.Fatalf("hint = %q, want a \"sudo \" prefix", hint)
	}
	path := strings.TrimPrefix(hint, "sudo ")
	if !filepath.IsAbs(path) {
		t.Errorf("hint path %q is not absolute — bare command name would fail under sudo same as it did for the user", path)
	}
}

// TestMatchKeyUniquenessAcrossProviders: no two providers in the duplicate
// fixture share a matchKey.
func TestMatchKeyUniquenessAcrossProviders(t *testing.T) {
	ps := twoSameNetwork()
	seen := map[string]bool{}
	for _, p := range ps {
		k := matchKey(p)
		if seen[k] {
			t.Fatalf("matchKey collision: %q", k)
		}
		seen[k] = true
	}
}

// TestMaybeElevateForCrossUser pins the cross-user self-elevation: an
// unprivileged caller targeting another OS user's provider must re-exec under
// sudo with the same argv (plus -f when force), not hand the operator a manual
// "run with sudo" hunt. Uses a recorder seam so no real sudo is spawned.
func TestMaybeElevateForCrossUser(t *testing.T) {
	logoOffByFlag = false
	t.Cleanup(func() { logoOffByFlag = false })
	origPriv := isPrivileged
	origE := elevateSelfFunc
	defer func() { isPrivileged = origPriv; elevateSelfFunc = origE }()
	isPrivileged = func() bool { return false } // unprivileged caller

	var recorded []string
	elevateSelfFunc = func(args []string) error {
		recorded = append([]string{}, args...)
		return nil
	}

	own := Provider{User: currentUserName(), Unit: "urnetwork.service"}
	other := Provider{User: "otheruser", Unit: "urnetwork-b.service"}

	// Own user -> no elevation, proceed.
	if elevated, _ := maybeElevateForCrossUser("status", own, []string{"--unit", "urnetwork.service"}, false, false); elevated {
		t.Error("own-user provider must not elevate")
	}
	// Cross-user, no force -> elevates with [sub, args...].
	elevated, err := maybeElevateForCrossUser("status", other, []string{"--user", "otheruser"}, false, false)
	if err != nil || !elevated {
		t.Fatalf("cross-user status must elevate, got elevated=%v err=%v", elevated, err)
	}
	if len(recorded) != 3 || recorded[0] != "status" || recorded[1] != "--user" || recorded[2] != "otheruser" {
		t.Errorf("expected argv [status --user otheruser], got %v", recorded)
	}
	// Cross-user + force -> the elevated child keeps -f (no double prompt).
	elevateSelfFunc = func(args []string) error {
		recorded = append([]string{}, args...)
		return nil
	}
	if elevated, err := maybeElevateForCrossUser("restart", other, []string{"--user", "otheruser"}, true, false); err != nil || !elevated {
		t.Fatalf("cross-user restart -f must elevate, got elevated=%v err=%v", elevated, err)
	}
	if len(recorded) != 4 || recorded[0] != "restart" || recorded[1] != "-f" || recorded[3] != "otheruser" {
		t.Errorf("expected argv [restart -f --user otheruser], got %v", recorded)
	}
	// Already elevated (child under sudo) -> never re-elevate (no loop).
	t.Setenv(urnetElevatedEnv, "1")
	if elevated, _ := maybeElevateForCrossUser("status", other, []string{"--user", "otheruser"}, false, false); elevated {
		t.Error("elevated child must not re-elevate")
	}
	// Root -> no elevation.
	os.Unsetenv(urnetElevatedEnv)
	isPrivileged = func() bool { return true }
	if elevated, _ := maybeElevateForCrossUser("status", other, []string{"--user", "otheruser"}, false, false); elevated {
		t.Error("root caller must not elevate")
	}
}

// TestAmbiguousErrorIsActionable: the multi-provider refusal must hand the
// operator concrete next steps (target flags, interaction, default set), not
// just a flag-soup line plus a "run with sudo" hunt. These snapshots pin that
// the actionable tips survive message regressions.
func TestAmbiguousErrorIsActionable(t *testing.T) {
	orig := isPrivileged
	isPrivileged = func() bool { return false } // unprivileged caller
	defer func() { isPrivileged = orig }()
	ps := []Provider{
		{User: "alice", Unit: "urnetwork.service", Network: "mesh-a", StateDir: "/home/alice/.urnetwork"},
		{User: "bob", Unit: "urnetwork-b.service", Network: "mesh-b", StateDir: "/home/bob/.urnetwork"},
	}
	err := ambiguousError(ps)

	for _, want := range []string{
		"specify a target",
		"--unit",
		"default set",
	} {
		if !contains(err.Error(), want) {
			t.Errorf("ambiguousError must tell the operator to use %q, got:\n%s", want, err.Error())
		}
	}
	// The sudo/fullpath hunt must be GONE from the refusal — awareness now
	// points at providers --all instead.
	if strings.Contains(err.Error(), "sudo ") {
		t.Errorf("ambiguousError must not dump a manual 'sudo /path' hunt; got:\n%s", err.Error())
	}
	// --select is redundant (interaction is already automatic on a TTY and
	// refused off a TTY); it must not be advertised as the path to the picker.
	if strings.Contains(err.Error(), "--select") {
		t.Errorf("ambiguousError must not point at the redundant --select flag; got:\n%s", err.Error())
	}
}
