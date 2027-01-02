package urnettools

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/urnetwork/connect/internal/releasesignature"
)

// Test seams for the verification loop — package-level vars so tests can
// override without touching production call sites.
var (
	verifyDiscoverFn                = Discover
	updateDiscoverFn                = Discover
	verifyRunningImageHandleFn      = runningImageHandle
	verifyRunningImagePathFn        = runningImagePath
	verifyProviderVersionFn         = providerVersion
	verifyProviderVersionReadOnlyFn = providerVersionReadOnly
	verifySocketVersionFn           = providerVersionFromSocketForPID
	verifyPidIsAliveFn              = pidIsAlive
	verifyPruneBackupsFn            = pruneBackups
	verifySleepFn                   = time.Sleep
	verifyRecordSuccessFn           = recordHotswapSuccess
	verifyRecordDeclineFn           = recordHotswapDecline
	verifyProcessStartedAfterFn     = processStartedAfter
	verifyTakeoverProofFn           = providerTakeoverProofFromSocket
)

// updateConfig holds the release metadata for the update command.
type updateConfig struct {
	// Tag is the release tag to install, e.g. "v3.23.0-fix.26.8".
	Tag string
	// Digest is the sha256 of the release tarball asset (hex). When empty,
	// integrity verification is skipped (not recommended).
	Digest string
	// DigestExplicit is true when the caller provided --digest on the
	// command line (as opposed to the digest being resolved from the
	// release API). When explicit, the digest MUST be verified even on
	// same-version updates — an attacker who controls a tag could ship a
	// malicious binary with the same version string but different content.
	DigestExplicit bool
	// AssetURL is the download URL for the tarball.
	AssetURL string
	// StageDir is where downloads/extraction happen. MUST be on real disk —
	// /tmp is frequently a small tmpfs and the multi-platform tarball
	// overflows it (the 2026-08-09 failure).
	StageDir string
	// ToolAsset is the release asset name of THIS tool binary
	// (urnet-tools-<os>-<arch> or urnet-docker-<os>-<arch>). Populated by
	// cmdUpdate from the release's asset list.
	ToolAsset string
	// ToolDigest is the sha256 (hex) of the ToolAsset, resolved from the
	// release API. Empty means the release predates tool assets — the
	// self-update leg then skips rather than unverified-downloads.
	ToolDigest string
	// ToolPinnedByURL is set when the operator gave --url and no --tag.
	ToolPinnedByURL bool
	// ToolAssetURL is the download URL for the tool's own asset. Distinct
	// from AssetURL (the provider tarball): the self-update leg must NEVER
	// reuse AssetURL, which is provider-scoped.
	ToolAssetURL string
}

// newStageDir creates a private 0700 staging directory for one update.
// Stage on real disk, NOT /tmp (frequently a small tmpfs that the
// multi-platform tarball overflows — the 2026-08-09 failure). Windows has
// no /var/tmp; use the system temp dir there. A
// predictable path could be pre-created by a local user who then swaps the
// tarball between verify and extract.
func newStageDir() (string, error) {
	parent := "/var/tmp"
	if runtime.GOOS == "windows" {
		parent = os.TempDir()
	}
	stageDir, err := os.MkdirTemp(parent, "urnet-stage-")
	if err != nil {
		return "", fmt.Errorf("create staging directory: %w", err)
	}
	return stageDir, nil
}

// cmdUpdate updates one or more providers' binaries, then restarts the unit
// that actually owns each (system-level or user-level — never the wrong
// one). Destructive gate applies per provider.
//
// Interactive-first: with no --tag it fetches the latest release from
// GitHub and prompts; with multiple providers and no target it shows the
// numbered picker. Non-interactive (no TTY) refuses ambiguity unless an
// explicit target or --include is given — scripts must be explicit.
func cmdUpdate(args []string, force, dryRun bool) error {
	// LENIENT target parse: update defines its own flags (--tag, --digest,
	// --url, --include, --exclude, --all) which the loop below
	// consumes. Strict parsing here would reject them as unknown before
	// the loop ever runs. Leftover
	// unknown --flags are rejected AFTER the loop instead.
	t, rest, err := parseTargetFlagsLenient(args)
	if err != nil {
		return err
	}
	cfg := updateConfig{}
	// Parse --tag/--digest/--url and batch-selection overrides.
	var include, exclude []string
	all := false
	interactive := forceInteractive(force) // -f implies non-interactive: no pickers
	reexecuted := os.Getenv(urnetUpdateReexecEnv) != ""
	if reexecuted {
		interactive = false
	}
	// Deliberately a separate question from `interactive`: whether anything
	// is authorized to skip the confirmation prompts. Tying the two together
	// would enable the numbered picker for a piped run, which cannot answer
	// it; the picker must stay gated on a real terminal.
	unattended := reexecuted || unattendedUpdate(force)
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--tag":
			if i+1 >= len(rest) {
				return fmt.Errorf("--tag requires a value")
			}
			cfg.Tag = rest[i+1]
			i++
		case "--digest":
			if i+1 >= len(rest) {
				return fmt.Errorf("--digest requires a value")
			}
			cfg.Digest = rest[i+1]
			cfg.DigestExplicit = true
			i++
		case "--url":
			if i+1 >= len(rest) {
				return fmt.Errorf("--url requires a value")
			}
			cfg.AssetURL = rest[i+1]
			i++
		case "--include":
			if i+1 >= len(rest) {
				return fmt.Errorf("--include requires a value (comma-separated labels)")
			}
			include = splitLabels(rest[i+1])
			i++
		case "--exclude":
			if i+1 >= len(rest) {
				return fmt.Errorf("--exclude requires a value (comma-separated labels)")
			}
			exclude = splitLabels(rest[i+1])
			i++
		case "--all", "-all":
			all = true
		default:
			// Accept the = form (--include=a,b) as well as the space form.
			if strings.HasPrefix(rest[i], "--include=") {
				include = splitLabels(strings.TrimPrefix(rest[i], "--include="))
			} else if strings.HasPrefix(rest[i], "--exclude=") {
				exclude = splitLabels(strings.TrimPrefix(rest[i], "--exclude="))
			} else if strings.HasPrefix(rest[i], "-") {
				// Unknown --flag (typo like --netwrok): reject AFTER the
				// command's own flags were consumed.
				return fmt.Errorf("unknown flag %q for update (--tag/--digest/--url/--include/--exclude/--all; targeting via --unit/--user/--network/--network-id/--state-dir)", rest[i])
			} else {
				return fmt.Errorf("unexpected argument %q for update", rest[i])
			}
		}
	}

	// Validate tag unconditionally — even when --digest is also supplied,
	// so the tag cannot contain path traversal (../../) that reaches
	// os.RemoveAll on a derived path. Before this fix, --tag+--digest
	// skipped fetchReleaseByTag (and its validateTag call) entirely.
	if cfg.Tag != "" {
		if err := validateTag(cfg.Tag); err != nil {
			return err
		}
	}

	// A tag the operator named, or an exact asset by --url, may go back to an
	// older release. A tag taken from the release feed may not. A re-exec adds
	// --tag itself, so the parent says which of the two it was.
	autoTag := cfg.Tag == "" && cfg.AssetURL == ""
	if reexecuted && os.Getenv(urnetUpdateAutoTagEnv) == "1" {
		autoTag = true
	}

	providers := updateDiscoverFn()
	if reexecuted && (t.Unit != "" || t.StateDir != "") {
		matches := 0
		for _, p := range providers {
			if t.matchProvider(p) {
				matches++
			}
		}
		if matches != 1 {
			return fmt.Errorf("re-exec provider selection changed or became ambiguous; nothing updated")
		}
	}
	var chosen []Provider
	if all {
		// --all means every provider on the box, no ambiguity. It conflicts
		// with an explicit target — error rather than silently discarding
		// it.
		if t.Unit != "" || t.User != "" || t.Network != "" || t.NetworkID != "" || t.StateDir != "" {
			return fmt.Errorf("--all conflicts with an explicit target (%s); use one or the other", t)
		}
		if len(providers) == 0 {
			return fmt.Errorf("no providers found on this box")
		}
		chosen = providers
	} else {
		var err error
		chosen, err = selectTargets(providers, t, include, exclude, interactive)
		if err != nil {
			if reexecuted {
				return fmt.Errorf("re-exec provider selection changed: %v; nothing updated", err)
			}
			return err
		}
	}
	if reexecuted {
		if err := checkReexecSelection(providers, chosen, os.Getenv(urnetUpdatePinnedEnv)); err != nil {
			return err
		}
	}

	// A binary a package manager owns is reported on and never replaced.
	chosen, managed := splitPackageManaged(chosen, runtime.GOOS)
	for _, m := range managed {
		fmt.Printf("provider %s: not updated here, its package manager updates it: %s\n", providerLabel(m.provider), m.manager.command)
	}
	if len(chosen) == 0 && len(managed) > 0 {
		if unattended {
			return nil
		}
		return errPackageManaged(managed[0].provider.Binary, managed[0].manager)
	}

	// Resolve the release: --tag wins; otherwise fetch latest. The resolved
	// releaseInfo is kept so the tool's own asset digest can be looked up
	// from the SAME release (self-update leg below).
	var rel *releaseInfo
	if cfg.Tag == "" {
		var rerr error
		rel, rerr = latestRelease()
		if rerr != nil {
			return rerr
		}
		cfg.Tag = rel.Tag
		if cfg.Digest == "" {
			cfg.Digest = rel.ProviderDigest
		}
		if cfg.AssetURL == "" {
			cfg.AssetURL = rel.URL
		}
	} else if cfg.Digest == "" {
		// --tag without --digest: resolve the digest from the release API
		// so the download is always verified (never silently skipped —
		// the staged binary would be executed as the provider user).
		var rerr error
		rel, rerr = fetchReleaseByTag(cfg.Tag)
		if rerr != nil {
			return rerr
		}
		cfg.Digest = rel.ProviderDigest
		if cfg.AssetURL == "" {
			cfg.AssetURL = rel.URL
		}
	}

	// Tool self-update asset + digest, resolved from the same release. When
	// the release predates tool assets the digest is empty and the leg skips.
	// A fully explicit --tag+--digest invocation (rel == nil, no API call)
	// cannot resolve the tool digest — skip the self-update leg there rather
	// than failing the provider update.
	toolAsset, terr := runningToolAssetName()
	if terr != nil {
		// Can't even resolve which tool we are; skip the self-update leg
		// rather than risk targeting the wrong asset. Providers still update.
		fmt.Printf("tool self-update skipped (%v)\n", terr)
	} else {
		cfg.ToolAsset = toolAsset
		if rel != nil {
			cfg.ToolDigest = digestForAsset(rel.Assets, cfg.ToolAsset)
		} else {
			fmt.Printf("tool self-update skipped (explicit --digest, no asset list)\n")
		}
	}

	if autoTag {
		var kept []Provider
		for _, p := range chosen {
			if isDowngrade(p.Version, cfg.Tag) {
				fmt.Printf("provider %s: not updated, it runs %s, which is newer than the latest release %s (to go back: update --tag %s)\n", providerLabel(p), p.Version, cfg.Tag, cfg.Tag)
				continue
			}
			kept = append(kept, p)
		}
		if len(chosen) > 0 && len(kept) == 0 {
			// No provider moves, but the tool can still be behind the release.
			if cfg.ToolDigest == "" || isDowngrade(ToolVersion, cfg.Tag) || !isToolNewerThanRunning(cfg.Tag, cfg.ToolDigest) {
				return nil
			}
			if dryRun {
				fmt.Printf("would update urnet-tools to %s\n", cfg.Tag)
				return nil
			}
			if !unattended {
				yes, cerr := confirmVersion(cfg.Tag, nil)
				if cerr != nil || !yes {
					return cerr
				}
			}
			stageDir, serr := newStageDir()
			if serr != nil {
				return serr
			}
			defer os.RemoveAll(stageDir)
			cfg.StageDir = stageDir
			return selfUpdateToolFn(cfg)
		}
		chosen = kept
		if isDowngrade(ToolVersion, cfg.Tag) {
			fmt.Printf("tool self-update skipped (%s is newer than the latest release %s)\n", ToolVersion, cfg.Tag)
			cfg.ToolDigest = ""
		}
	}

	// Confirm the version choice only when a human can answer. -f, a
	// dry-run (which prints without acting) and an unattended run each
	// cover it already.
	if !unattended && !dryRun {
		yes, cerr := confirmVersion(cfg.Tag, chosen)
		if cerr != nil {
			return cerr
		}
		if !yes {
			return nil
		}
	}

	// Confirm once for the whole set, listing every provider.
	ok, err := confirmGateMulti(fmt.Sprintf("update %d provider(s) to %s", len(chosen), cfg.Tag), chosen, unattended, dryRun)
	if err != nil {
		return err
	}
	if !ok {
		return nil // dry-run
	}

	// Validate EVERY provider's preconditions before touching any of them —
	// a single missing binary path must not abort after earlier providers
	// were already updated.
	for _, p := range chosen {
		if p.Binary == "" {
			return fmt.Errorf("provider %s has no resolvable binary path — nothing updated", providerLabel(p))
		}
	}

	// Create the private staging dir ONLY now — after dry-run, cancellation,
	// and no-op paths. A dry run or declined confirm must not create (and
	// then remove) a temp dir or fail on staging permissions.
	stageDir, serr := newStageDir()
	if serr != nil {
		return serr
	}
	// Private staging dir is created per-update; always clean it up.
	defer os.RemoveAll(stageDir)
	cfg.StageDir = stageDir

	// Pre-stage THIS release's tool binary so the restart escalation path
	// can run `sudo -n <staged new tool> __do-restart` if the provider unit
	// refuses to restart without privileges. The running binary always
	// predates its own restart-flow fixes; retrying through the staged copy
	// makes this release's fixes live during this very update. Best effort:
	// unavailability only disables the escalation leg.
	stagedTool := stageToolForEscalationFn(cfg)

	toolUpdatedFirst := false
	if stagedTool != "" && !reexecuted && isToolNewerThanRunning(cfg.Tag, cfg.ToolDigest) {
		if err := validateReexecSelection(providers, chosen); err != nil {
			fmt.Printf("tool-first re-exec skipped (%v); continuing update with current tool\n", err)
		} else if err := selfUpdateToolFn(cfg); err != nil {
			fmt.Printf("tool-first self-update failed (%v); continuing update with current tool\n", err)
		} else {
			toolUpdatedFirst = true
			argChosen := chosen
			if len(chosen) == 1 {
				target, _ := reexecSingleTarget(providers, chosen[0])
				if target.Unit == "" {
					p := chosen[0]
					p.Unit = ""
					argChosen = []Provider{p}
				}
			}
			reexecArgs := buildReexecArgs(os.Args, argChosen, all, cfg.Tag)
			reexecEnv := reexecEnvironment(os.Environ(), chosen)
			if autoTag {
				reexecEnv = append(reexecEnv, urnetUpdateAutoTagEnv+"=1")
			}
			exe := resolvedExecutablePath()
			_ = os.RemoveAll(stageDir)
			if err := reExecToolFn(exe, reexecArgs, reexecEnv); err != nil {
				fmt.Printf("tool re-exec failed (%v); continuing update with current tool\n", err)
				if newDir, nerr := newStageDir(); nerr == nil {
					cfg.StageDir = newDir
					stagedTool = stageToolForEscalationFn(cfg)
				}
			} else {
				return nil
			}
		}
	}

	failures := 0
	for _, p := range chosen {
		// Version check: p.Version is the on-disk binary's version, which may
		// differ from the running process. If BinaryDeleted is true, a prior
		// update swapped the binary on disk but the old process is still
		// running from a deleted inode — the version is stale, so do NOT skip.
		// Also re-check the running image for the (deleted) marker (Linux
		// /proc/<pid>/exe semantics) — the discovery sample may have been
		// taken before the swap. runningImagePath is platform-specific: on
		// Windows it queries the process image path, which never carries the
		// deleted marker, so an up-to-date running process is skipped there
		// too.
		skip := false
		if sameReleaseVersion(p.Version, cfg.Tag) && !p.BinaryDeleted {
			if p.PID > 0 {
				if exe, err := runningImagePath(p.PID); err == nil {
					_, isDeleted := strings.CutSuffix(exe, " (deleted)")
					skip = !isDeleted
				} else {
					// Running image unresolvable (unprivileged cross-user on
					// Linux, unsupported platform) — cannot determine
					// currency; do NOT skip. A redundant re-install is cheap
					// (digest check short-circuits); a missed update leaves
					// the provider stuck forever.
					skip = false
				}
			} else {
				skip = true
			}
		}
		if skip {
			// When the operator supplied --digest explicitly, the on-disk
			// binary must match it even if the version string is the
			// same — a tag could be swapped for a malicious binary with
			// matching version metadata.
			if cfg.DigestExplicit && p.Binary != "" && !p.BinaryDeleted {
				if actual, err := fileSHA256(p.Binary); err != nil {
					fmt.Fprintf(os.Stderr, "update %s: cannot verify digest on skipped binary: %v\n", providerLabel(p), err)
				} else if !strings.EqualFold(actual, cfg.Digest) {
					fmt.Printf("provider %s already on %s BUT on-disk sha256 (%s) does not match --digest (%s); updating\n", providerLabel(p), cfg.Tag, actual, cfg.Digest)
					skip = false
				}
			}
		}
		if skip {
			reportAlreadyCurrent(p, cfg)
			warnLifecycleLinger(p)
			continue
		}
		if err := updateProviderWithRestart(p, cfg, stagedTool); err != nil {
			// Continue the batch; report all failures at the end rather
			// than aborting mid-fleet.
			fmt.Fprintf(os.Stderr, "update %s failed: %v\n", providerLabel(p), err)
			printFailureAfterUpdate(p)
			failures++
		} else {
			warnLifecycleLinger(p)
		}
	}

	// Self-update leg: refresh the tool binary itself from the same release.
	// The download+verify already happened above for the escalation path;
	// selfUpdateTool re-downloads ONLY if the staged file is gone or stale,
	// and skips instantly on digest match otherwise. A failure here is
	// reported but does NOT fail the command — providers were the primary
	// job and may have succeeded; the tool can be retried (e.g.
	// `urnet-tools self-update`) without touching providers.
	//
	// When tool-first update ran or this is the re-executed tool process,
	// the tool was already updated at the start — do not run it twice.
	if !toolUpdatedFirst && os.Getenv(urnetUpdateReexecEnv) == "" {
		if err := runToolSelfUpdate(cfg); err != nil {
			fmt.Fprintf(os.Stderr, "tool self-update failed: %v\n", err)
		}
	}

	// Make the tool findable from non-interactive shells and from root.
	// Installs that predate the installer doing this are repaired here.
	ensureToolOnPath()

	if failures > 0 {
		return fmt.Errorf("%d of %d provider(s) failed to update", failures, len(chosen))
	}
	return nil
}

