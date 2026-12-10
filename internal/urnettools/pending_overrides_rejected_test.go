package urnettools

import (
	"os"
	"path/filepath"
	"runtime"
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

// The provider's archive holds at most 50 short entries. A file far past that is
// not the provider's, and reading it whole would let a stray writer exhaust the
// memory of a status command.
func TestReadRejectedPendingOverridesRefusesAnOversizedFile(t *testing.T) {
	dir := t.TempDir()
	entry := `{"op":"set","key":"h3","reason":"` + strings.Repeat("x", 1000) + `","at":"t"}`
	body := "[" + strings.Repeat(entry+",", 6000) + entry + "]"
	if err := os.WriteFile(filepath.Join(dir, rejectedPendingOverridesFile), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readRejectedPendingOverrides(Provider{StateDir: dir}); got != nil {
		t.Fatalf("read %d entries from a %d byte file", len(got), len(body))
	}
}

func TestReadStoredControlValueRefusesAnOversizedFile(t *testing.T) {
	dir := t.TempDir()
	body := `{"version":2,"values":{"node_name":"x"},"pad":"` + strings.Repeat("y", 40<<20) + `"}`
	if err := os.WriteFile(filepath.Join(dir, providerStateFile), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	v, ok, err := readStoredControlValue(Provider{StateDir: dir}, "node_name")
	if ok {
		t.Fatalf("read %q from a %d byte state file", v, len(body))
	}
	if err == nil {
		t.Fatalf("a %d byte state file read as a clean miss, want an error", len(body))
	}
}

// A refusal reason can echo the queued value, and the file is plain JSON, so an
// escape sequence in it must not reach the terminal.
func TestPrintRejectedOverridesWarningDropsTerminalControls(t *testing.T) {
	dir := t.TempDir()
	body := `[{"op":"se\u001b[2Jt","key":"h\u001b[2J3","reason":"bad \u001b[2Jvalue","at":"t"}]`
	if err := os.WriteFile(filepath.Join(dir, rejectedPendingOverridesFile), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() { printRejectedOverridesWarning(Provider{StateDir: dir}) })
	if strings.ContainsRune(out, 0x1b) {
		t.Fatalf("status output carries an escape sequence: %q", out)
	}
	if !strings.Contains(out, "bad") {
		t.Fatalf("the reason is missing from %q", out)
	}
}

// The state directory comes from discovering another process, so its name must
// not reach the terminal raw. The path is not cut short either: the operator
// needs the file name at its end.
func TestPrintRejectedOverridesWarningSanitizesTheArchivePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not allow control characters in a file name")
	}
	dir := filepath.Join(t.TempDir(), "state\x1b[2J", strings.Repeat("d", 200))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := `[{"op":"set","key":"h3","reason":"bad","at":"t"}]`
	if err := os.WriteFile(filepath.Join(dir, rejectedPendingOverridesFile), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() { printRejectedOverridesWarning(Provider{StateDir: dir}) })
	if strings.ContainsRune(out, 0x1b) {
		t.Fatalf("status output carries an escape sequence: %q", out)
	}
	if want := strings.Repeat("d", 200) + "/" + rejectedPendingOverridesFile; !strings.Contains(out, want) {
		t.Fatalf("the archive path is cut or missing in %q", out)
	}
}
