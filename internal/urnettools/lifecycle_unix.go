//go:build linux

package urnettools

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// setAutoStart enables or disables login auto-start for the provider's
// owning systemd unit. On Linux/macOS the provider runs as a systemd (or
// launchd) unit, so this is the systemctl enable/disable path.
func setAutoStart(p Provider, on bool) error {
	if p.Unit == "" {
		return fmt.Errorf("provider %s has no owning unit", providerLabel(p))
	}
	action := "disable"
	if on {
		action = "enable"
	}
	if usesSystemRequests(p.Unit) {
		return requestSystemService(action)
	}
	if isUserUnit(p.Unit) && p.User != "" {
		// When enabling a user unit, ensure the user session manager starts
		// at boot. Without loginctl enable-linger, a non-login service
		// account's user manager does not start at boot, and systemctl
		// enable reports success but the unit never runs. The linger check
		// is only relevant on the enable path — disabling does not need it.
		if on {
			if linger, err := execWithTimeout(5*time.Second, "loginctl", "show-user", p.User, "-p", "Linger", "--value"); err == nil {
				if strings.TrimSpace(string(linger)) != "yes" {
					return fmt.Errorf("linger is not enabled for %s; run sudo loginctl enable-linger %s before enabling this unit", p.User, p.User)
				}
			} else {
				fmt.Fprintf(os.Stderr, "setAutoStart: warning: cannot check linger for %s: %v\n", p.User, err)
			}
		}
		args := append(systemctlUserArgs(p.User), action, p.Unit)
		return exec.Command("systemctl", args...).Run()
	}
	return exec.Command("systemctl", action, p.Unit).Run()
}

// timerUserScope reports whether the provider's update timer is in its user's
// manager. The --system service is a system unit, but its timer stays the
// user's, so the user can change it.
func timerUserScope(p Provider) bool {
	if p.User == "" {
		return false
	}
	return isUserUnit(p.Unit) || systemServiceOwnedBy(p.Unit, p.User) ||
		(systemServiceRemoved && p.Unit == systemServiceUnit)
}

// setAutoUpdateSchedule manages the auto-update systemd timer. label is the
// platform-neutral identifier ("<unit>-update" or "urnetwork-update"); the
// concrete timer unit name is derived from the provider unit.
func setAutoUpdateSchedule(p Provider, label, interval string) error {
	if p.Unit == "" {
		return fmt.Errorf("provider %s has no owning unit", providerLabel(p))
	}
	timer := strings.TrimSuffix(p.Unit, ".service") + "-update.timer"
	// Derive scope from the PROVIDER's unit, not the timer name.
	// On a fresh box the timer doesn't exist yet, so isUserUnit(timer)
	// always returns true — even for system-scoped providers.
	userScope := timerUserScope(p)
	switch interval {
	case "off":
		// The deterministic part is the FILE removal — a disabled-but-present
		// timer file would keep firing. A failed disable (e.g. no session bus
		// on a CI runner) is logged, not propagated: the caller cares that the
		// timer is gone, and it is. The systemd manager state resolves on the
		// next daemon-reload even when disable could not reach it now.
		// Stop and disable the existing timer. If systemctl fails, do NOT
		// remove the timer file — a failed disable leaves the timer active
		// and removing the file would orphan a running timer.
		if userScope {
			args := append(systemctlUserArgs(p.User), "disable", "--now", timer)
			if err := exec.Command("systemctl", args...).Run(); err != nil {
				return fmt.Errorf("auto-update off: disable %s: %w", timer, err)
			}
		} else if err := exec.Command("systemctl", "disable", "--now", timer).Run(); err != nil {
			return fmt.Errorf("auto-update off: disable %s: %w", timer, err)
		}
		return removeTimerFile(p, timer, userScope)
	case "daily":
		return writeTimerCalendar(timer, p, "daily", userScope)
	case "weekly":
		return writeTimerCalendar(timer, p, "Sun *-*-* 00:00:00 UTC", userScope)
	case "monthly":
		return writeTimerCalendar(timer, p, "monthly", userScope)
	}
	return fmt.Errorf("invalid interval %q", interval)
}