// runToolSelfUpdate executes the tool self-update leg after provider
// updates. It returns the self-update error (which cmdUpdate reports but
// does NOT fail the command on), or nil when the leg was skipped (release
// predates tool assets — nothing verified to install).
func runToolSelfUpdate(cfg updateConfig) error {
	if cfg.ToolDigest == "" {
		fmt.Println("tool self-update skipped (release has no tool asset)")
		return nil
	}
	if exe, err := os.Executable(); err == nil {
		if manager := findPackageManager(exe, runtime.GOOS); manager != nil {
			fmt.Printf("tool self-update skipped (its package manager updates it: %s)\n", manager.command)
			return nil
		}
	}
	return selfUpdateTool(cfg)
}

// cmdSelfUpdate updates ONLY the tool binary itself (urnet-tools or
// urnet-docker) to the latest release — no provider discovery, no restart.
// This is the machine/script path for keeping the tool fresh on boxes where
// providers run elsewhere (docker hosts) or where `update`'s provider leg
// should not run.
func cmdSelfUpdate(args []string, force, dryRun bool) error {
	cfg := updateConfig{}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--tag":
			if i+1 >= len(args) {
				return fmt.Errorf("--tag requires a value")
			}
			cfg.Tag = args[i+1]
			i++
		case "--digest":
			if i+1 >= len(args) {
				return fmt.Errorf("--digest requires a value")
			}
			cfg.ToolDigest = args[i+1]
			i++
		case "--url":
			if i+1 >= len(args) {
				return fmt.Errorf("--url requires a value")
			}
			cfg.ToolAssetURL = args[i+1]
			i++
		case "--help", "-h":
			fmt.Printf("Usage: %s self-update [--tag <version>] [--digest <sha256>]\n", programName())
			return nil
		default:
			return fmt.Errorf("unknown flag %q for self-update (--tag/--digest/--url)", args[i])
		}
	}

	// Validate tag unconditionally (same reason as cmdUpdate).
	if cfg.Tag != "" {
		if err := validateTag(cfg.Tag); err != nil {
			return err
		}
	}

	cfg.ToolPinnedByURL = cfg.ToolAssetURL != "" && cfg.Tag == ""
	autoTag := cfg.Tag == "" && cfg.ToolAssetURL == ""

	// Resolve the release + tool asset digest.
	var rel *releaseInfo
	if cfg.Tag == "" {
		var err error
		rel, err = latestRelease()
		if err != nil {
			return err
		}
		cfg.Tag = rel.Tag
	} else if cfg.ToolDigest == "" {
		var err error
		rel, err = fetchReleaseByTag(cfg.Tag)
		if err != nil {
			return err
		}
	}
	if autoTag && isDowngrade(ToolVersion, cfg.Tag) {
		fmt.Printf("not updated: %s is newer than the latest release %s (to go back: self-update --tag %s)\n", ToolVersion, cfg.Tag, cfg.Tag)
		return nil
	}
	toolAsset, terr := runningToolAssetName()
	if terr != nil {
		return fmt.Errorf("self-update: %w", terr)
	}
	cfg.ToolAsset = toolAsset
	if rel != nil && cfg.ToolDigest == "" {
		cfg.ToolDigest = digestForAsset(rel.Assets, cfg.ToolAsset)
	}

	if cfg.ToolDigest == "" {
		return fmt.Errorf("self-update: no sha256 digest for %s asset %q; release predates tool assets", cfg.Tag, cfg.ToolAsset)
	}

	if dryRun {
		fmt.Printf("would update %s -> %s (sha256 verified)\n", cfg.ToolAsset, cfg.Tag)
		return nil
	}
	unattended := unattendedUpdate(force)
	if !unattended {
		line, err := confirmStdinRead(fmt.Sprintf("Update tool %s to %s? [Y/n]: ", cfg.ToolAsset, cfg.Tag))
		if err != nil {
			return fmt.Errorf("read confirmation: %w", err)
		}
		line = strings.TrimSpace(strings.ToLower(line))
		if line != "" && line != "y" && line != "yes" {
			fmt.Println("aborted")
			return nil
		}
	}

	stageDir, err := newStageDir()
	if err != nil {
		return err
	}
	defer os.RemoveAll(stageDir)
	cfg.StageDir = stageDir

	return selfUpdateTool(cfg)
}

// confirmVersion prompts "update to <tag>?" for the chosen set. Returns
// (true, nil) on yes; (false, nil) on no/abort.
func confirmVersion(tag string, providers []Provider) (bool, error) {
	fmt.Printf("Latest release: %s", tag)
	if len(providers) > 0 {
		fmt.Printf("  (targeting %d provider(s))", len(providers))
	}
	fmt.Println()
	for _, p := range providers {
		fmt.Printf("  %s  current=%s\n", providerLabel(p), orDash(p.Version))
	}
	line, err := confirmStdinRead("Update to this version? [Y/n]: ")
	if err != nil {
		return false, err
	}
	line = strings.TrimSpace(strings.ToLower(line))
	if line == "" || line == "y" || line == "yes" {
		return true, nil
	}
	fmt.Println("aborted")
	return false, nil
}

// orDash renders empty strings as "-".
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// forceInteractive reports whether prompts/pickers should be enabled. With
// -f we never prompt — scripts must be fully explicit.
func forceInteractive(force bool) bool {
	return !force && stdinIsInteractive()
}

// unattendedUpdate reports whether an update run is authorized to skip the
// confirmation prompts. Three cases:
//
//  1. -f/--force was given: always unattended.
//  2. stdin is /dev/null, or INVOCATION_ID is set (systemd sets it on every
//     service invocation and nothing else does): no human is reachable, so
//     skip the prompt.
//  3. anything else non-interactive, such as a pipe or a redirected file:
//     NOT unattended. The prompt is attempted and refuses loudly.
//
// The weekly urnetwork-update.timer is why this exists. Its ExecStart is a
// bare `urnet-tools update` with no -y, and systemd hands a oneshot
// /dev/null on stdin, so gating the prompt on !force alone made
// confirmStdinRead refuse the read and the unit exit 1 on every single run.
// The failure is invisible: it lands weekly on an OnCalendar nobody reads,
// so nodes quietly stop updating while operators assume they self-update.
//
// A merely missing terminal is deliberately NOT sufficient. Treating any
// non-interactive stdin as consent would also cover `ssh node 'urnet-tools
// update'`, an Ansible task without a pty, nohup and at. On a
// single-provider box those resolve a target without an explicit flag, so
// an accidental invocation would update and restart production with no
// confirmation and no -f. Case 3 keeps those failing loudly.
//
// Note what case 3 does NOT do: it does not read the pipe for an answer.
// `echo y | urnet-tools update` fails with "stdin is not a terminal" rather
// than proceeding, because confirmStdinRead refuses before reading whenever
// stdin is not a terminal, and that function is shared with the
// session and legacy destructive commands which must keep refusing. Scripts
// pass -y; that is the supported path.
//
// Suppressing the prompt costs no audit trail. confirmGateMulti prints the
// full "about to touch: X, Y" listing to stderr unconditionally, including
// under -f, precisely so unattended runs leave a record. Only the
// interactive question is skipped, and the per-provider "already on <tag>"
// check still short-circuits a run that has nothing to do.
func unattendedUpdate(force bool) bool {
	if force || os.Getenv(urnetUpdateReexecEnv) == "1" {
		return true
	}
	if stdinIsInteractive() {
		return false
	}
	if os.Getenv("INVOCATION_ID") != "" {
		return true
	}
	return stdinIsDevNull()
}

