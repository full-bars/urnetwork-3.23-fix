package urnettools

import (
	"errors"
	"fmt"
	"github.com/urnetwork/connect"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// isHotSwapSupportedVersion checks whether the given provider version string indicates
// support for in-process zero-downtime HotSwap (introduced in v3.23.0-fix.31.0).
//
// The check is anchored to the "3.23.0-fix." base version, not just the
// presence of "fix." anywhere in the string: an unanchored substring match
// would also accept a pre-fork or differently-based version like
// "v3.22.0-fix.31.0" that happens to contain "fix.31", and triggerHotSwap
// sends SIGUSR2 unconditionally once this returns true — a provider that
// predates the HotSwap feature has no handler for that signal and would
// terminate under its default action instead of gracefully handing off.
func isHotSwapSupportedVersion(ver string) bool {
	if ver == "" {
		return false
	}
	// The only non-numeric override this recognizes: local/CI dev builds
	// report exactly "dev" (see RequireVersion()'s fallback), which always
	// supports the current in-tree HotSwap implementation.
	if ver == "dev" {
		return true
	}
	ver = strings.TrimPrefix(ver, "v")
	const base = "3.23.0-fix."
	if !strings.HasPrefix(ver, base) {
		return false
	}
	sub := ver[len(base):]
	dotIdx := strings.IndexAny(sub, ".-")
	if dotIdx != -1 {
		sub = sub[:dotIdx]
	}
	fixNum, err := strconv.Atoi(sub)
	if err != nil {
		return false
	}
	return fixNum >= 31
}

// supportsHotSwap determines whether the target running provider is capable of
// zero-downtime HotSwap handoff. Both the reported version AND (when the
// provider is systemd-managed) the owning unit's Type= must check out —
// see hotSwapVersionOK and hotSwapUnitOK for why each is necessary on its
// own.
func supportsHotSwap(p Provider) bool {
	return hotSwapPreflight(p) == nil
}

// ErrHotSwapNotSupported is returned when the running provider process does not support zero-downtime hotswap.
var ErrHotSwapNotSupported = errors.New("zero-downtime hotswap unavailable: the running provider is below v3.23.0-fix.31.0 and does not support hotswap. Upgrade to v31.0+ to enable zero-downtime updates")

// ErrHotSwapUnitNotNotify is returned when the provider's version supports
// HotSwap but its owning systemd unit is not Type=notify, so
// provider/hotswap.go would abort the in-process handoff internally rather
// than actually hand off (see hotSwapUnitOK for the mechanism). Naming a
// version here would be actively misleading: upgrading the binary does not
// change the unit by itself. Older versions of Provider_Install_Linux.sh wrote
// Type=simple (#546); the current installer writes Type=notify directly. The
// text below names the script so an operator knows which tool produced the
// unit, and says "older versions" so it stays true. updateProvider migrates
// the unit to Type=notify once the installed binary sends READY=1 at startup,
// so an operator sees this on legacy units during the update that performs
// the migration, or when the migration could not run.
var ErrHotSwapUnitNotNotify = errors.New("zero-downtime hotswap unavailable: the provider's systemd unit is Type=simple (written by older Provider_Install_Linux.sh versions); `urnet-tools update` migrates it to Type=notify, after which updates can hot swap. This update uses a service restart")

// hotSwapPreflight reports WHY the handoff cannot run, or nil when it can.
// It is the single source of that decision: triggerHotSwap calls it before
// signalling, and updateProvider calls it to decide whether to try at all,
// so the operator-facing decline text is identical on both paths and no
// caller can gate on a bool and lose the reason.
func hotSwapPreflight(p Provider) error {
	// launchd is checked first for the same reason as OpenRC: it is an
	// upgrade-proof blocker, so a launchd-supervised provider always records
	// reason="launchd" rather than a version or unit-type reason an operator
	// action could not fix.
	if err := platformHotSwapDecline(p); err != nil {
		return err
	}
	// OpenRC supervision is checked FIRST: it is the dominant, upgrade-proof
	// blocker (no sd_notify handoff), so a supervised provider always records
	// reason="openrc" rather than a version or unit-type reason that an
	// operator action could not fix. It also short-circuits before the
	// running-image version read.
	if err := openrcHotSwapDecline(p); err != nil {
		return err
	}
	if !hotSwapVersionOK(p) {
		return ErrHotSwapNotSupported
	}
	if err := hotSwapUnitOK(p); err != nil {
		return err
	}
	// Last: a resource gate, not a capability gate. Only meaningful for a
	// running provider we can measure.
	if p.PID > 0 {
		if avail, rss, ok := hotSwapMemoryFunc(p.PID); ok {
			if err := hotSwapMemoryOK(avail, rss); err != nil {
				return err
			}
		}
	}
	return nil
}

// ErrHotSwapLowMemory is returned when the box does not have room to run the
// old and the new provider at the same time. A hotswap starts the candidate
// while the parent is still draining (up to HotSwapDrainTimeout), so both are
// resident together; on a box near its limit that doubles usage and gets one of
// them OOM-killed. Declining makes the update use a plain service restart, one
// process at a time.
var ErrHotSwapLowMemory = errors.New("zero-downtime hotswap skipped: not enough free memory to run the old and new provider side by side")

// hotSwapMemoryHeadroom is how much free memory a hotswap needs, as a multiple
// of the running provider's RSS (the candidate reaches roughly the parent's
// steady-state size).
const hotSwapMemoryHeadroom = 1.1

// hotSwapMemoryOK returns nil when availBytes can hold a second provider of
// about rssBytes, or ErrHotSwapLowMemory (wrapped with the numbers) when not.
// An unknown reading (rss <= 0 or avail < 0) never blocks: we would rather keep
// zero-downtime than decline on a guess.
func hotSwapMemoryOK(availBytes, rssBytes int64) error {
	if rssBytes <= 0 || availBytes < 0 {
		return nil
	}
	need := int64(float64(rssBytes) * hotSwapMemoryHeadroom)
	if availBytes >= need {
		return nil
	}
	return fmt.Errorf("%w (%d MiB available, provider uses %d MiB, need about %d MiB). This update uses a service restart",
		ErrHotSwapLowMemory, availBytes>>20, rssBytes>>20, need>>20)
}

// hotSwapMemoryFunc reads (MemAvailable, the provider's RSS) in bytes.
// ok is false when either cannot be read. Overridable so tests need no /proc.
var hotSwapMemoryFunc = readHotSwapMemory

func readHotSwapMemory(pid int) (availBytes, rssBytes int64, ok bool) {
	meminfo, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, false
	}
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, 0, false
	}
	// The candidate runs in the PROVIDER's cgroup (not this tool's), so bound the
	// host figure by that cgroup's own headroom.
	headroom, hok := connect.CgroupMemoryHeadroomBytesForPID(pid)
	return composeHotSwapMemory(string(meminfo), string(status), headroom, hok)
}

