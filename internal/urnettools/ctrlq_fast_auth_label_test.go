package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fast-auth is existence-based, so its answer is a special case in the get
// paths. That special case dropped the source label, so a value queued for a
// stopped provider printed exactly like a live socket answer. The label is the
// whole queued-versus-live distinction the get help promises.
func TestFastAuthGetKeepsSourceLabels(t *testing.T) {
	queuedDir := shortSocketDir(t)
	queue := `[{"op":"set","key":"fast_auth","value":"on"}]`
	if err := os.WriteFile(filepath.Join(queuedDir, "pending_overrides.json"), []byte(queue), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}
	p := Provider{StateDir: queuedDir}

	var err error
	out := captureStdout(t, func() {
		err = formatSets(p, "fast-auth")
	})
	if err != nil {
		t.Fatalf("formatSets(fast-auth): %v", err)
	}
	if !strings.Contains(out, "(queued)") {
		t.Fatalf("queued fast-auth answer = %q, want the (queued) label", out)
	}

	// The list form takes its own branch for fast-auth and used to drop the
	// label there too.
	listOut := captureStdout(t, func() {
		err = formatSets(p, "")
	})
	if err != nil {
		t.Fatalf("formatSets(all): %v", err)
	}
	if !strings.Contains(listOut, "(queued)") {
		t.Fatalf("queued fast-auth list row = %q, want the (queued) label", listOut)
	}

	// A value the provider already saved is "stored", not live either.
	storedDir := shortSocketDir(t)
	state := `{"version":2,"values":{"fast_auth":"on"}}`
	if err := os.WriteFile(filepath.Join(storedDir, providerStateFile), []byte(state), 0o600); err != nil {
		t.Fatalf("write provider state: %v", err)
	}
	storedProvider := Provider{StateDir: storedDir}
	storedOut := captureStdout(t, func() {
		err = formatSets(storedProvider, "fast-auth")
	})
	if err != nil {
		t.Fatalf("formatSets(stored fast-auth): %v", err)
	}
	if !strings.Contains(storedOut, "(stored)") {
		t.Fatalf("stored fast-auth answer = %q, want the (stored) label", storedOut)
	}

	// A stored value is the setting itself: "off" means the limiter is
	// active, and "on (stored)" would promise a bypass the next start does not
	// have. This is the value a provider leaves after `set fast-auth off`.
	storedOffDir := shortSocketDir(t)
	storedOffState := `{"version":2,"values":{"fast_auth":"off"}}`
	if err := os.WriteFile(filepath.Join(storedOffDir, providerStateFile), []byte(storedOffState), 0o600); err != nil {
		t.Fatalf("write provider state: %v", err)
	}
	storedOffProvider := Provider{StateDir: storedOffDir}
	storedOffOut := captureStdout(t, func() {
		err = formatSets(storedOffProvider, "fast-auth")
	})
	if err != nil {
		t.Fatalf("formatSets(stored off fast-auth): %v", err)
	}
	if !strings.Contains(storedOffOut, "fast-auth: off") || !strings.Contains(storedOffOut, "(stored)") {
		t.Fatalf("stored off fast-auth answer = %q, want off with the (stored) label", storedOffOut)
	}
	storedOffListOut := captureStdout(t, func() {
		err = formatSets(storedOffProvider, "")
	})
	if err != nil {
		t.Fatalf("formatSets(all, stored off fast-auth): %v", err)
	}
	if !strings.Contains(storedOffListOut, "off (stored)") {
		t.Fatalf("stored off fast-auth list row = %q, want off with the (stored) label", storedOffListOut)
	}

	// A live socket answer is unlabelled: it is in effect now.
	liveDir := shortSocketDir(t)
	srv := startMockControlServer(t, filepath.Join(liveDir, "provider.sock"))
	defer srv.Close()
	srv.mu.Lock()
	srv.values["fast_auth"] = "on"
	srv.mu.Unlock()
	liveProvider := Provider{StateDir: liveDir, Running: true, PID: 1234}
	liveOut := captureStdout(t, func() {
		err = formatSets(liveProvider, "fast-auth")
	})
	if err != nil {
		t.Fatalf("formatSets(live fast-auth): %v", err)
	}
	if strings.Contains(liveOut, "(queued)") || strings.Contains(liveOut, "(stored)") {
		t.Fatalf("live fast-auth answer = %q, must carry no source label", liveOut)
	}
}