// stdinIsDevNull reports whether stdin is the null device, which is what a
// systemd oneshot and a cron job hand a process. A pipe or a redirected
// regular file is not.
//
// Compared against os.DevNull via os.SameFile rather than a hardcoded
// character-device number: the device-number form needs syscall.Stat_t,
// which does not exist on Windows, so it breaks the cross-platform build
// that the Windows and macOS lifecycle jobs cover.
// stdinIsDevNullOverride, when non-nil, replaces the null-device check.
// Tests need it because `go test` binds the test binary's own stdin to
// /dev/null, so a test cannot otherwise simulate the pipe case at all.
var stdinIsDevNullOverride func() bool

func stdinIsDevNull() bool {
	if stdinIsDevNullOverride != nil {
		return stdinIsDevNullOverride()
	}
	self, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	null, err := os.Stat(os.DevNull)
	if err != nil {
		return false
	}
	return os.SameFile(self, null)
}

// splitLabels splits a comma-separated label list.
func splitLabels(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// updateProviderWithRestart wraps updateProvider so its final restart goes
// through restartLadder with THIS update's staged tool binary. When
// stagedTool is empty the restart behaves exactly as before.
func updateProviderWithRestart(p Provider, cfg updateConfig, stagedTool string) error {
	if stagedTool == "" || p.Unit == "" {
		return updateProvider(p, cfg)
	}
	orig := restartForUpdate
	restartForUpdate = func(pp Provider) error {
		return restartLadder(pp, stagedTool)
	}
	defer func() { restartForUpdate = orig }()
	return updateProvider(p, cfg)
}

// updateProvider performs the surgical binary swap for one provider:
//  1. Stage the tarball on real disk (never /tmp tmpfs).
//  2. Verify sha256 against the release digest when provided.
//  3. Extract ONLY linux/$arch/provider — not the whole multi-platform
//     tarball (bloat + the tmpfs overflow root cause).
//  4. Back up the current binary.
//  5. Swap with the provider user's ownership.
//  6. Restart the unit that OWNS the running process (systemd unit name, or
//     fall back to restarting by user-level unit, or plain process signal).
//
// This is the exact recipe proven on 2026-08-09 for taco's fleet.
func updateProvider(p Provider, cfg updateConfig) error {
	// Guard before the lock: an empty binary path would put the lock file at
	// a relative ".update.lock" in the caller's working directory. runUpdate
	// validates this for every provider in the batch, but updateProvider is
	// also called directly, so re-check rather than trust the caller.
	if p.Binary == "" {
		return fmt.Errorf("update %s: no resolvable binary path", providerLabel(p))
	}
	if manager := findPackageManager(p.Binary, runtime.GOOS); manager != nil {
		return errPackageManaged(p.Binary, manager)
	}

	// Serialize concurrent updates of the same binary before doing anything
	// with side effects.
	//
	// This became reachable when the weekly urnetwork-update.timer started
	// working: while the timer always failed on its stdin prompt it could
	// never overlap with an operator, so the race was latent. Now the timer
	// can fire mid-afternoon into the middle of a hand-run `urnet-tools
	// update` on the same node.
	//
	// Unserialized, two runs each back up the binary, each rename over it,
	// and each restart the unit. The backup names are timestamped so they do
	// not collide, but the pair can interleave so that the surviving backup
	// is a copy of the OTHER run's new binary rather than the original, and
	// that is the copy the rollback path restores. The two restarts also
	// race the HotSwap takeover handshake, whose failure mode is the one
	// state this code cannot recover (see the ownership-already-transferred
	// error below).
	//
	// The lock is on the binary rather than the state directory because the
	// binary is the contended resource: two providers configured to share
	// one install path must serialize, and two providers with their own
	// paths need not. p.Binary is guaranteed non-empty here, validated for
	// every provider in the batch before any of them is touched.
	//
	// Blocking, not try-lock: the loser should wait and then find the
	// release already installed, which the caller's "already on <tag>" check
	// reports on the next run. Failing instead would make a timer report a
	// failure for a node that is perfectly up to date.
	account, err := accountForBinary(p)
	if err != nil {
		return fmt.Errorf("update %s: %w", providerLabel(p), err)
	}
	p.installUser = installAccount(p, account)
	var release func()
	lerr := account.run(func() (err error) {
		release, err = acquireUpdateLock(p.Binary + ".update.lock")
		return err
	})
	if lerr != nil {
		return fmt.Errorf("update %s: %w", providerLabel(p), accountRightsHint(lerr, p.Binary, account))
	}
	defer release()

	// A digest is MANDATORY: without it the downloaded binary is executed
	// (version check + install, often as the provider user) with no
	// integrity verification. Check BEFORE any staging side effects — the
	// flag parser and release lookup both ensure a digest is resolved;
	// this is the last line of defense.
	if cfg.Digest == "" {
		return fmt.Errorf("update: no sha256 digest for %s; refusing unverified download", cfg.Tag)
	}
	if err := os.MkdirAll(cfg.StageDir, 0o755); err != nil {
		return fmt.Errorf("stage dir: %w", err)
	}
	arch := runtimeGOARCH()
	relPath := tarRelPath(runtime.GOOS, arch)

	url := cfg.AssetURL
	if url == "" {
		url = fmt.Sprintf("https://github.com/full-bars/urnetwork-3.23-fix/releases/download/%s/urnetwork-provider-%s.tar.gz", cfg.Tag, cfg.Tag)
	}
	tarball := filepath.Join(cfg.StageDir, cfg.Tag+".tar.gz")

	fmt.Printf("downloading %s\n", url)
	if err := downloadFile(url, tarball); err != nil {
		return fmt.Errorf("download: %w", err)
	}
	if err := verifySHA256(tarball, cfg.Digest); err != nil {
		return err
	}
	assetName, err := providerManifestName(url, cfg.Tag)
	if err != nil {
		return err
	}
	signed, err := releasesignature.VerifyDownload(url, assetName, cfg.Digest)
	if err != nil {
		return fmt.Errorf("release signature: %w", err)
	}
	fmt.Println("sha256 verified")
	if signed {
		fmt.Println("release signature verified")
	}

	// Extract only the needed arch's provider binary.
	extractDir := filepath.Join(cfg.StageDir, "extract-"+cfg.Tag)
	if err := os.RemoveAll(extractDir); err != nil {
		return err
	}
	if err := os.MkdirAll(extractDir, 0o755); err != nil {
		return err
	}
	if err := extractSingleFile(tarball, relPath, filepath.Join(extractDir, "provider")); err != nil {
		return fmt.Errorf("extract %s: %w", relPath, err)
	}

	// Structural sanity-check the staged binary WITHOUT executing it.
	// Running a freshly downloaded artifact (e.g. `staged --version`) is
	// code execution of a remote file — the same class of defect the
	// path guards with isRecognizedExecutable. sha256
	// already guarantees the artifact matches the requested tag, so an
	// ELF/Mach-O/PE magic check is the right ceiling here: it confirms we
	// extracted a real binary for this platform, not a script or corrupted
	// file.
	staged := filepath.Join(extractDir, "provider")
	if !isRecognizedExecutable(staged) {
		return fmt.Errorf("staged binary %s is not a %s executable (corrupted or wrong asset) — refusing to install", staged, runtime.GOOS)
	}

	// Backup current binary with a nanosecond-timestamped name so repeated
	// updates never collide.
	//
	// The running provider binary may have been deleted on disk already by a
	// prior interrupted/partial update. Discover() reads /proc/<pid>/exe which,
	// for a deleted running binary, resolves to a "<path> (deleted)" symlink
	// target whose on-disk file does not exist. There is then nothing to back
	// up — skip it (warn) and install the fresh binary rather than failing the
	// whole update on a phantom backup path.
	// Prune old backups before creating a new one so disk pressure cannot
	// cause the update to fail.
	//
	// These steps and the swap use the rights of the account that owns the
	// directory (see root_files_unix.go).
	prune := func() error {
		pruneBackups(p.Binary, 2)
		return nil
	}
	var backup string
	// Prune old backups after the new one is written, regardless of
	// update outcome.
	defer account.run(prune)
	if err := account.run(func() (err error) {
		prune()
		backup, err = backupProviderBinary(p.Binary)
		return err
	}); err != nil {
		return accountRightsHint(err, p.Binary, account)
	}

	// Swap with ownership preserved for the provider user.
	if err := installProviderBinary(staged, p.Binary, p.installUser); err != nil {
		return fmt.Errorf("swap binary: %w", err)
	}
	fmt.Printf("swapped %s -> %s\n", staged, p.Binary)

	// Auto-migrate Type=simple units to Type=notify so HotSwap can
	// complete. Pre-v31.0 fleet nodes were installed before Type=notify
	// became the default; HotSwap permanently declines on Type=simple
	// (provider/hotswap.go checks NOTIFY_SOCKET which is only set for
	// Type=notify units). Without this migration the entire pre-existing
	// fleet has zero-downtime updates unavailable without a full
	// reinstall.
	//
	// Type=notify is only safe with a binary that sends READY=1 at its
	// startup barrier (v3.23.0-fix.31.0+, #543). Under Type=notify an
	// older binary never signals readiness and systemd fails the start,
	// which is why the installer keeps Type=simple (#546). So the unit
	// follows the binary being installed: reconcileUnitTypeForBinary
	// migrates to notify only for a binary that sends READY early and
	// demotes back to simple for one that does not (an `update --tag`
	// downgrade), and the rollback path below demotes again before it
	// restarts an older binary under a unit this run migrated.
	//
	// CRITICAL: When migration succeeds (migratedUnit == true), we MUST
	// skip the HotSwap path and use a standard restart instead. The
	// ALREADY-RUNNING provider process was exec'd under the old
	// Type=simple unit and does NOT have NOTIFY_SOCKET in its
	// environment. hotSwapPreflight sees the unit is now Type=notify
	// (post-daemon-reload), passes, SIGUSR2 is sent, the provider
	// attempts sd_notify, fails because NOTIFY_SOCKET is absent, the
	// CLI waits 80s, and then rolls back — failing the update entirely.
	// A standard restart re-execs the provider under the new Type=notify
	// unit, which DOES set NOTIFY_SOCKET, so the new process starts
	// correctly.
	migratedUnit := false
	if migrated, err := reconcileUnitTypeForBinary(p, verifyProviderVersionFn(p.Binary)); err != nil {
		return fmt.Errorf("update %s: binary %s was swapped, but unit reconciliation failed: %w; no restart or HotSwap was attempted and the running process was left alone. The installed binary and unit may be incompatible. Do not restart until repaired: for a user unit run `systemctl --user edit %s`, or for a system unit run `sudo systemctl edit %s`; set [Service] Type=simple, then run the corresponding `systemctl --user daemon-reload` or `sudo systemctl daemon-reload`", providerLabel(p), p.Binary, err, updateQuoteUnit(p.Unit), updateQuoteUnit(p.Unit))
	} else {
		migratedUnit = migrated
	}

	// Existing units written before this tool shipped RestartForceExitStatus=SIGPIPE
	// leave a SIGPIPE-killed provider dead. Reconcile idempotently: prefer a
	// small drop-in the tool owns over rewriting the operator's main unit, and
	// never restart the provider for this (a restart would need the operator's
	// consent and is not required for a drop-in to take effect on the next
	// start). Other supervisors have no equivalent and are skipped.
	if _, err := ensureSigpipeRestartDropIn(p); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %s: SIGPIPE restart drop-in not installed: %v\n", p.Unit, err)
	}

	// Leave the restart reason for the provider's next start, whichever of
	// HotSwap or a plain restart follows (best effort, never aborts the update).
	recordRestartReason(p, restartReasonUpdate)

	// Attempt zero-downtime HotSwap first if supported on running process.
	// hotSwapPreflight decides, and its error IS the operator-facing reason:
	// gating on a bool here (as an earlier revision did) discarded that
	// reason and printed nothing at all when the handoff was declined, which
	// is the failure mode that made HotSwap dormancy invisible on every
	// Type=simple node. triggerHotSwap runs the same preflight before
	// signalling, so a provider that cannot parse the handoff protocol never
	// receives SIGUSR2 regardless of which path a caller takes.
	//
	// When migratedUnit is true, the running process lacks NOTIFY_SOCKET
	// so HotSwap would fail after SIGUSR2 — skip it and go straight to
	// a standard restart which re-execs with the correct environment.
	hotSwapTriggered := false
	var takeoverBefore takeoverProof
	if migratedUnit {
		// Unit was just migrated from Type=simple to Type=notify.
		// The running process doesn't have NOTIFY_SOCKET, so
		// HotSwap is not viable — skip to standard restart below.
		fmt.Printf("unit migrated to Type=notify; using standard restart (running process lacks NOTIFY_SOCKET)\n")
	} else if p.Running && p.PID > 0 {
		if err := hotSwapPreflight(p); err != nil {
			fmt.Printf("hotswap trigger unavailable (%v); falling back to service restart\n", err)
			recordHotswapDecline(p.StateDir, hotswapDeclineReason(err))
		} else {
			var err error
			takeoverBefore, err = triggerHotSwapWithSnapshot(p, verifyTakeoverProofFn, triggerHotSwap, time.Sleep)
			if err == nil {
				fmt.Printf("triggered zero-downtime HotSwap handoff (SIGUSR2 sent to PID %d)\n", p.PID)
				hotSwapTriggered = true
			} else {
				fmt.Printf("hotswap trigger unavailable (%v); falling back to service restart\n", err)
				recordHotswapDecline(p.StateDir, hotswapDeclineReason(err))
			}
		}
	} else if p.Running {
		// Provider is running but PID is unknown — cannot hotswap.
		recordHotswapDecline(p.StateDir, "no_pid")
	}

	if !hotSwapTriggered {
		// Restart the unit that owns the running process. restartForUpdate is
		// plain restartProvider by default; the update flow temporarily routes
		// it through the staged-tool escalation ladder
		// (updateProviderWithRestart).
		if err := restartForUpdate(p); err != nil {
			return fmt.Errorf("restart %s: %w", providerLabel(p), err)
		}
	}

	// Verify the restart took effect: wait for the process to be on the
	// new version. We must check the RUNNING process's image, not the
	// on-disk binary.
	return verifyRestartLoopWithProof(p, cfg, hotSwapTriggered, backup, takeoverBefore)
}

