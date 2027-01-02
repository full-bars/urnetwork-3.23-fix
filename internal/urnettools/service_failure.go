package urnettools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Plain words for a failed provider service. Everything here comes from fields
// systemd reports and from systemctl's exit code. No log line is read, so no
// token or proxy password can reach a message, and no cause is guessed. Where
// there is no systemd answer, nothing is added to today's output.

// serviceState is what `systemctl show` reports about the provider's unit.
type serviceState struct {
	Load, Active, Sub, Result string
	ExitStatus                int // exit code, or signal number for a signal result
}

// serviceFailure is the reason and one next step.
type serviceFailure struct{ What, Next string }

// systemctl exits 4 for "access denied", and also for a few refused jobs such
// as a start during shutdown.
const systemctlExitRefused = 4

func parseServiceState(show string) serviceState {
	var st serviceState
	for _, line := range strings.Split(show, "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "LoadState":
			st.Load = value
		case "ActiveState":
			st.Active = value
		case "SubState":
			st.Sub = value
		case "Result":
			st.Result = value
		case "ExecMainStatus":
			st.ExitStatus, _ = strconv.Atoi(value)
		}
	}
	return st
}

// explainServiceState says why the service is failing, or ok=false when systemd
// does not report a failure. binary is the provider file, binaryMissing whether
// it is known not to exist, and journal the command that shows the unit's log.
func explainServiceState(st serviceState, unit, binary string, binaryMissing bool, reset, journal string) (f serviceFailure, ok bool) {
	readLog := "read the log with `" + journal + "`"
	load := st.Load
	if st.Active == "active" {
		load = "" // still running as it was loaded
	}
	switch load {
	case "not-found":
		return serviceFailure{"The provider service is not installed (systemd cannot find " + unit + ").", "run the installer again."}, true
	case "masked":
		return serviceFailure{"The provider service is masked, so systemd will not run it.", "unmask it with `systemctl unmask " + unit + "` (add --user for a user service)."}, true
	}
	restarting := st.Sub == "auto-restart"
	if st.Active != "failed" && !restarting {
		return serviceFailure{}, false
	}
	// a clean exit that systemd restarts is not a failure
	if st.Result == "" || st.Result == "success" {
		return serviceFailure{}, false
	}

	f.Next = readLog + "."
	switch st.Result {
	case "start-limit-hit":
		f.What = "The provider failed too many times in a row, so systemd stopped starting it (start-limit-hit)."
		f.Next = "clear the limit with `" + reset + "`, then run `urnet-tools start`."
	case "oom-kill":
		// also reported for a MemoryMax limit, with free memory on the host
		f.What = "The provider ran out of memory and was stopped (oom-kill)."
		f.Next = "check free memory with `free -h`, and any MemoryMax limit on the service."
	case "signal", "core-dump":
		f.What = signalWords(st.ExitStatus)
	case "timeout":
		f.What = "The provider took too long to start or stop (timeout)."
	case "watchdog":
		f.What = "The provider stopped answering the systemd watchdog, so systemd stopped it (watchdog)."
	case "protocol":
		f.What = "The provider did not report to systemd the way the service expects (protocol)."
	case "resources":
		f.What = "systemd could not set up what the service needs to run (resources)."
	case "exit-code":
		switch st.ExitStatus {
		case 203:
			if binaryMissing {
				f.What = "The provider file is missing: " + binary + " (203/EXEC)."
			} else {
				f.What = "The provider file can't run on this machine (203/EXEC)."
			}
			f.Next = "run the installer again to download a fresh copy."
		case 200:
			f.What = "The service could not open its working folder (200/CHDIR)."
		case 216:
			f.What = "The service could not use the group it should run as (216/GROUP)."
		case 217:
			f.What = "The service could not use the account it should run as (217/USER)."
		case 218:
			f.What = "This machine refused the permissions the service asks for (218/CAPABILITIES)."
		case 226:
			f.What = "This machine could not set up the sandbox the service asks for (226/NAMESPACE)."
		case 0:
			f.What = "A step of the service failed (systemd result exit-code)."
		default:
			f.What = fmt.Sprintf("The provider stopped with exit code %d.", st.ExitStatus)
		}
	default:
		f.What = fmt.Sprintf("The provider service failed (systemd result %s, status %d).", sanitizeTerminalText(st.Result, 40), st.ExitStatus)
	}
	if restarting {
		f.What += " systemd is trying again."
	}
	return f, true
}

// signalWords names the signals an operator is likely to see. SIGKILL is not
// called out of memory: systemd reports that as oom-kill.
func signalWords(sig int) string {
	switch sig {
	case 4:
		return "The provider crashed (signal 4, SIGILL)."
	case 6:
		return "The provider crashed (signal 6, SIGABRT)."
	case 7:
		return "The provider crashed (signal 7, SIGBUS)."
	case 8:
		return "The provider crashed (signal 8, SIGFPE)."
	case 11:
		return "The provider crashed (signal 11, SIGSEGV)."
	case 9:
		return "The provider was killed (signal 9, SIGKILL). systemd did not report who sent it."
	}
	return fmt.Sprintf("The provider was stopped by signal %d.", sig)
}

