package urnettools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The default status view is the one most operators run. A queued override the
// provider refused must be reported there, not only in --summary, or the
// person who queued it is never told it did not apply.
func TestStatusDefaultPrintsRejectedOverridesWarning(t *testing.T) {
	dir := t.TempDir()
	body := `[{"op":"set","key":"h3","value":"auto","reason":"h3: must be off, direct, on, a positive proxy count, or all","at":"2026-12-08T00:00:00Z"}]`
	if err := os.WriteFile(filepath.Join(dir, rejectedPendingOverridesFile), []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	p := Provider{User: "u", StateDir: dir, Running: true}
	stubStatus(t, []Provider{p}, map[string]json.RawMessage{"": fixtureRaw(t, "node_snapshot_v1.json")}, true)

	out := captureStdout(t, func() {
		if err := cmdStatus(nil); err != nil {
			t.Fatal(err)
		}
	})
	for _, want := range []string{"1 queued override rejected", "h3", "must be off, direct", rejectedPendingOverridesFile} {
		if !strings.Contains(out, want) {
			t.Fatalf("default status output does not mention %q:\n%s", want, out)
		}
	}
}

// A provider that refused nothing prints exactly what it printed before: the
// warning is silent on a clean box.
func TestStatusDefaultStaysQuietWithoutRejections(t *testing.T) {
	p := Provider{User: "u", StateDir: t.TempDir(), Running: true}
	stubStatus(t, []Provider{p}, map[string]json.RawMessage{"": fixtureRaw(t, "node_snapshot_v1.json")}, true)

	out := captureStdout(t, func() {
		if err := cmdStatus(nil); err != nil {
			t.Fatal(err)
		}
	})
	if strings.Contains(out, "queued override") {
		t.Fatalf("clean status printed a rejection warning:\n%s", out)
	}
}