// acquireUpdateLock takes the update lock beside a binary. Older releases left
// that file with root as its owner after a root update, and then the account's
// own updates could not open it. Whoever may remove it starts a new one.
func acquireUpdateLock(path string) (func(), error) {
	release, err := acquireExclusiveLock(path)
	if runtime.GOOS != "windows" && errors.Is(err, os.ErrPermission) && os.Remove(path) == nil {
		return acquireExclusiveLock(path)
	}
	return release, err
}

// backupProviderBinary copies the binary next to itself under a timestamped
// name and returns that name, or "" when there is no binary to back up.
func backupProviderBinary(binary string) (string, error) {
	if _, err := os.Stat(binary); os.IsNotExist(err) {
		fmt.Printf("note: current binary %s no longer exists on disk (deleted by a prior update); skipping backup\n", binary)
		return "", nil
	}
	backup := backupName(binary, time.Now())
	if _, err := os.Stat(backup); err == nil {
		// Same-instant collision: fail loudly rather than silently reusing
		// the older backup and losing the immediate previous binary.
		return "", fmt.Errorf("backup %s already exists — refusing to overwrite; retry", backup)
	} else if !os.IsNotExist(err) {
		// Non-NotExist error (permissions, etc.) — treat as a real
		// failure, not "already backed up".
		return "", fmt.Errorf("backup stat: %w", err)
	}
	if err := copyFile(binary, backup); err != nil {
		return "", fmt.Errorf("backup: %w", err)
	}
	fmt.Printf("backed up %s -> %s\n", binary, backup)
	return backup, nil
}

// triggerHotSwapWithSnapshot requires a reply before signalling, including an
// old-format reply. Each socket query has a two-second timeout; the three
// attempts and two short pauses bound the delay before the restart fallback.
func triggerHotSwapWithSnapshot(p Provider, query func(Provider) (takeoverProof, bool), trigger func(Provider) error, sleep func(time.Duration)) (takeoverProof, error) {
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			sleep(200 * time.Millisecond)
		}
		proof, ok := query(p)
		if ok {
			proof.snapshotAnswered = true
			return proof, trigger(p)
		}
	}
	return takeoverProof{}, fmt.Errorf("control socket did not answer the pre-HotSwap version query after 3 attempts")
}

// takeoverProofConfirms reports whether a socket answer proves the
// triggered HotSwap landed. All of these must hold: the answering
// provider runs the target version, it reports took_over_hotswap, and
// its instance id differs from the pre-trigger snapshot. A restart
// without the flag therefore never confirms, however fresh its instance
// is. A candidate still in preflight satisfies none of this: the socket
// still answers from the parent with the parent's instance.
//
// When the pre-trigger snapshot answered from a legacy provider (an
// answer without proof fields), any reply that now carries an instance id
// and took_over_hotswap came from a post-trigger successor, including a
// same-PID execve. When the pre-trigger snapshot carries no answer at all
// (that query failed), the parent PID known before the trigger is the
// anchor instead: a successor answering from a different PID with the
// flag set confirms, while a same-PID (execve) successor cannot be told
// from a parent that was itself an earlier successor and does not confirm.
// Wall clocks are never compared — a stepped clock must not turn a
// landed takeover into a failure or a stale flag into a success.
func takeoverProofConfirms(now, before takeoverProof, tag string) bool {
	if !now.TookOverHotSwap || now.InstanceID == "" || !sameReleaseVersion(now.BuildVersion, tag) {
		return false
	}
	if before.InstanceID != "" {
		return now.InstanceID != before.InstanceID
	}
	if before.snapshotAnswered {
		return true
	}
	return before.PID != 0 && now.PID != 0 && now.PID != before.PID
}

// verifyRestartLoop waits for a restarted provider to appear on the
// expected version. It polls Discover() every few seconds, tracking PID
// changes and version matches. Uses package-level verify*Fn vars so
// tests can stub I/O and sleeps.
func verifyRestartLoop(p Provider, cfg updateConfig, hotSwapTriggered bool, backup string) error {
	return verifyRestartLoopWithProof(p, cfg, hotSwapTriggered, backup, takeoverProof{})
}

