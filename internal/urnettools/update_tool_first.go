package urnettools

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strconv"
	"strings"
)

// urnetUpdateReexecEnv is set in the environment of a re-executed tool process
// when the running tool installs a newer release tool first before continuing
// with the provider update. It acts as both a loop guard (preventing further
// re-exec) and a signal that the operator's update confirmation was already
// obtained in the parent process.
const urnetUpdateReexecEnv = "URNET_TOOLS_UPDATE_REEXEC"
const urnetUpdatePinnedEnv = "URNET_TOOLS_UPDATE_PINNED"

// urnetUpdateAutoTagEnv tells the re-executed tool that its --tag came from the
// release feed and not from the operator, so it must not go back a version.
const urnetUpdateAutoTagEnv = "URNET_TOOLS_UPDATE_AUTO_TAG"

type reexecIdentity struct {
	Unit, StateDir, User string
}

func reexecIdentities(providers []Provider) []reexecIdentity {
	ids := make([]reexecIdentity, 0, len(providers))
	for _, p := range providers {
		ids = append(ids, reexecIdentity{p.Unit, p.StateDir, p.User})
	}
	return ids
}

func sameReexecProviders(a, b []Provider) bool {
	if len(a) != len(b) {
		return false
	}
	counts := map[reexecIdentity]int{}
	for _, id := range reexecIdentities(a) {
		counts[id]++
	}
	for _, id := range reexecIdentities(b) {
		counts[id]--
	}
	for _, n := range counts {
		if n != 0 {
			return false
		}
	}
	return true
}

func reexecSingleTarget(providers []Provider, p Provider) (Target, error) {
	for _, target := range []Target{{Unit: p.Unit}, {StateDir: p.StateDir}} {
		if target.Unit == "" && target.StateDir == "" {
			continue
		}
		var matches []Provider
		for _, candidate := range providers {
			if target.matchProvider(candidate) {
				matches = append(matches, candidate)
			}
		}
		if sameReexecProviders(matches, []Provider{p}) {
			return target, nil
		}
	}
	return Target{}, fmt.Errorf("provider selection is ambiguous or changed")
}

// validateReexecSelection checks the actual parser's matching rules against the
// full inventory, including collisions with providers outside the selection.
func validateReexecSelection(providers, chosen []Provider) error {
	if len(chosen) == 0 {
		return fmt.Errorf("empty provider selection")
	}
	for _, p := range chosen {
		if p.Unit == "" && p.StateDir == "" {
			return fmt.Errorf("provider has neither unit nor state directory")
		}
	}
	var resolved []Provider
	var err error
	if len(chosen) == 1 {
		_, err = reexecSingleTarget(providers, chosen[0])
		if err != nil {
			return err
		}
		resolved = chosen
	} else {
		labels := make([]string, 0, len(chosen))
		for _, p := range chosen {
			label := providerLabel(p)
			if label == "" || strings.Contains(label, ",") || strings.TrimSpace(label) != label {
				return fmt.Errorf("provider label cannot be represented in an include list")
			}
			labels = append(labels, label)
		}
		resolved, err = selectByLabels(providers, labels)
		if err != nil {
			return err
		}
	}
	if !sameReexecProviders(resolved, chosen) {
		return fmt.Errorf("provider selection is ambiguous or changed")
	}
	return nil
}

func encodeReexecSelection(chosen []Provider) string {
	data, _ := json.Marshal(reexecIdentities(chosen))
	return string(data)
}

func reexecEnvironment(env []string, chosen []Provider) []string {
	out := make([]string, 0, len(env)+2)
	for _, entry := range env {
		if strings.HasPrefix(entry, urnetUpdateReexecEnv+"=") || strings.HasPrefix(entry, urnetUpdatePinnedEnv+"=") ||
			strings.HasPrefix(entry, urnetUpdateAutoTagEnv+"=") {
			continue
		}
		out = append(out, entry)
	}
	return append(out, urnetUpdateReexecEnv+"=1", urnetUpdatePinnedEnv+"="+encodeReexecSelection(chosen))
}

