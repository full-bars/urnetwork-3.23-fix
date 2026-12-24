package urnettools

import (
	"os"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/term"
)

// containerExecByName runs a command inside a container by name/id.
func containerExecByName(name string, args ...string) error {
	full := append([]string{"exec", name}, args...)
	cmd := exec.Command(dockerCLI(), full...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// containerDoctorExecByName runs the proxy doctor inside a container. The doctor
// asks the platform only when its output is a terminal, so the caller's
// terminal is passed on.
func containerDoctorExecByName(name string, args ...string) error {
	full := append(dockerProxyDoctorExecFlags(args, term.IsTerminal(int(os.Stdin.Fd())), term.IsTerminal(int(os.Stdout.Fd()))), name)
	cmd := exec.Command(dockerCLI(), append(full, args...)...)
	if len(full) > 2 {
		cmd.Stdin = os.Stdin
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// dockerProxyDoctorExecFlags keeps stdin open with the terminal so that Ctrl-C
// reaches the doctor. A terminal would also turn line ends into CRLF and mix
// stderr in, so --json never gets one.
func dockerProxyDoctorExecFlags(args []string, stdinTerminal, stdoutTerminal bool) []string {
	for _, a := range args {
		if a == "-j" || a == "--json" || a == "--json=true" {
			stdoutTerminal = false
		}
	}
	switch {
	case stdinTerminal && stdoutTerminal:
		return []string{"exec", "-it"}
	case stdoutTerminal:
		return []string{"exec", "-t"}
	default:
		return []string{"exec"}
	}
}

// containerInteractiveExecByName runs an interactive command inside a container
// with stdin attached (e.g. for auth paste or session passphrase prompt).
func containerInteractiveExecByName(name string, args ...string) error {
	flags := []string{"exec", "-i"}
	if term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) {
		flags = []string{"exec", "-it"}
	}
	full := append(flags, name)
	full = append(full, args...)
	cmd := exec.Command(dockerCLI(), full...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// containerStartByName starts a container by name/id.
func containerStartByName(name string) error {
	cmd := exec.Command(dockerCLI(), "start", name)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// containerStopByName stops a container by name/id.
func containerStopByName(name string) error {
	cmd := exec.Command(dockerCLI(), "stop", name)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// containerRestartByName restarts a container by name/id.
func containerRestartByName(name string) error {
	cmd := exec.Command(dockerCLI(), "restart", name)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// containerLogsFollow tails a container's docker logs: the last n lines, then
// follow (docker logs --tail N -f).
func containerLogsFollow(name string, n int) error {
	cmd := exec.Command(dockerCLI(), "logs", "--tail", strconv.Itoa(n), "-f", name)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// containerFollowFile tails a file inside a container via docker exec: the
// last n lines, then follow. Used for the RAMLOG (/dev/shm) when the
// container runs with URNETWORK_RAMLOGS. Following by name avoids stalls after
// a trim, though tail may replay the retained content after a replacement.
func containerFollowFile(name, path string, n int) error {
	cmd := exec.Command(dockerCLI(), "exec", name, "tail", "-n", strconv.Itoa(n), "-F", path)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// containerFileNonEmpty reports whether a file exists and has content inside
// a container, via `docker exec <name> test -s <path>`. Cheap existence
// check: avoids cat-ing a multi-MB RAMLOG purely to test emptiness before
// streaming it.
func containerFileNonEmpty(name, path string) bool {
	cmd := exec.Command(dockerCLI(), "exec", name, "test", "-s", path)
	return cmd.Run() == nil
}

// containerIDByName resolves a container name to its ID via docker ps (used
// where the API needs the ID; most commands accept the name directly).
func containerIDByName(name string) string {
	cmd := exec.Command(dockerCLI(), "ps", "-aqf", "name="+name)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	// -aqf can match several containers (name prefix); take the first ID.
	for _, line := range strings.Split(string(out), "\n") {
		if id := strings.TrimSpace(line); id != "" {
			return id
		}
	}
	return ""
}