// verifyRestartLoopWithProof is verifyRestartLoop with the HotSwap
// takeover-proof snapshot: takeoverBefore is the socket identity the
// serving provider reported just before the handoff was triggered. An
// unanswered, empty snapshot anchors proof on the parent PID from p and
// cannot use image evidence. Only consulted when hotSwapTriggered is true.
func verifyRestartLoopWithProof(p Provider, cfg updateConfig, hotSwapTriggered bool, backup string, takeoverBefore takeoverProof) error {
	oldPID := p.PID
	// Sticky proof-capability: once any socket answer (the pre-trigger
	// snapshot counts) carries an instance id, this provider supports
	// takeover proof and image/stamp evidence alone must never confirm
	// — including iterations where the proof query times out. Only a
	// provider whose snapshot answered without the field keeps the old
	// behavior below. An unanswered snapshot is ambiguous and fails closed.
	proofCapable := takeoverBefore.InstanceID != ""
	proofSnapshotFailed := !takeoverBefore.snapshotAnswered && takeoverBefore.InstanceID == "" && takeoverBefore.PID == 0
	proofAnchor := takeoverBefore
	if proofAnchor.PID == 0 {
		proofAnchor.PID = oldPID
	}
	var lastProof takeoverProof
	lastProofSeen := false
	// True while the newest poll was answered by the instance the pre-trigger
	// snapshot saw: the parent still serves, so no successor owns the socket.
	parentServing := false
	proofObservation := ""
	// Give the old process time to exit before the first check: during CI
	// or slow systemd restarts the old process is often still alive when
	// the loop fires, which previously read as "restart did not take
	// effect" on the very first iteration.
	verifySleepFn(3 * time.Second)
	maxIterations := 30 // ~90s for standard restart (adaptive 2-3s sleep + 3s settle)
	if hotSwapTriggered {
		maxIterations = 40 // ~120s to cover pre-flight + auth bring-up + takeover
	}

	pidChanged := false
	imageFallbackReported := false
	missReported := false
	notReadyReported := false
	var observedEntry bool
	observation := "no matching provider entry was discovered"
	// Capture the on-disk binary's modification time as a proxy for the swap time
	// (installProviderBinary writes a fresh file, so its mtime approximates when
	// the new image landed on disk). Used as fallback evidence when
	// /proc/<pid>/exe is unreadable (non-dumpable binaries with file capabilities).
	var swapTime time.Time
	if fi, err := os.Stat(p.Binary); err == nil {
		swapTime = fi.ModTime()
	}
	recordProofAnswer := func(proof takeoverProof, ok bool) bool {
		parentServing = ok && proof.InstanceID != "" && proof.InstanceID == takeoverBefore.InstanceID
		if !ok {
			proofObservation = "control socket did not answer during the verification window"
			return false
		}
		lastProof = proof
		lastProofSeen = true
		proofObservation = fmt.Sprintf("control socket answered with version %q instance %q took_over_hotswap=%t", proof.BuildVersion, proof.InstanceID, proof.TookOverHotSwap)
		if proof.InstanceID == "" {
			// A target older than the takeover-proof fields answers without an
			// instance id. Once the pre-trigger snapshot proves this provider is
			// proof-capable, a legacy reply naming a different target version
			// can only come from the downgraded successor that took the socket.
			// A legacy snapshot proves nothing of the kind: there the reply says
			// only what version string the socket sends, so the image evidence
			// below, which checks the peer's pid, has to confirm.
			if hotSwapTriggered && proofAnchor.InstanceID != "" && proofAnchor.BuildVersion != "" && !sameReleaseVersion(proofAnchor.BuildVersion, cfg.Tag) && sameReleaseVersion(proof.BuildVersion, cfg.Tag) {
				if proof.PID != 0 {
					fmt.Printf("verified %s running %s (pid %d; legacy control socket reply from the downgraded successor)\n", providerLabel(p), cfg.Tag, proof.PID)
				} else {
					fmt.Printf("verified %s running %s (pid unknown; legacy control socket reply from the downgraded successor)\n", providerLabel(p), cfg.Tag)
				}
				verifyRecordSuccessFn(p.StateDir)
				verifyPruneBackupsFn(p.Binary, 2)
				return true
			}
			return false
		}
		proofCapable = true
		if !takeoverProofConfirms(proof, proofAnchor, cfg.Tag) {
			return false
		}
		proofPID := proof.PID
		if proofPID == 0 {
			proofPID = oldPID
		}
		fmt.Printf("verified %s running %s (pid %d; provider reported the HotSwap takeover over its control socket)\n", providerLabel(p), cfg.Tag, proofPID)
		verifyRecordSuccessFn(p.StateDir)
		verifyPruneBackupsFn(p.Binary, 2)
		return true
	}
	for i := 0; i < maxIterations; i++ {
		// Adaptive sleep: poll every 2s while waiting for the restart to
		// land (old PID still alive), then every 3s once a new PID appears
		// (waiting for version to match — auth bring-up can take time).
		sleepSec := 2
		if pidChanged {
			sleepSec = 3
		}
		verifySleepFn(time.Duration(sleepSec) * time.Second)

		// HotSwap takeover proof: ask the control socket who is serving
		// now. A successor that bound the socket after the trigger and
		// reports took_over_hotswap with a changed instance (or, when
		// the pre-trigger snapshot failed, from a changed PID) confirms
		// the handoff immediately — before the parent finishes draining
		// — on every platform and across a same-PID execve when the
		// instance anchor exists, without peer credentials. While a
		// proof-capable provider has not proved takeover (the parent
		// still serving, candidate in preflight, or the proof query
		// timing out), image and stamp evidence must not confirm in
		// any iteration: the candidate already carries the target
		// image, and suppression is sticky once proof-capability is
		// known. An empty pre-trigger snapshot also suppresses fallback:
		// later old-format replies cannot establish who served before it.
		suppressImageConfirm := false
		if hotSwapTriggered {
			proof, ok := verifyTakeoverProofFn(p)
			if recordProofAnswer(proof, ok) {
				return nil
			}
			suppressImageConfirm = proofCapable || proofSnapshotFailed
		}

		providers := verifyDiscoverFn()
		matched := false
		for _, rp := range providers {
			if rp.StateDir == p.StateDir && rp.StateDir != "" && !observedEntry {
				observedEntry = true
				observation = "a matching provider entry was found but was not ready for verification"
			}
			// Check matching state directory and verify running image
			if rp.StateDir == p.StateDir && rp.StateDir != "" && rp.PID != 0 && !rp.BinaryDeleted {
				matched = true
				// Track whether the PID changed — a new PID means the
				// restart landed — just waiting for version match.
				if rp.PID != oldPID && !pidChanged {
					pidChanged = true
					verb := "restarted"
					if hotSwapTriggered {
						verb = "handed off"
					}
					fmt.Printf("provider %s %s (pid %d -> %d), waiting for version %s...\n", providerLabel(p), verb, oldPID, rp.PID, cfg.Tag)
				}

				procExe, perr := verifyRunningImageHandleFn(rp.PID)
				if perr == nil {
					// providerVersion, not the buildinfo-only variant: every
					// release binary is built with -trimpath, which strips
					// -ldflags (and therefore main.Version) from buildinfo, so
					// the buildinfo-only read can never return cfg.Tag and this
					// verification failed on every successful update. procExe is
					// the running image of the unit we just restarted, and
					// providerVersion's --version fallback is gated behind
					// isRecognizedExecutable.
					//
					// EXCEPT under OpenRC: providerVersion's fallback EXECS the
					// image as root, and the running image there is a binary the
					// service user may have influenced between the restart and
					// this verify (they own the process, and until this session's
					// installBinary fix the tree binary itself was chowned to
					// them after every update). Exec'ing a possibly
					// user-controlled file as root is exactly the escalation the
					// root-owned tree exists to prevent. The read-only variant
					// (buildinfo + raw stamp scan, no exec) can't be a
					// root-privilege escalation by construction. Any loss of
					// verification fidelity is the price of not exec'ing a
					// binary we do not own: fail closed on an unknown version
					// rather than run it. The resolver is chosen up front so
					// the exec-capable one is never even called on this path.
					var procVersion string
					if rp.Supervisor == "openrc" || providerSupervisedByOpenRCFn(rp) {
						procVersion = providerVersionReadOnly(procExe)
					} else {
						procVersion = verifyProviderVersionFn(procExe)
					}
					observation = fmt.Sprintf("pid %d's running image reported version %q", rp.PID, procVersion)
					if sameReleaseVersion(procVersion, cfg.Tag) && !suppressImageConfirm {
						// Report the image's real path, not the /proc
						// handle the version was read through.
						shown := procExe
						if real, rerr := verifyRunningImagePathFn(rp.PID); rerr == nil {
							shown = real
						}
						fmt.Printf("verified %s running %s (pid %d; running image %s matches)\n", providerLabel(p), cfg.Tag, rp.PID, shown)
						// Record success AFTER verification confirms the new
						// version is actually running — signal delivery alone
						// is not proof that the handoff completed.
						if hotSwapTriggered {
							verifyRecordSuccessFn(p.StateDir)
						}
						verifyPruneBackupsFn(p.Binary, 2)
						return nil
					}
					// Version doesn't match yet — log what IS running so
					// operators can see progress instead of a black box.
					if i > 0 && i%5 == 0 {
						fmt.Printf("still waiting for %s (pid %d running %q, iteration %d/%d)...\n", cfg.Tag, rp.PID, procVersion, i+1, maxIterations)
					}
				} else {
					if !imageFallbackReported {
						fmt.Println("verify: the updater cannot read the provider's image (normal for a provider with the port-443 permission); asking the provider for its own version")
						imageFallbackReported = true
					}
					sockVersion, ok := verifySocketVersionFn(rp, rp.PID)
					// /proc/<pid>/exe is unreadable (typically permission denied
					// for a non-dumpable binary with file capabilities). Do NOT
					// treat that as "restart did not land": fall back to
					// evidence that does not need the link — the process start
					// time being after the binary swap time (the installed
					// binary's mtime), the control socket reporting the new
					// version, and the pid changing — while still failing when
					// the restart really did not land (same pid, old version,
					// unit not active).
					startedAfterSwap := false
					if !swapTime.IsZero() {
						if after, aerr := verifyProcessStartedAfterFn(rp.PID, swapTime); aerr == nil {
							startedAfterSwap = after
						}
					}
					landed := rp.PID != oldPID || startedAfterSwap
					// The on-disk installed binary's stamped version. Reading
					// the file is root-owned and readable; it is NOT the
					// running image (which would be tautological after a swap),
					// but combined with "a NEW pid started after that file was
					// written" it establishes that the new process runs the
					// new binary.
					binaryStamp := ""
					if p.Binary != "" {
						binaryStamp = verifyProviderVersionReadOnlyFn(p.Binary)
					}
					observation = fmt.Sprintf("pid %d's running image was unreadable; no verified socket answer from that pid", rp.PID)
					if ok {
						observation = fmt.Sprintf("pid %d's running image was unreadable; its control socket reported version %q", rp.PID, sockVersion)
					}
					socketProves := ok && sameReleaseVersion(sockVersion, cfg.Tag) && landed
					// A peer-checked running version outranks the installed file.
					stampProves := !ok && startedAfterSwap && sameReleaseVersion(binaryStamp, cfg.Tag)
					if (socketProves || stampProves) && !suppressImageConfirm {
						var why string
						if socketProves {
							why = "the provider reported this version on its control socket"
							if rp.PID == oldPID && startedAfterSwap {
								why += ", and the process started after the binary swap"
							}
						} else {
							why = fmt.Sprintf("pid %d started after the binary swap and the installed binary is stamped %s", rp.PID, binaryStamp)
						}
						fmt.Printf("verified %s running %s (pid %d; %s)\n", providerLabel(p), cfg.Tag, rp.PID, why)
						if hotSwapTriggered {
							verifyRecordSuccessFn(p.StateDir)
						}
						verifyPruneBackupsFn(p.Binary, 2)
						return nil
					}
				}
			}
		}

		if !matched {
			// No entry satisfies the full readiness predicate. Two cases
			// used to be indistinguishable here — and silent for the whole
			// wait window: the state dir is missing from discovery entirely
			// (a state-dir mismatch), or its entry is present but not ready
			// (typically the stale pre-restart process, whose swapped-out
			// binary reads as binaryDeleted). Report each case once, then a
			// bounded heartbeat so a long wait stays visible.
			notReady := make([]string, 0, 1)
			for _, rp := range providers {
				if rp.StateDir == p.StateDir && rp.StateDir != "" {
					notReady = append(notReady, fmt.Sprintf("pid %d, binaryDeleted=%t", rp.PID, rp.BinaryDeleted))
				}
			}
			if len(notReady) > 0 {
				if !notReadyReported {
					notReadyReported = true
					fmt.Printf("verify: provider entry for state dir %q present but not ready (%s) — restart has not landed\n", p.StateDir, strings.Join(notReady, "; "))
				}
			} else if !missReported {
				missReported = true
				dirs := make([]string, 0, len(providers))
				for _, rp := range providers {
					dirs = append(dirs, fmt.Sprintf("%q", rp.StateDir))
				}
				seen := "(none)"
				if len(dirs) > 0 {
					seen = strings.Join(dirs, ", ")
				}
				fmt.Printf("verify: no provider entry matches state dir %q; discovery sees: %s\n", p.StateDir, seen)
			}
			if i > 0 && i%5 == 0 {
				fmt.Printf("verify: no matching provider yet (iteration %d/%d; discovery sees %d provider(s))\n", i+1, maxIterations, len(providers))
			}
		}

		// Early exit: if the old PID is dead and no new provider appeared,
		// the restart failed outright — don't waste the full timeout.
		//
		// Guards (all three fix real bugs found in review):
		//  1. i > 10: systemd RestartSec=5s + process init routinely
		//     takes 10–15s under load; 4 iterations (~13s) is too aggressive.
		//  2. oldPID > 0: when updating a stopped provider or one whose PID
		//     was not resolved, oldPID is 0 and pidIsAlive(0) always returns
		//     false, causing a false-positive early exit.
		//  3. !hotSwapTriggered: during HotSwap the candidate needs the full
		//     80s window; early-exiting at ~25s would report a failed handoff
		//     for a healthy in-progress takeover.
		if !hotSwapTriggered && i > 10 && oldPID > 0 && !pidChanged && !verifyPidIsAliveFn(oldPID) {
			fmt.Printf("provider %s (pid %d) exited but no new provider found after ~%ds — restart may have failed\n", providerLabel(p), oldPID, 3+i*2)
			break
		}
	}

	if hotSwapTriggered {
		// The last loop poll runs just before the window ends. A successor
		// ACK can still land after it while the retiring parent drains, so
		// keep asking for the takeover proof for a short bounded settle
		// window. A completed takeover is confirmed here (or a different
		// instance is remembered for the rollback guard below) instead of
		// replacing the installed binary underneath the new instance.
		const settlePolls = 5
		for settle := 0; settle < settlePolls; settle++ {
			if settle > 0 {
				verifySleepFn(1 * time.Second)
			}
			proof, ok := verifyTakeoverProofFn(p)
			if recordProofAnswer(proof, ok) {
				return nil
			}
		}
	}

	// Verification failed:
	if hotSwapTriggered {
		if proofObservation != "" {
			observation = proofObservation + "; " + observation
		}
		// Verification timed out — record the decline with reason
		// "takeover_failed" so operators can see it in Prometheus.
		verifyRecordDeclineFn(p.StateDir, "takeover_failed")
		fmt.Printf("❌ Could not confirm the HotSwap handoff during the verification window.\n")
		// A different provider instance already owns the control socket
		// (it answered with another instance id than the pre-trigger
		// snapshot, or answered with proof fields when the snapshot was a
		// legacy answer). Rolling the binary back under that instance
		// would be wrong even while the old PID is still alive.
		if lastProofSeen && lastProof.InstanceID != "" && lastProof.InstanceID != proofAnchor.InstanceID {
			return fmt.Errorf("update %s: HotSwap takeover is not confirmed: %s; a different provider instance is answering on the control socket, so the installed binary was not rolled back. Check `urnet-tools status` and the provider logs", providerLabel(p), observation)
		}
		// The parent answered the last poll with its own instance id: the
		// candidate never took over, and the usual reason is that the new
		// binary does not start. Left installed, it is what the next restart
		// runs, with nothing serving. So go on to the rollback. A successor
		// that takes over in the moment after the poll already has its image
		// loaded and keeps running; only its next restart is on the old one.
		//
		// Anything else a proof-capable provider says is not evidence that the
		// parent still serves. When the socket is silent, or the pre-trigger
		// snapshot failed and there is no instance to compare, the handoff may
		// well have landed (a successor that took traffic but failed its
		// socket bind, a parent still draining), and the installed binary is
		// the successor's.
		if parentServing {
			observation = "takeover is not confirmed, the previous provider still answers on its control socket; " + observation
		} else if proofSnapshotFailed || proofCapable {
			return fmt.Errorf("update %s: HotSwap takeover is not confirmed: %s; the installed binary was not rolled back because the takeover could not be confirmed over the control socket. Check `urnet-tools status` and the provider logs to see whether the handoff landed", providerLabel(p), observation)
		}
		// A failed liveness probe does not prove an exit: on Unix even a
		// permission error fails the probe. Do not roll back in that case.
		if !verifyPidIsAliveFn(oldPID) {
			return fmt.Errorf("update %s: previous PID %d did not pass the liveness check; if it exited after HotSwap, that normally means takeover occurred, but takeover is not confirmed. Could not confirm version %s: %s. The binary was not rolled back because the previous process could not be confirmed alive. Check `urnet-tools status` and the provider logs", providerLabel(p), oldPID, cfg.Tag, observation)
		}
		rollback := "no backup was supplied; binary was not rolled back"
		if backup != "" {
			fmt.Printf("🔄 Restoring previous binary from backup %s...\n", backup)
			// Route rollback through installBinary for atomic temp+rename, never in-place truncate (F-4)
			if rerr := installProviderBinary(backup, p.Binary, p.installUser); rerr != nil {
				fmt.Printf("warning: atomic rollback failed: %v\n", rerr)
				return fmt.Errorf("update %s: could not confirm HotSwap version %s: %s; rollback from %s failed: %w; the installed binary remains at %s; provider PID %d was not restarted", providerLabel(p), cfg.Tag, observation, backup, rerr, p.Binary, oldPID)
			} else {
				rollback = "previous binary restored"
				fmt.Printf("✅ Previous binary restored; PID %d passed the earlier liveness check.\n", oldPID)
				// The unit must not outlive the binary it was migrated for:
				// if the restored binary cannot send READY=1 at startup, its
				// next start under Type=notify would fail.
				if !isHotSwapSupportedVersion(verifyProviderVersionFn(p.Binary)) {
					if _, derr := demoteUnitToSimple(p); derr != nil {
						return fmt.Errorf("update %s: could not confirm HotSwap version %s: %s; previous binary restored at %s; live provider PID %d was not restarted, but unit demotion failed: %w. Do not restart until repaired: for a user unit run `systemctl --user edit %s`, or for a system unit run `sudo systemctl edit %s`; set [Service] Type=simple, then run the corresponding `systemctl --user daemon-reload` or `sudo systemctl daemon-reload`", providerLabel(p), cfg.Tag, observation, p.Binary, oldPID, derr, updateQuoteUnit(p.Unit), updateQuoteUnit(p.Unit))
					}
				}
			}
		}
		return fmt.Errorf("update %s: could not confirm HotSwap version %s: %s; %s; provider PID %d passed the liveness check and was not restarted; check provider status and logs", providerLabel(p), cfg.Tag, observation, rollback, oldPID)
	}

	return fmt.Errorf("update %s: binary swapped to %s but restart did not take effect or could not be verified: %s; check the provider's logs", providerLabel(p), cfg.Tag, observation)
}

