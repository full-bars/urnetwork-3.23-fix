//go:build unix

package urnettools

import (
	"errors"
	"os/exec"
	"testing"
)

const openbsdTestRunfile = "daemon_rtable=0\npexp=/usr/local/bin/urnetwork provide\n"

// pgrep exits 1 without output when nothing matches. That is a stopped or
// crashed service, which start must accept. Anything else stays unknown.
func TestOpenBSDManagedPIDTellsNoMatchFromAFailedLookup(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		want         int
	}{
		{"no match", "exit 1", 0},
		{"one match", "echo 123", 123},
		{"two matches", "echo 123; echo 456", -1},
		{"exit 1 with output", "echo 123; exit 1", -1},
		{"usage error", "exit 2", -1},
		{"internal error", "exit 3", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := openbsdManagedPID(openbsdTestRunfile, func(string, string) ([]byte, error) {
				return openbsdLookupResult(exec.Command("/bin/sh", "-c", tc.script).Output())
			})
			if got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
	t.Run("lookup did not run", func(t *testing.T) {
		got := openbsdManagedPID(openbsdTestRunfile, func(string, string) ([]byte, error) {
			return openbsdLookupResult(nil, errors.New("not found"))
		})
		if got != -1 {
			t.Fatalf("got %d, want -1", got)
		}
	})
}
