package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A provider that refused a queued override must say so in status, with the
// reason, or the operator who queued it has no trace of why it never applied.
func TestPrintRejectedOverridesWarning(t *testing.T) {
	dir := t.TempDir()
	body := `[{"op":"set","key":"h3","value":"auto","reason":"h3: must be off, direct, on, a positive proxy count, or all","at":"2026-12-08T00:00:00Z"}]`
	if err := os.WriteFile(filepath.Join(dir, rejectedPendingOverridesFile), []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	out := captureStdout(t, func() { printRejectedOverridesWarning(Provider{StateDir: dir}) })

	for _, want := range []string{"1 queued override rejected", "h3", "must be off, direct", rejectedPendingOverridesFile} {
		if !strings.Contains(out, want) {
			t.Fatalf("status output %q does not mention %q", out, want)
		}
	}
}

// Nothing to report must print nothing: a normal box stays quiet.
func TestPrintRejectedOverridesWarningQuiet(t *testing.T) {
	dir := t.TempDir()
	if out := captureStdout(t, func() { printRejectedOverridesWarning(Provider{StateDir: dir}) }); out != "" {
		t.Fatalf("expected no output, got %q", out)
	}
	// An unreadable file is not a status error either; it is not an override.
	if err := os.WriteFile(filepath.Join(dir, rejectedPendingOverridesFile), []byte("not json"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if out := captureStdout(t, func() { printRejectedOverridesWarning(Provider{StateDir: dir}) }); out != "" {
		t.Fatalf("expected no output for an unreadable file, got %q", out)
	}
}

// The list is capped so a script that retries a bad op cannot turn status into
// a wall of text.
func TestPrintRejectedOverridesWarningCapsList(t *testing.T) {
	dir := t.TempDir()
	body := "[" +
		`{"op":"set","key":"h3","value":"auto","reason":"bad"}` + "," +
		`{"op":"set","key":"h3","value":"auto","reason":"bad"}` + "," +
		`{"op":"set","key":"h3","value":"auto","reason":"bad"}` + "," +
		`{"op":"set","key":"h3","value":"auto","reason":"bad"}` + "," +
		`{"op":"set","key":"h3","value":"auto","reason":"bad"}` + "]"
	if err := os.WriteFile(filepath.Join(dir, rejectedPendingOverridesFile), []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	out := captureStdout(t, func() { printRejectedOverridesWarning(Provider{StateDir: dir}) })
	if !strings.Contains(out, "5 queued overrides rejected") {
		t.Fatalf("missing count: %q", out)
	}
	if got := strings.Count(out, "set h3: bad"); got != 3 {
		t.Fatalf("printed %d entries, want 3", got)
	}
	if !strings.Contains(out, "and 2 more") {
		t.Fatalf("missing remainder line: %q", out)
	}
}