// restartProvider restarts the systemd unit (system or user level) that owns
// the provider process. Falls back gracefully when systemd is unavailable.
func restartProvider(p Provider) error {
	if runtime.GOOS == "windows" {
		// No unit owns the provider on Windows: stop/start it directly.
		return restartProviderOnWindows(p)
	}
	if runtime.GOOS == "freebsd" || runtime.GOOS == "openbsd" {
		// rc.d owns the service on FreeBSD and OpenBSD (rcctl); systemd never exists there. Without
		// this branch an update swaps the binary and then fails to restart,
		// leaving the old image running and the new one on disk.
		return bsdServiceControl(p, "restart")
	}
	// OpenRC host: when the running provider is the process supervise-daemon
	// supervises, restart the service through rc-service (this is the
	// update flow's stop/start path — HotSwap declines under OpenRC).
	if handled, err := openrcRestartService(p); handled {
		return err
	}
	if p.Unit != "" {
		// Determine the unit's real scope up front (isUserUnit checks whether
		// a systemd system unit file exists). A user-owned unit MUST be
		// restarted in the owning user's --user session first: restarting it
		// via the system scope prompts for root/polkit (systemd1.manage-units)
		// or fails outright non-interactively. Only treat it as a system unit
		// when there is genuinely a system unit file. This was the bug: the
		// previous order tried the SYSTEM scope first, so a user-owned
		// provider demanded the root password on some boxes and failed
		// outright on others.
		userScoped := isUserUnit(p.Unit)
		if userScoped && p.User != "" {
			// Restart in the owning user's --user session (no root/polkit).
			args := append([]string{"systemctl"}, systemctlUserArgs(p.User)...)
			args = append(args, "restart", p.Unit)
			out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
			if err == nil {
				fmt.Printf("restarted %s (user %s)\n", p.Unit, p.User)
				return nil
			}
			// If the user session is unreachable (not logged in / no manager),
			// fall through to the PID-signal fallback below rather than
			// demanding root or erroring the whole update.
			if !strings.Contains(string(out), "not found") && !strings.Contains(string(out), "No such") &&
				!strings.Contains(string(out), "Could not get properties") && !strings.Contains(string(out), "Failed to connect") {
				return fmt.Errorf("systemctl --user restart %s: %v (%s)", p.Unit, err, strings.TrimSpace(string(out)))
			}
		} else if userScoped && p.User == "" {
			// Unit looks user-scoped but no owning user was resolved (e.g.
			// no passwd entry, or system unit with no User= directive).
			// Try system scope as a fallback — it costs one failed systemctl
			// at worst, and avoids the "neither branch matches" dead zone.
			out, err := exec.Command("systemctl", "restart", p.Unit).CombinedOutput()
			if err == nil {
				fmt.Printf("restarted %s (system fallback, user unknown)\n", p.Unit)
				return nil
			}
			if !strings.Contains(string(out), "not found") && !strings.Contains(string(out), "No such") {
				return fmt.Errorf("unit %s looks user-scoped but no owning user resolved; system restart failed: %v (%s)",
					p.Unit, err, strings.TrimSpace(string(out)))
			}
		} else if !userScoped && usesSystemRequests(p.Unit) {
			if err := requestSystemService("restart"); err != nil {
				return err
			}
			fmt.Printf("restarted %s\n", p.Unit)
			return nil
		} else if !userScoped {
			// Genuinely system-owned unit: restart via the system manager.
			out, err := exec.Command("systemctl", "restart", p.Unit).CombinedOutput()
			if err == nil {
				fmt.Printf("restarted %s\n", p.Unit)
				return nil
			}
			if !strings.Contains(string(out), "not found") && !strings.Contains(string(out), "No such") {
				return fmt.Errorf("systemctl restart %s: %v (%s)", p.Unit, err, strings.TrimSpace(string(out)))
			}
		}
	}
	if p.User != "" && p.PID > 0 {
		// No systemd ownership resolved: do NOT signal the process.
		// Sending SIGINT to a bare process without a unit just kills it
		// permanently — the provider won't restart. Return an
		// actionable error so the operator can restart manually.
		return fmt.Errorf("no systemd unit resolved for %s — restart the provider manually (pid %d)", providerLabel(p), p.PID)
	}
	return fmt.Errorf("could not restart provider %s — restart the owning unit manually", providerLabel(p))
}

// downloadFile fetches url into path (atomic-ish: temp file + rename).
func downloadFile(url, path string) error {
	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: status %d", url, resp.StatusCode)
	}
	tmp := path + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, resp.Body)
	f.Close()
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// verifySHA256 checks the file's sha256 against the expected hex digest.
func verifySHA256(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("sha256 mismatch: got %s want %s", got, want)
	}
	return nil
}

// tarRelPath returns the in-archive path of the provider binary for goos.
//
// Tar headers always use forward slashes regardless of host OS; using
// filepath.Join here would produce backslashes on Windows and the
// in-archive lookup would never match.
func tarRelPath(goos, arch string) string {
	if goos == "windows" {
		return path.Join("windows", arch, "provider.exe")
	}
	if goos == "openbsd" {
		// The universal tarball ships openbsd/<arch>/provider. Without this
		// case the fallthrough stages the LINUX ELF on an OpenBSD box.
		return path.Join("openbsd", arch, "provider")
	}
	if goos == "freebsd" {
		// The universal tarball ships freebsd/<arch>/provider. Without this
		// case the fallthrough installs the LINUX ELF on a FreeBSD box, where
		// isRecognizedExecutable accepts it as a valid ELF and the wrong-asset
		// guard never fires.
		return path.Join("freebsd", arch, "provider")
	}
	if goos == "darwin" {
		// Same trap as freebsd: the universal tarball ships darwin/<arch>/provider,
		// and the fallthrough would stage the LINUX ELF on macOS, which the Mach-O
		// check then refuses — so every macOS update failed after a correct download.
		return path.Join("darwin", arch, "provider")
	}
	return path.Join("linux", arch, "provider")
}

// extractSingleFile extracts exactly one file from a .tar.gz to dst.
func extractSingleFile(tarball, relPath, dst string) error {
	f, err := os.Open(tarball)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Name == relPath || strings.TrimPrefix(hdr.Name, "./") == relPath {
			out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
			if err != nil {
				return err
			}
			_, cerr := io.Copy(out, tr)
			out.Close()
			return cerr
		}
	}
	return fmt.Errorf("path %s not found in tarball", relPath)
}

// installBinary copies src to dst preserving ownership for the given user,
// then atomically renames into place.
//
// installBinary stages a new binary from src to dst using an unpredictable
// temp name (os.CreateTemp) to prevent symlink-planting attacks. The write
// goes to a temp file (same filesystem) and is os.Rename'd over dst — never
// O_TRUNC in place. The running provider may still be executing from dst
// during an update; overwriting that inode in place risks SIGBUS/SIGSEGV on
// demand-paging, while rename(2) leaves the old inode serving already-open
// processes and only new execve's see the new file.
//
// Run as root it works with the rights of the account that owns dst's directory,
// and the new file belongs to that account. In a directory only root can change
// the file stays root's: the service user needs read and execute only, which
// 0755 gives it.
func installBinary(src, dst, user string) error {
	account := accountForDir(filepath.Dir(dst), user)
	in, err := openInstallSource(src, dst, account)
	if err != nil {
		return err
	}
	defer in.Close()
	return account.run(func() error { return installOpenBinary(in, dst) })
}

func installOpenBinary(in io.Reader, dst string) error {
	// M1 fix: use unpredictable temp name instead of predictable dst+".new"
	// to prevent symlink-planting attacks by a lower-privileged user.
	tmpFile, err := os.CreateTemp(filepath.Dir(dst), "urnetwork-new-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	newPath := tmpFile.Name()
	// Keep the fd open and write through it — closing then reopening by
	// path leaves a TOCTOU window where an attacker can swap the file for
	// a symlink. Writing through the held fd writes to the real inode.
	if _, err := io.Copy(tmpFile, in); err != nil {
		tmpFile.Close()
		os.Remove(newPath)
		return err
	}
	if err := fsyncFile(tmpFile); err != nil {
		tmpFile.Close()
		os.Remove(newPath)
		return err
	}
	// Apply the mode through the HELD descriptor, not by path: a
	// lower-privileged writer in the temp dir can swap newPath for a
	// symlink between tmpFile.Close() and a path-based os.Chmod,
	// and that would follow it to an arbitrary target (update.go CRITICAL).
	// fchmod on the open fd acts on the real inode we wrote.
	if err := tmpFile.Chmod(0o755); err != nil {
		tmpFile.Close()
		os.Remove(newPath)
		return err
	}
	// Close only after all metadata is applied via the fd.
	if err := tmpFile.Close(); err != nil {
		os.Remove(newPath)
		return err
	}
	if err := os.Rename(newPath, dst); err != nil {
		os.Remove(newPath)
		return fmt.Errorf("rename %s -> %s: %w", newPath, dst, err)
	}
	// Sync the parent directory so the rename survives a crash before
	// the directory's own metadata is committed. Without this, a power
	// loss after rename but before the dir entry is persisted can lose
	// the new binary path.
	if dir, err := os.Open(filepath.Dir(dst)); err == nil {
		dir.Sync()
		dir.Close()
	}
	return nil
}

// backupName returns the timestamped backup path for a binary — distinct
// names even for repeated updates within the same second are NOT guaranteed
// at second resolution, but the timestamp carries the wall clock so backups
// never collide across seconds. Extracted as a pure
// helper so tests call production logic.
func backupName(binary string, at time.Time) string {
	return binary + ".bak-" + at.UTC().Format("20060102T150405.000000000Z")
}

// pruneBackups removes older .bak-* backups for a binary, keeping the
// newest 'keep' entries. Best-effort: removal errors are logged but never
// fail the caller. Called before writing a new backup (to free disk space)
// and via defer after updateProvider returns (to handle success and failure
// paths uniformly).
func pruneBackups(binaryPath string, keep int) {
	dir := filepath.Dir(binaryPath)
	base := filepath.Base(binaryPath)
	matches, _ := filepath.Glob(filepath.Join(dir, base+".bak-*"))
	sort.Strings(matches)
	if len(matches) > keep {
		for _, old := range matches[:len(matches)-keep] {
			os.Remove(old)
		}
	}
}

// copyFile copies src to dst preserving mode.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, info.Mode())
	if err != nil {
		return err
	}
	_, cerr := io.Copy(out, in)
	if cerr != nil {
		out.Close()
		return cerr
	}
	// Fsync the file contents (data durability) before close. On ext4
	// data=ordered the rename is ordered after data, so this is usually safe
	// without Sync, but on other filesystems and on power loss the risk is a
	// zero-length provider binary at the canonical path.
	if err := fsyncFile(out); err != nil {
		out.Close()
		return fmt.Errorf("fsync %s: %w", dst, err)
	}
	// Close flushes buffered data — a disk-full or I/O error here would
	// otherwise be lost and the copy reported successful.
	if cerr = out.Close(); cerr != nil {
		return fmt.Errorf("close %s: %w", dst, cerr)
	}
	return nil
}

// toolAssetName returns the release asset name for a tool binary:
// <base>-<os>-<arch> (e.g. urnet-tools-linux-amd64). Release assets are
// bare binaries — never a .exe suffix, even on Windows.
func toolAssetName(base, goos, arch string) string {
	return fmt.Sprintf("%s-%s-%s", base, goos, arch)
}

// programName returns the invoked binary's base name without a .exe suffix
// (urnet-tools or urnet-docker). Used for help text and messages that must
// name the tool the user actually invoked — a hardcoded "urnet-tools" is
// wrong when urnet-docker routes into the same code (verified 2026-08-12
// review).
func programName() string {
	base := "urnet-tools"
	if exe, err := os.Executable(); err == nil {
		if b := filepath.Base(exe); b != "" {
			base = strings.TrimSuffix(b, ".exe")
		}
	}
	return base
}

// runningToolAssetName derives the asset name from the ACTUAL running
// binary's base name, so the same code serves urnet-tools and urnet-docker
// without hardcoding which tool is updating. On Windows os.Executable()
// returns a name ending in .exe; the trailing .exe is stripped because
// release assets are bare (a mismatch here would look for the wrong asset —
// verified 2026-08-12 review). Returns an error rather than silently
// falling back to a default base name, which could target the WRONG tool's
// asset (urnet-tools vs urnet-docker).
func runningToolAssetName() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve own executable: %w", err)
	}
	base := filepath.Base(exe)
	// Strip a trailing .exe — Windows-convention: os.Executable() returns
	// the .exe name there, but release assets are bare. On non-Windows hosts
	// this is a no-op for any real tool binary (none ship with .exe names).
	base = strings.TrimSuffix(base, ".exe")
	if base == "" {
		return "", fmt.Errorf("empty executable base name for %q", exe)
	}
	return toolAssetName(base, runtime.GOOS, runtimeGOARCH()), nil
}

// toolAssetURL is the release download URL for a tool asset.
func toolAssetURL(tag, asset string) string {
	// M3 fix: escape tag in download URL to prevent path traversal.
	return fmt.Sprintf("https://github.com/full-bars/urnetwork-3.23-fix/releases/download/%s/%s", url.PathEscape(tag), asset)
}

// selfUpdateTool updates the running tool binary (urnet-tools or
// urnet-docker) in place from the release's tool asset. This is what makes
// the Go tool self-sustaining: `update` refreshes BOTH the providers AND the
// tool binary, so a box never needs the shell installer again.
//
// The flow mirrors updateProvider's safety shape: digest MANDATORY, sha256
// verify, ELF structural check, timestamped backup, atomic rename swap. The
// one deliberate difference: if the release predates tool assets (no digest),
// we SKIP with a notice instead of refusing the whole update — an old
// release can still update providers without a tool asset.
func selfUpdateTool(cfg updateConfig) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve own executable: %w", err)
	}
	return selfUpdateToolTo(exe, cfg)
}

