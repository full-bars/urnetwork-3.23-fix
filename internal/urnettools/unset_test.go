package urnettools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCmdUnsetRequiresAKey(t *testing.T) {
	if err := cmdUnset(nil, false, false); err == nil || !strings.Contains(err.Error(), "requires a key") {
		t.Fatalf("cmdUnset(nil) = %v, want a missing-key error", err)
	}
	if err := cmdUnset([]string{"tls-hello", "go"}, false, false); err == nil || !strings.Contains(err.Error(), "takes one key") {
		t.Fatalf("cmdUnset(key, value) = %v, want a one-key error", err)
	}
	if err := cmdUnset([]string{"not-a-key"}, false, false); err == nil || !strings.Contains(err.Error(), "unknown key") {
		t.Fatalf("cmdUnset(unknown) = %v, want an unknown-key error", err)
	}
}

// With no provider listening, unset must queue a clear for the next start, the
// same op the merge already handles, and say so.
func TestApplyUnsetOverrideQueuesClearWhenStopped(t *testing.T) {
	dir := t.TempDir()
	p := Provider{StateDir: dir, StateHome: dir}

	var unsetErr error
	out := captureStdout(t, func() {
		unsetErr = applyUnsetOverride(p, "tls-hello", "tls_hello", false)
	})
	if unsetErr != nil {
		t.Fatalf("applyUnsetOverride: %v", unsetErr)
	}
	if !strings.Contains(out, "queued in pending_overrides.json") {
		t.Fatalf("output %q does not say the clear was queued", out)
	}
	data, err := os.ReadFile(filepath.Join(dir, "pending_overrides.json"))
	if err != nil {
		t.Fatalf("read queue: %v", err)
	}
	var ops []pendingOp
	if err := json.Unmarshal(data, &ops); err != nil {
		t.Fatalf("parse queue: %v", err)
	}
	if len(ops) != 1 || ops[0].Op != "clear" || ops[0].Key != "tls_hello" {
		t.Fatalf("queued ops = %+v, want one clear for tls_hello", ops)
	}
}

// With a provider listening, unset must apply the clear live, not queue it.
func TestApplyUnsetOverrideAppliesLive(t *testing.T) {
	dir := shortSocketDir(t)
	srv := startMockControlServer(t, filepath.Join(dir, "provider.sock"))
	t.Cleanup(func() { srv.listener.Close() })
	p := Provider{StateDir: dir, StateHome: dir, Running: true, PID: os.Getpid()}
	srv.setValue("tls_hello", "go")

	var unsetErr error
	out := captureStdout(t, func() {
		unsetErr = applyUnsetOverride(p, "tls-hello", "tls_hello", false)
	})
	if unsetErr != nil {
		t.Fatalf("applyUnsetOverride: %v", unsetErr)
	}
	if !strings.Contains(out, "applied live") {
		t.Fatalf("output %q does not say the clear applied live", out)
	}
	if v, ok := srv.value("tls_hello"); ok {
		t.Fatalf("tls_hello = %q after the clear, want it gone", v)
	}
	if _, err := os.Stat(filepath.Join(dir, "pending_overrides.json")); !os.IsNotExist(err) {
		t.Fatalf("a live clear must not queue an op, stat err = %v", err)
	}
}

// unset --dry-run prints the plan and writes nothing.
func TestApplyUnsetOverrideDryRun(t *testing.T) {
	dir := t.TempDir()
	p := Provider{StateDir: dir, StateHome: dir}
	var unsetErr error
	out := captureStdout(t, func() {
		unsetErr = applyUnsetOverride(p, "tls-hello", "tls_hello", true)
	})
	if unsetErr != nil {
		t.Fatalf("applyUnsetOverride: %v", unsetErr)
	}
	if !strings.Contains(out, "[dry-run] would clear tls-hello") {
		t.Fatalf("output %q lacks the dry-run plan", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "pending_overrides.json")); !os.IsNotExist(err) {
		t.Fatalf("dry run queued an op, stat err = %v", err)
	}
}
