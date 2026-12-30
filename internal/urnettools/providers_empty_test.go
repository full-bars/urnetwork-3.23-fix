package urnettools

import (
	"io"
	"os"
	"strings"
	"testing"
)

// Root already sees the whole machine, so the empty result must not send root
// to run the command again as root.
func TestProvidersEmptyMessageFitsTheCaller(t *testing.T) {
	origRunning, origStopped, origPrivileged := discoverProcessesFn, discoverStoppedFn, isPrivileged
	t.Cleanup(func() {
		discoverProcessesFn, discoverStoppedFn, isPrivileged = origRunning, origStopped, origPrivileged
	})
	discoverProcessesFn = func() []Provider { return nil }
	discoverStoppedFn = func([]Provider) []Provider { return nil }
	t.Setenv("PATH", t.TempDir()) // no docker

	for _, tc := range []struct {
		name       string
		privileged bool
		args       []string
		machine    bool
	}{
		{"root", true, nil, true},
		{"root all", true, []string{"--all"}, true},
		{"user all", false, []string{"--all"}, true},
		{"user", false, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isPrivileged = func() bool { return tc.privileged }
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout := os.Stdout
			os.Stdout = w
			err = cmdProviders(tc.args)
			os.Stdout = stdout
			w.Close()
			out, _ := io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(out), "on this box"); got != tc.machine {
				t.Fatalf("machine-wide message = %v, want %v: %s", got, tc.machine, out)
			}
			if got := strings.Contains(string(out), "as root"); got == tc.machine {
				t.Fatalf("as-root hint = %v, want %v: %s", got, !tc.machine, out)
			}
		})
	}
}
