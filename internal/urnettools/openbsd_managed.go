package urnettools

import (
	"bytes"
	"errors"
	"os/exec"
	"strconv"
	"strings"
)

// openbsdLookupResult turns pgrep's "no process matched" (exit status 1 and no
// output) into an empty answer. Every other failure stays an error.
func openbsdLookupResult(out []byte, err error) ([]byte, error) {
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && len(bytes.TrimSpace(out)) == 0 {
		return nil, nil
	}
	return out, err
}

// openbsdManagedPID identifies a service only when rc.d's saved matching
// expression selects exactly one process. It returns zero when no process
// matches, which is what a crashed service leaves behind its runfile, and -1
// for ambiguous or malformed data or a failed lookup.
func openbsdManagedPID(runfile string, lookup func(string, string) ([]byte, error)) int {
	values := make(map[string]string)
	for _, line := range strings.Split(runfile, "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok || (key != "pexp" && key != "daemon_rtable") {
			continue
		}
		if _, exists := values[key]; exists {
			return -1
		}
		values[key] = value
	}
	pattern, table := values["pexp"], values["daemon_rtable"]
	if pattern == "" || strings.ContainsAny(pattern, "\r\n") || table == "" {
		return -1
	}
	if _, err := strconv.ParseUint(table, 10, 31); err != nil {
		return -1
	}
	out, err := lookup(table, pattern)
	if err != nil {
		return -1
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return 0
	}
	if len(fields) != 1 {
		return -1
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return -1
	}
	return pid
}