// selfUpdateToolTo is the testable core of selfUpdateTool: swap the binary
// at exePath (not necessarily os.Executable) from cfg.ToolAssetURL with
// cfg.ToolDigest verification. See selfUpdateTool for the skip semantics.
func selfUpdateToolTo(exePath string, cfg updateConfig) error {
	if manager := findPackageManager(exePath, runtime.GOOS); manager != nil {
		return errPackageManaged(exePath, manager)
	}
	if cfg.StageDir == "" {
		return fmt.Errorf("self-update: stage dir required (real disk, not /tmp)")
	}
	if cfg.ToolDigest == "" {
		// Release predates tool assets (pre-v3.23.0-fix.28). Skipping is
		// correct — there is nothing verified to install. Providers still
		// update via the tarball path. This is a skip, not a failure: the
		// caller (cmdUpdate) checks ToolDigest != "" before invoking and
		// prints "skipped" itself; this guard exists for direct callers.
		return fmt.Errorf("no sha256 digest for %s asset %q; release predates tool assets — nothing to update", cfg.Tag, cfg.ToolAsset)
	}
	if err := os.MkdirAll(cfg.StageDir, 0o755); err != nil {
		return fmt.Errorf("stage dir: %w", err)
	}

	// Skip when already current: compare the installed binary against the
	// release digest BEFORE downloading (no point re-downloading ourselves).
	if cur, err := fileSHA256(exePath); err == nil && strings.EqualFold(cur, cfg.ToolDigest) {
		fmt.Printf("tool %s already on %s\n", cfg.ToolAsset, cfg.Tag)
		return nil
	}

	// A previous update's .old file may still exist (Windows keeps it locked
	// until the updater process exits). Sweep it now — we are running, so the
	// prior updater has exited.
	cleanupStaleBackups(exePath)

	url := cfg.ToolAssetURL
	if url == "" {
		url = toolAssetURL(cfg.Tag, cfg.ToolAsset)
	}
	staged := filepath.Join(cfg.StageDir, cfg.ToolAsset)
	// Reuse an already-staged copy when its digest matches (the update flow
	// pre-stages this exact asset for the restart-escalation path — never
	// download the same verified file twice).
	if cur, serr := fileSHA256(staged); serr == nil && strings.EqualFold(cur, cfg.ToolDigest) {
		fmt.Println("staged tool already verified")
	} else {
		fmt.Printf("downloading %s\n", url)
		if err := downloadFile(url, staged); err != nil {
			return fmt.Errorf("download tool: %w", err)
		}
		if err := verifySHA256(staged, cfg.ToolDigest); err != nil {
			return err
		}
		fmt.Println("tool sha256 verified")
	}
	signed, err := releasesignature.VerifyDownload(url, cfg.ToolAsset, cfg.ToolDigest, toolMustList(cfg)...)
	if err != nil {
		return fmt.Errorf("release signature: %w", err)
	}
	if signed {
		fmt.Println("release signature verified")
	}
	if !isRecognizedExecutable(staged) {
		return fmt.Errorf("staged tool %s is not a %s executable (corrupted or wrong asset) — refusing to install", staged, runtime.GOOS)
	}

	backup := backupName(exePath, time.Now())
	if _, err := os.Stat(backup); err == nil {
		return fmt.Errorf("backup %s already exists — refusing to overwrite; retry", backup)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("backup stat: %w", err)
	}

	// Windows-safe swap vs Unix atomic replace:
	// On Windows you cannot rename a .new over a running .exe (the kernel locks
	// the image section), but you CAN rename the running executable itself to a
	// .bak-* name.
	// On Unix, rename over a running image is atomic and supported; taking the
	// backup first via hard link or copy ensures the executable is never absent
	// from disk if interrupted mid-update.
	if runtime.GOOS == "windows" {
		if err := os.Rename(exePath, backup); err != nil {
			return fmt.Errorf("move current tool aside: %w", err)
		}
		fmt.Printf("moved %s -> %s\n", exePath, backup)

		// Swap in place. The tool runs as the invoking user (root or the
		// operator), so no chown is needed — installBinary with user="" keeps
		// current ownership.
		if err := installBinary(staged, exePath, ""); err != nil {
			// Restore the original before giving up — an update that fails
			// mid-swap must not leave the tool missing.
			if rerr := os.Rename(backup, exePath); rerr != nil {
				return fmt.Errorf("swap tool binary: %w (restore from %s failed: %v)", err, backup, rerr)
			}
			return fmt.Errorf("swap tool binary: %w", err)
		}
	} else {
		if err := backupToolBinary(exePath, backup); err != nil {
			return fmt.Errorf("backup tool: %w", err)
		}
		fmt.Printf("backed up %s -> %s\n", exePath, backup)

		if err := installBinary(staged, exePath, ""); err != nil {
			return fmt.Errorf("swap tool binary: %w", err)
		}
	}
	fmt.Printf("updated %s -> %s\n", cfg.ToolAsset, cfg.Tag)
	return nil
}

// backupToolBinary hard-links src to dst, falling back to a copy when the link
// is impossible. dst must not exist: os.Link reports EEXIST instead of
// replacing it, and copyFile opens with O_EXCL, so a path created after the
// os.Stat check is refused rather than truncated through a planted symlink.
func backupToolBinary(src, dst string) error {
	err := os.Link(src, dst)
	if err == nil {
		return nil
	}
	if os.IsExist(err) {
		return err
	}
	return copyFile(src, dst)
}

// cleanupStaleBackups removes .bak-* files left by earlier self-update
// swaps. On Windows a .old file stays locked by the process that created it
// until that process exits; because THIS process is running, any previous
// updater has exited and its .old is removable. Best-effort only — cleanup
// must never fail an update.
func cleanupStaleBackups(exePath string) {
	matches, err := filepath.Glob(exePath + ".bak-*")
	if err != nil {
		return
	}
	for _, m := range matches {
		_ = os.Remove(m)
	}
}

// fileSHA256 returns the hex sha256 of a file ("" on error).
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return readerSHA256(f)
}

func readerSHA256(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// migrateUnitToNotify detects a Type=simple systemd unit and automatically
// rewrites it to Type=notify so zero-downtime HotSwap can complete. This is
// the automatic fix for pre-v31.0 fleet nodes that were installed before
// Type=notify became the default in Provider_Install_Linux.sh.
//
// Only call this for a binary that sends READY=1 at startup
// (v3.23.0-fix.31.0+): under Type=notify a binary that never signals
// readiness fails to start. reconcileUnitTypeForBinary enforces that.
//
// Returns (migrated, err): migrated is true when the unit file was rewritten
// (meaning the caller must use a standard restart instead of HotSwap, because
// the ALREADY-RUNNING process lacks NOTIFY_SOCKET in its environment — HotSwap
// would fail with sd_notify timeout). A query, write, or reload error must
// abort the update before any restart.
func migrateUnitToNotify(p Provider) (bool, error) {
	if p.Unit == "" {
		return false, nil // no unit, nothing to migrate
	}

	// Check current type: only migrate from Type=simple.
	typ, err := unitTypeFunc(p)
	if err != nil {
		return false, fmt.Errorf("query unit type for %s: %w", p.Unit, err)
	}
	if typ == "" {
		return false, fmt.Errorf("query unit type for %s returned an empty type", p.Unit)
	}
	if typ == "notify" {
		fmt.Printf("HotSwap unit migration not needed: %s is already Type=notify\n", p.Unit)
		return false, nil
	}
	if typ != "simple" {
		fmt.Printf("HotSwap unit migration skipped: %s is Type=%s, not simple\n", p.Unit, typ)
		return false, nil
	}

	// Resolve the unit file's on-disk path via FragmentPath.
	unitPath, err := unitFilePathFunc(p)
	if err != nil {
		return false, fmt.Errorf("resolve unit file path for %s: %w", p.Unit, err)
	}
	if unitPath == "" {
		return false, fmt.Errorf("unit %s has no FragmentPath — cannot migrate", p.Unit)
	}

	// Read the current unit file.
	account, err := unitFileAccount(p, filepath.Dir(unitPath))
	if err != nil {
		return false, err
	}
	var content []byte
	if err := account.run(func() (err error) {
		content, err = readUnitFile(unitPath)
		return err
	}); err != nil {
		return false, fmt.Errorf("read unit file %s: %w", unitPath, err)
	}

	// Rewrite: Type=simple → Type=notify, add NotifyAccess=all if missing.
	newContent, changed := rewriteUnitContent(string(content))
	if !changed {
		// The effective Type is simple but the unit file offers nothing to
		// rewrite (for example Type=simple set by a drop-in, or no [Service]
		// section). Say so: a silent no-op leaves the operator believing the
		// migration ran and hotswap will start working.
		fmt.Printf("note: %s is Type=simple but its unit file cannot be migrated automatically; set Type=notify and NotifyAccess=all in %s or in the drop-in that sets Type=, then run `systemctl daemon-reload`. Updates keep using a service restart until then.\n", p.Unit, unitPath)
		return false, nil
	}

	// Back up the original unit file before overwriting. The backup goes
	// through a descriptor-pinned handle (see writeUnitBackup): a user
	// unit lives in a directory the provider user controls, and this runs
	// as root.
	if err := account.run(func() error { return writeUnitBackupIn(p.StateHome, unitPath, content) }); err != nil {
		return false, fmt.Errorf("backup unit file %s: %w", unitPath, err)
	}
	fmt.Printf("backed up unit file %s -> %s\n", unitPath, unitPath+".bak")

	if err := account.run(func() error { return replaceUnitFileIn(p.StateHome, unitPath, []byte(newContent)) }); err != nil {
		return false, fmt.Errorf("write updated unit file: %w", err)
	}
	fmt.Printf("migrated %s from Type=simple to Type=notify\n", unitPath)

	if err := daemonReloadFunc(p); err != nil {
		return true, fmt.Errorf("daemon-reload after unit migration: %w", err)
	}
	fmt.Println("daemon-reload completed after unit migration")

	// CRITICAL: Return true so the caller knows migration happened. The
	// already-running process does NOT have NOTIFY_SOCKET in its
	// environment (systemd only sets it for Type=notify at exec time).
	// HotSwap would send SIGUSR2, the provider would attempt
	// sd_notify, fail, and the CLI would wait 80s then roll back.
	// The caller must use a standard restart (which re-execs and gets
	// NOTIFY_SOCKET from systemd) instead.
	return true, nil
}

// resolveUnitFilePath returns the on-disk FragmentPath of a systemd unit by
// querying `systemctl show -p FragmentPath --value <unit>`, scoped to the
// user or system manager as appropriate. Returns "" when the unit has no
// file (e.g. transient units).
func resolveUnitFilePath(p Provider) (string, error) {
	var args []string
	userUnit := isUserUnit(p.Unit) && p.User != ""
	if userUnit {
		args = append([]string{"systemctl"}, systemctlUserArgs(p.User)...)
	} else {
		args = []string{"systemctl"}
	}
	args = append(args, "show", "-p", "FragmentPath", "--value", p.Unit)
	out, err := exec.Command(args[0], args[1:]...).Output()
	if err != nil {
		return "", fmt.Errorf("systemctl show -p FragmentPath %s: %w", p.Unit, err)
	}
	path := strings.TrimSpace(string(out))
	if userUnit && os.Geteuid() == 0 {
		return path, checkUserUnitPath(p, path)
	}
	return path, nil
}

// checkUserUnitPath checks the unit file path that an account's own service
// manager told root. The account can make it answer anything, so outside the
// account's home only a file with the name of the unit is accepted.
func checkUserUnitPath(p Provider, path string) error {
	home := p.StateHome
	if home == "" {
		home = homeForUser(p.User)
	}
	name := filepath.Base(path)
	if path == "" || name == p.Unit || home != "" && strings.HasPrefix(filepath.Clean(path), filepath.Clean(home)+"/") {
		return nil
	}
	// urnetwork@1.service comes from urnetwork@.service
	if at := strings.IndexByte(p.Unit, '@'); at >= 0 && name == p.Unit[:at+1]+filepath.Ext(p.Unit) {
		return nil
	}
	return fmt.Errorf("the service manager of %s names %s as the file of %s; root does not change it", p.User, path, p.Unit)
}

// rewriteUnitContent rewrites a systemd unit file's content, replacing
// Type=simple with Type=notify. If no NotifyAccess= directive exists in the
// file, it is added immediately after the Type= line. Returns the new
// content and whether any change was made.
func rewriteUnitContent(content string) (string, bool) {
	lines := strings.Split(content, "\n")
	changed := false
	hasNotifyAccess := false
	hasTypeKey := false
	serviceIdx := -1
	typeLineIdx := -1

	for i, line := range lines {
		if serviceIdx < 0 && strings.EqualFold(strings.TrimSpace(line), "[Service]") {
			serviceIdx = i
		}
		trimmed := strings.TrimSpace(line)
		// Strip inline comments (# and ;) before parsing.
		if idx := strings.IndexAny(trimmed, "#;"); idx >= 0 {
			trimmed = strings.TrimSpace(trimmed[:idx])
		}
		parts := strings.SplitN(trimmed, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])
		if strings.EqualFold(key, "Type") {
			hasTypeKey = true
		}
		if strings.EqualFold(key, "Type") && strings.EqualFold(val, "simple") {
			lines[i] = "Type=notify"
			changed = true
			typeLineIdx = i
		}
		if strings.EqualFold(key, "NotifyAccess") {
			hasNotifyAccess = true
		}
	}

	// Legacy Provider_Install_Linux.sh (since #546) wrote NO Type= line: the unit was
	// Type=simple by systemd's default and only a comment said so (the installer now
	// writes Type=notify directly). With no explicit Type= anywhere there is nothing
	// to rewrite, so add the line under [Service]; without this the migration was a
	// silent no-op on nodes legacy installers set up. A unit that does carry some other
	// Type= (oneshot, forking, ...) is left alone.
	if !changed && !hasTypeKey && serviceIdx >= 0 {
		insert := []string{"Type=notify"}
		if !hasNotifyAccess {
			insert = append(insert, "NotifyAccess=all")
		}
		out := make([]string, 0, len(lines)+len(insert))
		out = append(out, lines[:serviceIdx+1]...)
		out = append(out, insert...)
		out = append(out, lines[serviceIdx+1:]...)
		return strings.Join(out, "\n"), true
	}

	if !changed {
		return content, false
	}

	// Add NotifyAccess=all after the Type=notify line if not present.
	if !hasNotifyAccess && typeLineIdx >= 0 {
		newLines := make([]string, 0, len(lines)+1)
		for i, line := range lines {
			newLines = append(newLines, line)
			if i == typeLineIdx {
				newLines = append(newLines, "NotifyAccess=all")
			}
		}
		lines = newLines
	}

	return strings.Join(lines, "\n"), true
}

