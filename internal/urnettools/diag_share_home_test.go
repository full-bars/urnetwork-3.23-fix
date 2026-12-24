//go:build unix

package urnettools

import (
	"strings"
	"testing"
)

// A share made by one account for a provider of another replaces the
// provider account's home, which carries the account name.
func TestDiagShareReplacesProviderAccountHome(t *testing.T) {
	prev := diagHomeForUser
	diagHomeForUser = func(user string) string {
		if user == "synthetic-alice" {
			return "/home/synthetic-alice"
		}
		return ""
	}
	t.Cleanup(func() { diagHomeForUser = prev })

	p := Provider{User: "synthetic-alice", StateDir: diagRealTempDir(t)}
	bundle, fallback, err := newStuckDiagBundle(p, "20261224T000000Z")
	if err != nil || fallback != nil {
		t.Fatalf("bundle: %v, fallback %v", err, fallback)
	}
	defer bundle.Close()
	if err := diagWriteNew(bundle.dir, "summary.txt", "Provider binary: /home/synthetic-alice/bin/urnetwork\n"); err != nil {
		t.Fatal(err)
	}
	archive, err := buildShareArchive(bundle)
	if err != nil {
		t.Fatal(err)
	}
	got := readShareArchive(t, archive)["summary.txt"]
	if strings.Contains(got, "synthetic-alice") || !strings.Contains(got, "/home/provider-user/bin/urnetwork") {
		t.Fatalf("summary.txt in the archive:\n%s", got)
	}
}
