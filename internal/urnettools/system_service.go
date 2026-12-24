package urnettools

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// The --system install runs the provider from a system unit, as the operator,
// and the operator may not manage system units. The installer therefore adds,
// in its one sudo step, a root path unit for each action. Each one watches a
// file in the install directory and runs one fixed systemctl command for
// urnetwork.service. The files are the operator's, in a directory only root can
// change. Root never reads them, so writing one can do nothing else.

const (
	// systemRequestTag starts each request. The installer looks for it in this
	// binary and sets up no system service for a urnet-tools without it.
	systemRequestTag = "urnet-tools-system-request-1"

	systemServiceUnit  = "urnetwork.service"
	systemUnitMarker   = "# Installed by urnet-tools --system"
	systemReinstallCmd = "curl -fSsL https://install.fullbars.xyz | sh -s -- install --system"
)

var (
	systemUnitDir        = "/etc/systemd/system"
	systemServiceEUID    = os.Geteuid
	systemRequestTimeout = 3 * time.Minute
	systemRequestPoll    = 500 * time.Millisecond
	// set after the uninstall request removed the unit, so the cleanup that
	// follows still treats the update timer as the user's
	systemServiceRemoved bool
)

// markedSystemFile reads a unit file the installer wrote for --system.
func markedSystemFile(name string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(systemUnitDir, name))
	if err != nil {
		return "", false
	}
	first, _, _ := strings.Cut(string(data), "\n")
	marker, _, _ := strings.Cut(first, ".")
	return string(data), marker == systemUnitMarker
}

func unitValue(text, key string) string {
	for _, line := range strings.Split(text, "\n") {
		if value, ok := strings.CutPrefix(line, key+"="); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// systemServiceOwnedBy reports whether unit is the installer's system service
// running as user.
func systemServiceOwnedBy(unit, user string) bool {
	if runtime.GOOS != "linux" || unit != systemServiceUnit || user == "" {
		return false
	}
	text, ok := markedSystemFile(systemServiceUnit)
	return ok && unitValue(text, "User") == user
}

// usesSystemRequests reports whether this caller has to control unit through
// the request files. Root runs systemctl itself.
func usesSystemRequests(unit string) bool {
	return systemServiceEUID() != 0 && systemServiceOwnedBy(unit, currentUserName())
}

// grantedByUnit reports whether the installer's system service already gives
// binary the port 443 capability at every start.
func grantedByUnit(binary string) bool {
	text, ok := markedSystemFile(systemServiceUnit)
	if !ok {
		return false
	}
	program, _, _ := strings.Cut(unitValue(text, "ExecStart"), " ")
	return program == binary &&
		strings.Contains(unitValue(text, "AmbientCapabilities"), "CAP_NET_BIND_SERVICE")
}

type systemUnitState struct{ active, pid, enabled string }

func readSystemUnitState() (systemUnitState, error) {
	out, err := execWithTimeout(5*time.Second, "systemctl", "show", "-p", "ActiveState", "-p", "MainPID", "-p", "UnitFileState", systemServiceUnit)
	if err != nil {
		return systemUnitState{}, fmt.Errorf("systemctl show %s: %w", systemServiceUnit, err)
	}
	text := string(out)
	return systemUnitState{unitValue(text, "ActiveState"), unitValue(text, "MainPID"), unitValue(text, "UnitFileState")}, nil
}

// systemRequestFile returns the file the root path unit for verb watches.
func systemRequestFile(verb string) (string, error) {
	name := "urnetwork-" + verb + ".path"
	text, ok := markedSystemFile(name)
	file := unitValue(text, "PathChanged")
	if !ok || file == "" {
		return "", fmt.Errorf("this system service was installed before %s worked without sudo. Run the installer once more: %s", verb, systemReinstallCmd)
	}
	// a path unit that hit a systemd limit stays failed and never fires
	out, _ := execWithTimeout(5*time.Second, "systemctl", "is-active", name)
	if state := strings.TrimSpace(string(out)); state != "active" {
		return "", fmt.Errorf("%s is %q, so the request would be ignored. Run the installer once more: %s", name, state, systemReinstallCmd)
	}
	return file, nil
}

// requestSystemService asks the root path unit to run verb (start, stop,
// restart, enable, disable or uninstall) and waits until it has happened.
func requestSystemService(verb string) error {
	before, err := readSystemUnitState()
	if err != nil {
		return err
	}
	running := before.active == "active" || before.active == "activating" || before.active == "reloading"
	switch {
	case verb == "start" && before.active == "active",
		verb == "stop" && (before.active == "inactive" || before.active == "failed"),
		verb == "enable" && before.enabled == "enabled",
		verb == "disable" && before.enabled == "disabled":
		return nil
	case verb == "restart" && !running:
		// the restart unit only restarts a running provider
		verb = "start"
	}
	file, err := systemRequestFile(verb)
	if err != nil {
		return err
	}
	if err := os.WriteFile(file, []byte(fmt.Sprintf(systemRequestTag+" %d\n", time.Now().UnixNano())), 0o644); err != nil {
		return fmt.Errorf("write %s request: %w", verb, err)
	}

	// empty again once done, so a later change to the file runs nothing
	defer func() { _ = os.Truncate(file, 0) }()

	begin := time.Now()
	for {
		state, err := readSystemUnitState()
		done := false
		switch verb {
		case "start":
			done = state.active == "active"
		case "restart":
			done = state.active == "active" && state.pid != before.pid
		case "stop":
			done = state.active == "inactive" || state.active == "failed"
		case "enable":
			done = state.enabled == "enabled"
		case "disable":
			done = state.enabled == "disabled"
		case "uninstall":
			_, statErr := os.Stat(filepath.Join(systemUnitDir, systemServiceUnit))
			done = os.IsNotExist(statErr)
			if done {
				systemServiceRemoved = true
			}
		}
		if done && (err == nil || verb == "uninstall") {
			return nil
		}
		// "failed" can be left over from before the request, so give the
		// job time to begin
		failed := (verb == "start" || verb == "restart") && state.active == "failed" && time.Since(begin) > 10*time.Second
		if failed || time.Since(begin) >= systemRequestTimeout {
			return fmt.Errorf("%s did not %s (state %q). See: journalctl -u %s", systemServiceUnit, verb, state.active, systemServiceUnit)
		}
		time.Sleep(systemRequestPoll)
	}
}