// removeTimerFile deletes the timer unit file for a provider, mirroring the
// shell wrapper's `rm -f` on auto-update off (Provider_Install_Linux.sh).
// A missing file is not an error.
func removeTimerFile(p Provider, timer string, userScope bool) error {
	var path string
	if userScope {
		home := homeForUser(p.User)
		if home == "" {
			return fmt.Errorf("cannot resolve home for user %s", p.User)
		}
		path = filepath.Join(home, ".config/systemd/user", timer)
	} else {
		path = "/etc/systemd/system/" + timer
	}
	remove := func() error { return os.Remove(path) }
	if err := timerFileAccount(p, userScope).run(remove); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// timerFileAccount is the account whose rights are used for a timer file. A
// user timer lives in the account's home, so root must not follow a link there.
func timerFileAccount(p Provider, userScope bool) *fileAccount {
	if !userScope || !isRootImpl() {
		return nil
	}
	if a := lookupFileAccount(p.User); a != nil {
		return a
	}
	// a directory service can know a name that this program cannot look up
	return accountForDir(homeForUser(p.User), "")
}

// writeTimerCalendar rewrites a timer unit's OnCalendar line and reloads. If
// the timer file does not exist yet (fresh install — the Go tool, unlike the
// shell installer, may be the first thing to set auto-update), it is CREATED
// with the same [Unit]/[Timer]/[Install] shape the shell wrapper writes at
// install time (Provider_Install_Linux.sh:685).
func writeTimerCalendar(timer string, p Provider, calendar string, userScope bool) error {
	// Locate the timer unit file (system or user).
	var path string
	if userScope {
		home := homeForUser(p.User)
		if home == "" {
			return fmt.Errorf("cannot resolve home for user %s", p.User)
		}
		path = filepath.Join(home, ".config/systemd/user", timer)
	} else {
		path = "/etc/systemd/system/" + timer
	}
	account := timerFileAccount(p, userScope)
	var data []byte
	err := account.run(func() (err error) {
		data, err = os.ReadFile(path)
		return err
	})
	write := func(text string) error {
		return account.run(func() error { return writeTimerUnitAtomic(path, text) })
	}
	if os.IsNotExist(err) {
		// Create the timer from scratch, mirroring the installer's
		// template. Write to a temp file and rename so a crash mid-write
		// never leaves a half-written unit (the shared progress.md
		// atomicity rule applied to unit files too).
		tmpl := renderUpdateTimer(timer, calendar)
		if err := write(tmpl); err != nil {
			return fmt.Errorf("create timer %s: %w", timer, err)
		}
		return enableTimer(p, timer)
	} else if err != nil {
		return fmt.Errorf("read timer %s: %w", timer, err)
	}
	if !strings.HasPrefix(string(data), "OnCalendar=") && !strings.Contains(string(data), "\nOnCalendar=") {
		return fmt.Errorf("no OnCalendar line found in %s", path)
	}
	if err := write(retimeUpdateTimer(timer, string(data), calendar)); err != nil {
		return err
	}
	return enableTimer(p, timer)
}

// retimeUpdateTimer sets the schedule of an existing update timer. It also
// repairs the Unit= line an older release wrote, which started the provider
// instead of the update.
func retimeUpdateTimer(timer, text, calendar string) string {
	wrong := "Unit=" + strings.TrimSuffix(timer, "-update.timer") + ".service"
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "OnCalendar="):
			lines[i] = "OnCalendar=" + calendar
		case strings.TrimSpace(line) == wrong:
			lines[i] = "Unit=" + strings.TrimSuffix(timer, ".timer") + ".service"
		}
	}
	return strings.Join(lines, "\n")
}

// renderUpdateTimer is the timer the installer writes. It starts the update
// service of the same name, never the provider's own unit.
func renderUpdateTimer(timer, calendar string) string {
	return fmt.Sprintf("[Unit]\nDescription=Run URnetwork Update\n\n[Timer]\nOnCalendar=%s\nPersistent=true\nUnit=%s.service\n\n[Install]\nWantedBy=default.target\n", calendar, strings.TrimSuffix(timer, ".timer"))
}

// enableTimer runs daemon-reload + enable --now for a timer unit, choosing
// the user or system manager from the provider's unit placement.
func enableTimer(p Provider, timer string) error {
	if timerUserScope(p) {
		args := append(systemctlUserArgs(p.User), "daemon-reload")
		_ = exec.Command("systemctl", args...).Run()
		args = append(systemctlUserArgs(p.User), "enable", "--now", timer)
		return exec.Command("systemctl", args...).Run()
	}
	_ = exec.Command("systemctl", "daemon-reload").Run()
	return exec.Command("systemctl", "enable", "--now", timer).Run()
}

// systemdTimerDisableFn runs one systemctl command for the auto-update timer
// cleanup. Seam for tests so unit tests never execute a real systemctl.
var systemdTimerDisableFn = func(args ...string) error {
	return exec.Command("systemctl", args...).Run()
}

// cleanupLifecycle on Unix disables the auto-update timer. The unit disable
// in cmdUninstall handles the service, but the <unit>-update.timer would
// keep firing for a provider that is gone (heavyweight review S7). On an
// OpenRC host the cleanup is TARGET-AWARE: the service artifacts are removed
// only when the uninstall targets the service's own supervised provider (or
// no service exists at all, in which case only the periodic entry — which is
// not service-bound — is swept). Uninstalling a bare provider while the
// service is installed must leave the service untouched.
func cleanupLifecycle(p Provider) {
	if openrcActive() {
		switch {
		case p.Unit == "" && (p.Supervisor == "openrc" || providerSupervisedByOpenRCFn(p)):
			// The service's own supervised provider: full cleanup.
			openrcCleanup()
		case !openrcServiceInstalled():
			// No service exists; the periodic auto-update entry (not
			// service-bound) still must not outlive the install.
			openrcCleanupCronEntries()
		}
		// Fall through: a provider that ALSO has a systemd unit (migration
		// edge) must still get that unit's timer disabled below. The normal
		// OpenRC case has p.Unit == "" and returns immediately.
	}
	if p.Unit == "" {
		return
	}
	timer := strings.TrimSuffix(p.Unit, ".service") + "-update.timer"
	if timerUserScope(p) {
		args := append(systemctlUserArgs(p.User), "disable", "--now", timer)
		_ = systemdTimerDisableFn(args...)
		return
	}
	_ = systemdTimerDisableFn("disable", "--now", timer)
}

// renderSystemctlStatus reproduces the pre-rewrite Linux `status` behavior:
// runs `systemctl status <unit>` (user or system scope) exactly as the old
// tool did (`systemctl --user status urnetwork.service`), giving the full
// systemd view (load, ActiveState, uptime, memory, tasks, unit path).
func init() {
	renderSystemctlStatus = renderSystemctlStatusLinux
}

func renderSystemctlStatusLinux(p Provider) error {
	if p.Unit == "" {
		return fmt.Errorf("provider %s has no owning unit (bare process)", providerLabel(p))
	}
	var args []string
	if isUserUnit(p.Unit) && p.User != "" {
		args = append(systemctlUserArgs(p.User), "status", p.Unit)
	} else {
		args = []string{"status", p.Unit}
	}
	cmd := exec.Command("systemctl", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	return nil
}