// composeHotSwapMemory turns /proc/meminfo and /proc/<pid>/status text plus the
// provider's cgroup headroom into (available, RSS). Available is the smaller of
// host MemAvailable and the cgroup headroom (when one exists): fleet units run
// under MemoryMax/MemoryHigh, so host memory can be plentiful while the cgroup
// the two providers would share has no room. ok is false when either /proc field
// is missing.
func composeHotSwapMemory(meminfo, status string, cgroupHeadroom int64, hasCgroupHeadroom bool) (availBytes, rssBytes int64, ok bool) {
	availKiB, ok1 := parseKiBField(meminfo, "MemAvailable")
	rssKiB, ok2 := parseKiBField(status, "VmRSS")
	if !ok1 || !ok2 {
		return 0, 0, false
	}
	availBytes = availKiB << 10
	if hasCgroupHeadroom && cgroupHeadroom < availBytes {
		availBytes = cgroupHeadroom
	}
	return availBytes, rssKiB << 10, true
}

// parseKiBField finds "<key>: <n> kB" in /proc/meminfo or /proc/<pid>/status
// text and returns n. The key must match the whole field name.
func parseKiBField(text, key string) (int64, bool) {
	for _, line := range strings.Split(text, "\n") {
		name, rest, found := strings.Cut(line, ":")
		if !found || name != key {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0, false
		}
		n, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// hotSwapVersionOK reports whether the provider's running image or reported
// version is new enough to speak the HotSwap handoff protocol at all.
func hotSwapVersionOK(p Provider) bool {
	if p.PID > 0 {
		// runningImageHandle, not runningImagePath: update swaps the binary
		// on disk BEFORE this preflight runs, so by now the readlink target
		// names a deleted file and every read through it fails. That left
		// this returning false on every release build — HotSwap declined
		// with a version reason no matter how new the running provider was,
		// and the Type= check below was never even reached.
		if exe, err := runningImageHandle(p.PID); err == nil {
			// providerVersion, not the buildinfo-only variant: -trimpath
			// release builds carry no main.Version in buildinfo, so the
			// buildinfo-only read fell through to the module pseudo-version
			// (v0.0.0-<ts>-<rev>). That is non-empty, so this branch took it
			// and handed isHotSwapSupportedVersion a string that can never
			// parse as a release, leaving supportsHotSwap permanently false
			// on every release binary.
			if ver := providerVersionReadOnly(exe); ver != "" {
				return isHotSwapSupportedVersion(ver)
			}
		}
	}
	if p.Version != "" {
		return isHotSwapSupportedVersion(p.Version)
	}
	return false
}

// unitTypeFunc resolves a provider's owning systemd unit Type= value.
// Overridable so tests can exercise hotSwapUnitOK without a real systemd.
var unitTypeFunc = queryUnitType

// queryUnitType runs `systemctl show -p Type --value <unit>`, scoped
// EXACTLY like restartProvider/unitCommandArgs: a user-owned unit is
// queried in the owning user's own --user session (never the system
// manager, and never cross-user without -M). Getting this scope wrong is
// what causes the polkit/root prompts restartProvider's own comments call
// out — reuse that determination (isUserUnit + systemctlUserArgs) rather
// than re-deriving it.
func queryUnitType(p Provider) (string, error) {
	if p.Unit == "" {
		return "", fmt.Errorf("provider %s has no owning systemd unit", providerLabel(p))
	}
	var args []string
	if isUserUnit(p.Unit) && p.User != "" {
		args = append([]string{"systemctl"}, systemctlUserArgs(p.User)...)
		args = append(args, "show", "-p", "Type", "--value", p.Unit)
	} else {
		args = []string{"systemctl", "show", "-p", "Type", "--value", p.Unit}
	}
	out, err := exec.Command(args[0], args[1:]...).Output()
	if err != nil {
		return "", fmt.Errorf("systemctl show -p Type %s: %w", p.Unit, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// hotSwapUnitOK reports nil when the provider's systemd unit (if any) allows
// the HotSwap handoff to actually complete, and otherwise the reason it does
// not: ErrHotSwapUnitNotNotify for a unit whose Type= was read and is not
// notify, or a wrapped query error when the type could not be read at all. provider/hotswap.go's Unix
// branch aborts the handoff whenever INVOCATION_ID is set (i.e. systemd
// started the process) and NOTIFY_SOCKET is empty — that only happens for
// a unit that isn't Type=notify, since NotifyAccess=all + Type=notify is
// what puts NOTIFY_SOCKET in the environment. A node runs Type=simple until
// an update migrates its unit (Provider_Install_Linux.sh writes
// Type=simple, see #546), so without this check
// supportsHotSwap said "yes" purely from the version string,
// triggerHotSwap fired, provider/hotswap.go silently aborted the internal
// handoff, and update.go's "hotSwapTriggered = true" skipped the
// restartForUpdate fallback entirely — turning every update into a
// permanent no-op on pre-existing nodes.
//
// A provider not managed by systemd at all (no p.Unit — e.g. the Docker
// PID-1 in-place execve path) never reaches that INVOCATION_ID check in the
// first place (see provider/hotswap.go's Docker branch, which runs before
// it), so it keeps working here unconditionally.
//
// When the unit type genuinely cannot be determined (systemctl missing,
// permission error, unit vanished mid-check) this deliberately returns
// false rather than true: a false "no" only costs zero-downtime and falls
// through to update.go's normal restartForUpdate fallback, which always
// works; a false "yes" fires triggerHotSwap into a handoff that silently
// aborts and, per the paragraph above, bricks the update entirely. Between
// those two failure modes, losing zero-downtime is always the safe one.
// processNotifySocketFunc is overridable so tests need no live process.
var processNotifySocketFunc = processNotifySocket

// ErrHotSwapNeedsRestart is returned when the unit is Type=notify but the
// running provider was started before that, so it has no notify socket to
// hand the main PID over with.
var ErrHotSwapNeedsRestart = errors.New("zero-downtime hotswap unavailable: the running provider was started before its systemd unit became Type=notify, so it has no notify socket; this update uses a service restart, and updates after it can hot swap")

// ErrHotSwapOpenRC is returned when the running provider is supervised by
// OpenRC's supervise-daemon. There is no sd_notify MainPID handoff, so an
// in-process baton handoff would orphan the successor while supervise-daemon
// respawns a second provider; the update uses a stop/start service restart
// instead. This is the documented OpenRC trade (issue #786).
var ErrHotSwapOpenRC = errors.New("zero-downtime hotswap unavailable: the provider is supervised by OpenRC's supervise-daemon, which has no sd_notify MainPID handoff; this update uses a stop/start service restart")

// ErrHotSwapLaunchd is returned on macOS, where the installer's launchd plist
// sets KeepAlive without AbandonProcessGroup. When the retiring parent exits,
// launchd kills the whole process group — the successor included — and starts
// a fresh provider, after the update already reported success. Declining keeps
// the update on a plain service restart, which is what launchd does anyway.
var ErrHotSwapLaunchd = errors.New("zero-downtime hotswap unavailable: the provider runs under launchd, which restarts the service when the parent exits; restart the provider manually after updating")

// ErrHotSwapFreeBSD is returned on FreeBSD, where the rc script runs the
// provider under daemon(8). A handoff leaves the successor outside daemon(8),
// so the pidfile names the old process and the log redirection is lost.
var ErrHotSwapFreeBSD = errors.New("zero-downtime hotswap unavailable: the provider runs under daemon(8), which does not track the successor; this update uses a service restart")

func hotSwapUnitOK(p Provider) error {
	if p.Unit == "" {
		// A provider with no systemd unit that IS supervised by OpenRC must
		// not hand off in-process (see openrcHotSwapDecline). Any other
		// unitless provider (e.g. the Docker PID-1 in-place execve path)
		// keeps working here unconditionally.
		if err := openrcHotSwapDecline(p); err != nil {
			return err
		}
		return nil
	}
	typ, err := unitTypeFunc(p)
	if err != nil {
		// Do NOT collapse this into ErrHotSwapUnitNotNotify. That error
		// reports a unit read as Type=simple, which is a false diagnosis
		// when the unit's Type= was never actually read: systemctl missing, the user bus unreachable,
		// or a polkit denial all land here. Report what failed instead.
		return fmt.Errorf("query systemd unit type for %s: %w", p.Unit, err)
	}
	if typ != "notify" {
		return ErrHotSwapUnitNotNotify
	}
	// The unit being Type=notify says what systemd will do at the NEXT start.
	// The process already running may predate that (the unit was migrated by
	// an update or by hand and the provider was never restarted): it then has
	// no NOTIFY_SOCKET, the handoff aborts after SIGUSR2, and the update waits
	// out its verification window before rolling back. Decline up front
	// instead, with the one action that fixes it.
	if p.PID > 0 {
		if has, known := processNotifySocketFunc(p.PID); known && !has {
			return ErrHotSwapNeedsRestart
		}
	}
	return nil
}

var platformHotSwapDeclineFunc = platformHotSwapDecline

// cmdHotswap implements `urnet-tools hotswap [target]`: it triggers an in-process
// zero-downtime binary handover on a running provider without cycling the unit.
func cmdHotswap(args []string, force, dryRun bool) error {
	t, rest, err := parseTargetFlagsLenient(args)
	if err != nil {
		return err
	}
	providers := lifecycleCandidates(t)
	p, err := selectTarget(providers, t)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return fmt.Errorf("hotswap takes no arguments (got %v)", rest)
	}
	return executeHotSwap(p, force, dryRun)
}

func executeHotSwap(p Provider, force, dryRun bool) error {
	if !p.Running || p.PID <= 0 {
		return fmt.Errorf("provider %s is not running (cannot hot-swap)", providerLabel(p))
	}
	// Decline unsupported platforms before prompting or writing a restart
	// reason marker so a declined `urnet-tools hotswap` does not label the
	// next ordinary start as a hotswap.
	if err := platformHotSwapDeclineFunc(p); err != nil {
		return err
	}
	// A direct `urnet-tools hotswap` must decline on OpenRC for the same reason
	// the update path does: supervise-daemon has no sd_notify MainPID handoff,
	// so the in-process successor cannot take over the service. Without this
	// gate the trigger fires anyway and can leave an orphaned successor process
	// beside the supervised one. The update path already checks in
	// hotSwapPreflight and hotSwapUnitOK; the direct command bypassed both.
	if err := openrcHotSwapDecline(p); err != nil {
		return err
	}
	ok, err := confirmGate("zero-downtime hot-swap "+providerLabel(p), p, force, dryRun)
	if err != nil {
		return err
	}
	if !ok {
		return nil // dry-run or declined
	}
	// Leave the reason for the provider's next start (best effort).
	recordRestartReason(p, restartReasonHotswap)
	if err := triggerHotSwap(p); err != nil {
		return fmt.Errorf("hotswap %s: %w", providerLabel(p), err)
	}
	fmt.Printf("triggered zero-downtime HotSwap on %s (PID %d)\n", providerLabel(p), p.PID)
	return nil
}

// triggerHotSwapViaSocket sends {cmd: "hotswap"} over the provider's control
// socket. This is the cross-platform trigger that works on every OS: Unix,
// Windows, and anything else with the control socket bound. Used as the
// primary trigger on Windows and as a fallback on Unix when SIGUSR2 is not
// available or fails.
func triggerHotSwapViaSocket(p Provider) error {
	sockPath := controlSocketPathFromStateDir(p)
	resp, err := sendSocketRequest(sockPath, controlRequest{Cmd: "hotswap"})
	if err != nil {
		if isSocketUnavailable(err) {
			return errors.New("provider is not running or control socket is not reachable")
		}
		return fmt.Errorf("control socket hotswap: %w", err)
	}
	if !resp.OK {
		return fmt.Errorf("hotswap rejected: %s", resp.Error)
	}
	return nil
}

// controlSocketPathFromStateDir returns the control socket path derived
// from a provider's StateDir, falling back to the default home-based path.
func controlSocketPathFromStateDir(p Provider) string {
	if p.StateDir != "" {
		return filepath.Join(p.StateDir, "provider.sock")
	}
	sockPath, err := controlSocketPath()
	if err != nil {
		return ""
	}
	return sockPath
}