var errNoUnitAccount = errors.New("the account of this user unit is not known")

// serviceShowFn reads the unit's state. Var seam for tests.
var serviceShowFn = func(p Provider) ([]byte, error) {
	args := []string{"show", "-p", "LoadState", "-p", "ActiveState", "-p", "SubState", "-p", "Result", "-p", "ExecMainStatus", p.Unit}
	if isUserUnit(p.Unit) {
		if p.User == "" {
			return nil, errNoUnitAccount
		}
		args = append(systemctlUserArgs(p.User), args...)
	}
	return execWithTimeout(5*time.Second, "systemctl", args...)
}

// serviceFailureOf asks systemd about the provider's unit. It answers ok=false
// off Linux, without a systemd unit, and when systemd cannot be asked.
func serviceFailureOf(p Provider) (serviceFailure, bool) {
	if runtime.GOOS != "linux" || p.Unit == "" || p.Supervisor == "openrc" || strings.HasPrefix(p.Unit, "docker:") {
		return serviceFailure{}, false
	}
	out, err := serviceShowFn(p)
	if err != nil {
		return serviceFailure{}, false
	}
	missing := false
	if p.Binary != "" {
		_, serr := os.Stat(p.Binary)
		missing = errors.Is(serr, fs.ErrNotExist)
	}
	reset, journal := serviceCommands(p)
	return explainServiceState(parseServiceState(string(out)), sanitizeTerminalText(p.Unit, 120), sanitizeTerminalText(p.Binary, 200), missing, reset, journal)
}

// serviceCommands are the commands an operator types to clear the start limit
// and to read the log, in the scope of the unit.
func serviceCommands(p Provider) (reset, journal string) {
	unit := sanitizeTerminalText(p.Unit, 120)
	if !isUserUnit(p.Unit) || p.User == "" {
		return "sudo systemctl reset-failed " + unit, "journalctl -u " + unit + " -n 50"
	}
	if p.User == currentUserName() {
		return "systemctl --user reset-failed " + unit, "journalctl --user -u " + unit + " -n 50"
	}
	machine := sanitizeTerminalText(p.User, 64) + "@"
	return "sudo systemctl --user -M " + machine + " reset-failed " + unit,
		"sudo journalctl -M " + machine + " --user-unit " + unit + " -n 50"
}

func (f serviceFailure) print() {
	fmt.Printf("why: %s\nnext: %s\n", f.What, f.Next)
}

// printServiceFailure adds the reason under a command's own output when the
// service is failing. It changes no exit status.
func printServiceFailure(p Provider) {
	if f, ok := serviceFailureOf(p); ok {
		f.print()
	}
}

// printFailureAfterUpdate is printServiceFailure under a failed update. The
// update may have failed for another reason (a download, a checksum), so the
// service's reason gets its own heading.
func printFailureAfterUpdate(p Provider) {
	if f, ok := serviceFailureOf(p); ok {
		fmt.Println("the provider service is also failing:")
		f.print()
	}
}

// printControlFailure is printServiceFailure after start or restart, which may
// also have been refused before the service was touched.
func printControlFailure(p Provider, err error) {
	var exit *exec.ExitError
	if runtime.GOOS == "linux" && errors.As(err, &exit) && exit.ExitCode() == systemctlExitRefused {
		serviceFailure{"systemctl refused the request (exit code 4).", "if the systemctl message above says access is denied, run the same command with sudo."}.print()
		return
	}
	printServiceFailure(p)
}

// serviceFailureSource is a top source that can also ask the service manager.
type serviceFailureSource interface {
	ServiceFailure(p Provider) (serviceFailure, bool)
}

func (socketTopSource) ServiceFailure(p Provider) (serviceFailure, bool) {
	return serviceFailureOf(p)
}

// fetchTopSnapshot is one fetch of urtop. A provider that does not answer is
// also asked about at systemd, here on the fetch goroutine, never on the UI one.
func fetchTopSnapshot(src topSource, p Provider) (res topResult) {
	res.snap, res.err = src.Fetch(p)
	if s, ok := src.(serviceFailureSource); ok && res.err != nil {
		if f, ok := s.ServiceFailure(p); ok {
			res.failure = &f
		}
	}
	return res
}

// applyServiceFailure puts the reason in the Events panel, once per outage.
func (m *topModel) applyServiceFailure(gen int, f *serviceFailure) {
	if gen != m.gen || f == nil || *f == m.shownFailure {
		return
	}
	m.shownFailure = *f
	now := m.now()
	// the panel reads newest first, so the reason sits above its next step
	m.addEvent(now, "next: "+f.Next, topBad)
	m.addEvent(now, f.What, topBad)
}