func checkReexecSelection(providers, chosen []Provider, encoded string) error {
	var expected []reexecIdentity
	if err := json.Unmarshal([]byte(encoded), &expected); err != nil || len(expected) == 0 {
		return fmt.Errorf("re-exec has no valid pinned provider selection; nothing updated")
	}
	var pinned []Provider
	for _, id := range expected {
		pinned = append(pinned, Provider{Unit: id.Unit, StateDir: id.StateDir, User: id.User})
	}
	if !sameReexecProviders(pinned, chosen) {
		return fmt.Errorf("re-exec provider selection changed; nothing updated")
	}
	if err := validateReexecSelection(providers, chosen); err != nil {
		return fmt.Errorf("re-exec provider selection changed: %v; nothing updated", err)
	}
	return nil
}

var (
	reExecToolFn     = reExecTool
	isToolNewerFn    = isToolNewer
	selfUpdateToolFn = selfUpdateTool
)

// isToolNewer compares the candidate release tag against the currently running
// tool version. Returns true only when the candidate version is deterministically
// newer than the running tool version. Local dev builds ("dev") are treated as
// unreleased head-of-tree and decline self-update by default.
func isToolNewer(candidateTag, runningVersion string) bool {
	if candidateTag == "" {
		return false
	}
	if runningVersion == "dev" {
		return false
	}
	if runningVersion == "" {
		return true
	}
	return compareVersionTags(candidateTag, runningVersion) > 0
}

// isToolNewerThanRunning checks whether candidateTag is newer than the running
// tool and ensures the installed binary does not already match toolDigest.
func isToolNewerThanRunning(candidateTag, toolDigest string) bool {
	if candidateTag == "" || toolDigest == "" {
		return false
	}
	exe := resolvedExecutablePath()
	if findPackageManager(exe, runtime.GOOS) != nil {
		// its package manager updates the tool, so there is no tool-first leg
		return false
	}
	if cur, ferr := fileSHA256(exe); ferr == nil && strings.EqualFold(cur, toolDigest) {
		return false
	}
	return isToolNewerFn(candidateTag, ToolVersion)
}

// sameReleaseVersion reports whether a binary's version stamp and a release
// tag name one release. The stamp is the tag the release was built from, but a
// stamp read from a binary's build info or an operator's --tag can differ from
// the tag in the leading "v" or in surrounding space, and a stamp that is
// empty never matches. Treating the spellings as different would reinstall a
// current binary, or fail the check that proves a new one is running.
func sameReleaseVersion(stamp, tag string) bool {
	stamp, tag = normalizeReleaseVersion(stamp), normalizeReleaseVersion(tag)
	return stamp != "" && stamp == tag
}

func normalizeReleaseVersion(version string) string {
	version = strings.TrimSpace(version)
	version = strings.TrimPrefix(version, "v")
	return strings.TrimPrefix(version, "V")
}

// compareVersionTags compares two version strings (e.g. "v3.23.0-fix.35.6" vs "v3.23.0-fix.35.5").
// Returns:
//
//	+1 if v1 > v2
//	-1 if v1 < v2
//	 0 if v1 == v2
func compareVersionTags(v1, v2 string) int {
	v1 = strings.TrimPrefix(strings.TrimSpace(v1), "v")
	v1 = strings.TrimPrefix(v1, "V")
	v2 = strings.TrimPrefix(strings.TrimSpace(v2), "v")
	v2 = strings.TrimPrefix(v2, "V")

	if v1 == v2 {
		return 0
	}

	parts1 := splitVersionParts(v1)
	parts2 := splitVersionParts(v2)

	n := len(parts1)
	if len(parts2) < n {
		n = len(parts2)
	}

	for i := 0; i < n; i++ {
		p1, p2 := parts1[i], parts2[i]
		num1, err1 := strconv.Atoi(p1)
		num2, err2 := strconv.Atoi(p2)

		if err1 == nil && err2 == nil {
			if num1 > num2 {
				return 1
			}
			if num1 < num2 {
				return -1
			}
		} else if err1 == nil && err2 != nil {
			return 1
		} else if err1 != nil && err2 == nil {
			return -1
		} else {
			if a, ok := rcNumber(p1); ok {
				if b, ok := rcNumber(p2); ok {
					if len(a) != len(b) {
						if len(a) > len(b) {
							return 1
						}
						return -1
					}
					if a > b {
						return 1
					}
					if a < b {
						return -1
					}
					continue
				}
			}
			if p1 > p2 {
				return 1
			}
			if p1 < p2 {
				return -1
			}
		}
	}

	if len(parts1) > len(parts2) {
		return 1
	}
	if len(parts1) < len(parts2) {
		return -1
	}
	return 0
}