// daemonReloadForUnit runs `systemctl daemon-reload` scoped to the unit's
// manager (user or system). Returns the error so the caller can decide
// whether it's fatal.
func daemonReloadForUnit(p Provider) error {
	var args []string
	if isUserUnit(p.Unit) && p.User != "" {
		args = append([]string{"systemctl"}, systemctlUserArgs(p.User)...)
	} else {
		args = []string{"systemctl"}
	}
	args = append(args, "daemon-reload")
	out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("daemon-reload: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// unitFilePathFunc and daemonReloadFunc are overridable so tests can drive
// the unit rewrite against a temp file without a real systemd.
var (
	unitFilePathFunc = resolveUnitFilePath
	daemonReloadFunc = daemonReloadForUnit
)

func updateQuoteUnit(unit string) string {
	return "'" + strings.ReplaceAll(unit, "'", "'\\''") + "'"
}

// reconcileUnitTypeForBinary makes the unit's Type= safe for the binary
// about to run under it. A binary that sends READY=1 at its startup barrier
// (v3.23.0-fix.31.0+) gets Type=notify so HotSwap can transfer MainPID.
// Anything else, including a version that cannot be read, gets Type=simple:
// a wrong demotion only costs zero-downtime on the next update, while a
// wrong promotion fails every start. Returns true only when this call
// migrated the unit to notify.
func reconcileUnitTypeForBinary(p Provider, binaryVersion string) (bool, error) {
	if isHotSwapSupportedVersion(binaryVersion) {
		return migrateUnitToNotify(p)
	}
	if _, err := demoteUnitToSimple(p); err != nil {
		return false, err
	}
	return false, nil
}

// reportAlreadyCurrent is cmdUpdate's skip-branch body for a provider
// already on the target version. Split out (rather than inlined in
// cmdUpdate's loop) so the self-heal wiring itself — not just
// reconcileUnitTypeAndRestart in isolation — is under test: a future edit
// that drops this call from the skip branch without touching
// reconcileUnitTypeAndRestart would otherwise pass every existing test
// while silently reintroducing the "no-op update never checks the unit"
// gap this exists to close.
func reportAlreadyCurrent(p Provider, cfg updateConfig) {
	migrated, rerr := reconcileUnitTypeAndRestart(p)
	switch {
	case rerr != nil:
		fmt.Fprintf(os.Stderr, "update %s: systemd unit reconcile failed: %v\n", providerLabel(p), rerr)
	case migrated:
		fmt.Printf("provider %s already on %s (systemd unit reconciled for HotSwap)\n", providerLabel(p), cfg.Tag)
	default:
		fmt.Printf("provider %s already on %s\n", providerLabel(p), cfg.Tag)
	}
}

// reconcileUnitTypeAndRestart brings a provider's systemd unit Type= into
// agreement with the currently-installed binary (see
// reconcileUnitTypeForBinary) even when no new release is being installed.
// updateProvider already reconciles after every binary swap; this covers
// the other case — cmdUpdate's skip branch, where the provider is already
// on the target version — so a unit clobbered by a re-run of the installer
// (which always writes Type=simple, unaware of any prior HotSwap
// migration) self-heals on the very next `update` instead of staying
// broken until a new release ships.
//
// A migration to Type=notify needs a restart to actually take effect: the
// already-running process was exec'd before the migration and lacks
// NOTIFY_SOCKET (systemd only sets it for a process started under
// Type=notify). Without this restart, the unit would read as notify on the
// NEXT update, which would then attempt a real HotSwap (SIGUSR2) against a
// process that still cannot send sd_notify — the exact scenario the
// migratedUnit gate in updateProvider exists to prevent, just deferred by
// one cycle instead of avoided. A demotion to Type=simple needs no
// restart: it only protects a future start from hanging and does not
// affect the process already running.
//
// Returns whether the unit was migrated (never true for a demotion — see
// reconcileUnitTypeForBinary) and any error from the migration or restart.
func reconcileUnitTypeAndRestart(p Provider) (bool, error) {
	// Always ensure SIGPIPE restart drop-in, independent of type migration.
	if _, err := ensureSigpipeRestartDropIn(p); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %s: SIGPIPE restart drop-in not installed: %v\n", p.Unit, err)
	}
	migrated, err := reconcileUnitTypeForBinary(p, verifyProviderVersionFn(p.Binary))
	if err != nil || !migrated {
		return migrated, err
	}
	if !p.Running || p.PID <= 0 {
		// Nothing running to restart; the migrated unit picks up
		// NOTIFY_SOCKET on its own next normal start.
		return true, nil
	}
	fmt.Printf("unit migrated to Type=notify; restarting %s so the running process picks up NOTIFY_SOCKET\n", providerLabel(p))
	if err := restartForUpdate(p); err != nil {
		return true, fmt.Errorf("restart after unit migration: %w", err)
	}
	if err := verifyPlainRestart(p); err != nil {
		return true, fmt.Errorf("restart after unit migration did not take effect: %w", err)
	}
	fmt.Printf("verified %s restarted under the migrated unit\n", providerLabel(p))
	return true, nil
}

// verifyPlainRestart waits for a provider's PID to change after a restart
// that does not change the binary version. reconcileUnitTypeAndRestart's
// restart exists purely to hand the process NOTIFY_SOCKET, so there is no
// version to poll for — only "a new process came up in this state dir."
// Package-level verify*Fn vars (shared with verifyRestartLoop) keep this
// testable without real sleeps or process discovery.
func verifyPlainRestart(p Provider) error {
	oldPID := p.PID
	verifySleepFn(3 * time.Second)
	for i := 0; i < 15; i++ { // ~45s
		for _, rp := range verifyDiscoverFn() {
			if rp.StateDir == p.StateDir && rp.StateDir != "" && rp.PID != 0 && rp.PID != oldPID && !rp.BinaryDeleted {
				return nil
			}
		}
		verifySleepFn(2 * time.Second)
	}
	return fmt.Errorf("provider did not come back up with a new PID within 45s")
}

// demoteUnitToSimple rewrites a Type=notify unit back to Type=simple and
// reloads systemd. It undoes migrateUnitToNotify before a binary that does
// not send READY=1 at startup runs under the unit: a rollback restoring the
// previous binary, or an `update --tag` downgrade below v3.23.0-fix.31.0.
// Returns true when the unit file was rewritten.
func demoteUnitToSimple(p Provider) (bool, error) {
	if p.Unit == "" {
		return false, nil
	}
	typ, err := unitTypeFunc(p)
	if err != nil {
		return false, fmt.Errorf("query unit type for %s: %w", p.Unit, err)
	}
	if typ == "" {
		return false, fmt.Errorf("query unit type for %s returned an empty type", p.Unit)
	}
	if typ != "notify" && typ != "notify-reload" {
		return false, nil
	}
	unitPath, err := unitFilePathFunc(p)
	if err != nil {
		return false, fmt.Errorf("resolve unit file path for %s: %w", p.Unit, err)
	}
	if unitPath == "" {
		return false, fmt.Errorf("unit %s has no FragmentPath, cannot restore Type=simple", p.Unit)
	}
	account, err := unitFileAccount(p, filepath.Dir(unitPath))
	if err != nil {
		return false, err
	}
	var content []byte
	if err := account.run(func() (err error) {
		content, err = readUnitFile(unitPath)
		return err
	}); err != nil {
		return false, fmt.Errorf("read unit file %s: %w", unitPath, err)
	}
	newContent, changed := rewriteUnitContentToSimple(string(content))
	if !changed {
		return false, fmt.Errorf("unit %s is effectively Type=%s but %s has no matching notify type to demote; check its drop-ins", p.Unit, typ, unitPath)
	}
	if err := account.run(func() error { return replaceUnitFileIn(p.StateHome, unitPath, []byte(newContent)) }); err != nil {
		return false, fmt.Errorf("write unit file %s: %w", unitPath, err)
	}
	fmt.Printf("restored %s to Type=simple\n", unitPath)
	if err := daemonReloadFunc(p); err != nil {
		return true, fmt.Errorf("daemon-reload after restoring Type=simple: %w", err)
	}
	if effective, err := unitTypeFunc(p); err != nil {
		return true, fmt.Errorf("verify unit type for %s: %w", p.Unit, err)
	} else if effective == "" {
		return true, fmt.Errorf("verify unit type for %s returned an empty type", p.Unit)
	} else if effective == "notify" || effective == "notify-reload" {
		return true, fmt.Errorf("%s remains Type=%s after reload; check its drop-ins", p.Unit, effective)
	}
	return true, nil
}

// writeUnitBackup writes <unitPath>.bak next to the unit file, handing it
// to the directory owner through a descriptor-pinned handle: the write and
// its ownership are relative to one open directory, so a unit directory
// that is a symlink (or is swapped for one) cannot aim a root backup write
// at another tree.
func writeUnitBackup(unitPath string, content []byte) error {
	return writeUnitBackupIn("", unitPath, content)
}

// writeUnitBackupIn is writeUnitBackup with a trusted home root (see
// Provider.StateHome): a unit dir beneath it is walked without following
// symlinks.
func writeUnitBackupIn(root, unitPath string, content []byte) error {
	dir, name := filepath.Dir(unitPath), filepath.Base(unitPath)+".bak"
	h, err := openStateDirIn(root, dir)
	if err != nil {
		return err
	}
	defer h.Close()
	if os.Geteuid() != 0 {
		h.keepCreatorOwnership() // only root can give a file to the directory's group
	}
	return h.writeOwned(name, content, 0o644)
}

// replaceUnitFile atomically replaces a unit file. A user unit lives in a
// directory the provider user controls while this runs as root, so the temp
// file goes through a descriptor-pinned handle: the write and its ownership
// are relative to one open directory, and a unit directory that is a symlink
// (or is swapped for one) cannot aim a root write at another tree.
// rename(2) replaces a symlink at the final path rather than writing through
// it.
func replaceUnitFile(unitPath string, content []byte) error {
	return replaceUnitFileIn("", unitPath, content)
}

// replaceUnitFileIn is replaceUnitFile with a trusted home root (see
// Provider.StateHome).
func replaceUnitFileIn(root, unitPath string, content []byte) error {
	dir, tmpName := filepath.Dir(unitPath), filepath.Base(unitPath)+".tmp"
	h, err := openStateDirIn(root, dir)
	if err != nil {
		return err
	}
	defer h.Close()
	if os.Geteuid() != 0 {
		h.keepCreatorOwnership() // only root can give a file to the directory's group
	}
	if err := h.writeOwned(tmpName, content, 0o644); err != nil {
		return err
	}
	if err := h.rename(tmpName, filepath.Base(unitPath)); err != nil {
		h.removeAll(tmpName)
		return err
	}
	return nil
}

// readUnitFile reads a unit file, refusing a symlink. This runs as root
// against a path in a directory the provider user may control: following a
// link there would read an arbitrary root-only file, and migration copies
// what it read into a world-readable .bak.
func readUnitFile(unitPath string) ([]byte, error) {
	fi, err := os.Lstat(unitPath)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing to read %s: path is a symlink", unitPath)
	}
	return os.ReadFile(unitPath)
}

// rewriteUnitContentToSimple is the inverse of rewriteUnitContent: it turns
// Type=notify back into Type=simple. NotifyAccess= stays; it is harmless
// under Type=simple, and removing it could drop a directive an operator set.
func rewriteUnitContentToSimple(content string) (string, bool) {
	lines := strings.Split(content, "\n")
	changed := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if idx := strings.IndexAny(trimmed, "#;"); idx >= 0 {
			trimmed = strings.TrimSpace(trimmed[:idx])
		}
		key, val, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(key), "Type") && (strings.EqualFold(strings.TrimSpace(val), "notify") || strings.EqualFold(strings.TrimSpace(val), "notify-reload")) {
			lines[i] = "Type=simple"
			changed = true
		}
	}
	return strings.Join(lines, "\n"), changed
}

// providerManifestName is the name a signed list uses for the provider archive
// at raw. A mirror may serve it under another name.
func providerManifestName(raw, tag string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if name := path.Base(u.Path); strings.HasPrefix(name, "urnetwork-provider-") {
		return name, nil
	}
	return "urnetwork-provider-" + tag + ".tar.gz", nil
}

// toolMustList is what a signed manifest must also name before urnet-tools is
// installed: the tool has the same file name in every release.
func toolMustList(cfg updateConfig) []string {
	if cfg.ToolPinnedByURL {
		return nil
	}
	return []string{"urnetwork-provider-" + cfg.Tag + ".tar.gz"}
}
