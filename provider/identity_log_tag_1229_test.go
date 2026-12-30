package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every identity log line uses the [identity] tag; the old [hot-restart] and
// [jwt-store] tags are gone.
func TestIdentityLogsUseIdentityTag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	if err := os.WriteFile(path, []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	s := newClientJWTStore(path)
	out := captureTlog(t, func() { s.loadLocked() })
	if !strings.Contains(out, "[identity] corrupt") {
		t.Fatalf("corrupt store line missing [identity]: %q", out)
	}
	if strings.Contains(out, "[jwt-store]") || strings.Contains(out, "[hot-restart]") {
		t.Fatalf("old identity tag survived: %q", out)
	}
}