// rcNumber returns the numeric part of a numbered release candidate.
func rcNumber(part string) (string, bool) {
	part = strings.ToLower(part)
	if !strings.HasPrefix(part, "rc") || len(part) == 2 {
		return "", false
	}
	n := part[2:]
	for _, c := range n {
		if c < '0' || c > '9' {
			return "", false
		}
	}
	n = strings.TrimLeft(n, "0")
	return n, true
}

// isDowngrade reports whether moving from installed to target goes back to an
// older release. It is false when the two cannot be ordered: an unknown or "dev"
// stamp, or a calendar version against a fix-line version. A release candidate
// is older than its final release.
func isDowngrade(installed, target string) bool {
	installedBase, installedPre, installedOK := releaseOrder(installed)
	targetBase, targetPre, targetOK := releaseOrder(target)
	if !installedOK || !targetOK || isCalendarVersion(installedBase) != isCalendarVersion(targetBase) {
		return false
	}
	switch compareVersionTags(targetBase, installedBase) {
	case -1:
		return true
	case 1:
		return false
	}
	if installedPre == "" || targetPre == "" {
		// equal, or a candidate moving to the final release
		return targetPre != "" && installedPre == ""
	}
	return compareVersionTags(targetPre, installedPre) < 0
}

// releaseOrder splits a version into its release part and its pre-release part.
// ok is false for a stamp that does not start with a number.
func releaseOrder(version string) (base, pre string, ok bool) {
	base = normalizeReleaseVersion(version)
	if base == "" || base[0] < '0' || base[0] > '9' {
		return "", "", false
	}
	if at := preReleaseTagRE.FindStringIndex(base); at != nil {
		base, pre = base[:at[0]], strings.Trim(base[at[0]:], "-._")
	}
	return base, pre, true
}

func isCalendarVersion(base string) bool {
	year, _ := strconv.Atoi(splitVersionParts(base)[0])
	return year >= 2000
}

func splitVersionParts(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool {
		return r == '.' || r == '-' || r == '_'
	})
}

// buildReexecArgs constructs the argv for the re-executed tool process, preserving
// user arguments while making tag and target selection explicit so the child does
// not repeat interactive prompts.
func buildReexecArgs(origArgs []string, chosen []Provider, all bool, tag string) []string {
	var base []string
	if containsArg(origArgs, "update") {
		base = append([]string{}, origArgs...)
	} else {
		base = []string{resolvedExecutablePath(), "update"}
		if len(origArgs) > 0 {
			base = append(base, origArgs...)
		}
	}

	hasTag := false
	filtered := make([]string, 0, len(base))
	selectors := map[string]bool{"--unit": true, "--state-dir": true, "--user": true, "--network": true, "--network-id": true, "--pid": true, "--include": true, "--exclude": true}
	for i := 0; i < len(base); i++ {
		arg := base[i]
		if arg == "--tag" || strings.HasPrefix(arg, "--tag=") {
			hasTag = true
		}
		if arg == "--all" || arg == "-all" {
			continue
		}
		key, _, hasValue := strings.Cut(arg, "=")
		if selectors[key] {
			if !hasValue && i+1 < len(base) {
				i++
			}
			continue
		}
		filtered = append(filtered, arg)
	}
	if !hasTag && tag != "" {
		filtered = append(filtered, "--tag", tag)
	}
	if len(chosen) == 1 {
		if chosen[0].Unit != "" {
			filtered = append(filtered, "--unit", chosen[0].Unit)
		} else {
			filtered = append(filtered, "--state-dir", chosen[0].StateDir)
		}
	} else if len(chosen) > 1 {
		labels := make([]string, 0, len(chosen))
		for _, p := range chosen {
			labels = append(labels, providerLabel(p))
		}
		filtered = append(filtered, "--include", strings.Join(labels, ","))
	}
	return filtered
}

func containsArg(args []string, target string) bool {
	for _, a := range args {
		if a == target {
			return true
		}
	}
	return false
}
