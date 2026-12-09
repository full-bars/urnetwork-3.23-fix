package urnettools

import (
	"os"
	"path/filepath"
	"testing"
)

func writeProviderStateFile(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, providerStateFile), []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", providerStateFile, err)
	}
}

// A value set live is already persisted, so a stopped provider must report it
// as stored rather than "not set, using startup default".
func TestQueryControlOverrideFallsBackToStoredValue(t *testing.T) {
	dir := t.TempDir()
	writeProviderStateFile(t, dir, `{"version":2,"values":{"gomemlimit":"1GiB"},"meta":{"gomemlimit":{"source":"socket"}}}`)

	val, source, found, err := queryControlOverride(Provider{StateDir: dir}, "gomemlimit")
	if err != nil {
		t.Fatalf("queryControlOverride: %v", err)
	}
	if !found || val != "1GiB" {
		t.Fatalf("value = (%q, %v), want (1GiB, true)", val, found)
	}
	if source != "stored" {
		t.Fatalf("source = %q, want stored", source)
	}
	if label := overrideSourceLabel(source); label != "stored" {
		t.Fatalf("display label = %q, want stored", label)
	}
}

// The older flat format is what a rolled-back provider wrote; it must read too.
func TestQueryControlOverrideReadsLegacyFlatProviderState(t *testing.T) {
	dir := t.TempDir()
	writeProviderStateFile(t, dir, `{"gogc":"40"}`)

	val, source, found, err := queryControlOverride(Provider{StateDir: dir}, "gogc")
	if err != nil || !found || val != "40" || source != "stored" {
		t.Fatalf("got (%q, %q, %v, %v), want (40, stored, true, nil)", val, source, found, err)
	}
}

// A key absent from the store is simply not set, not an error.
func TestQueryControlOverrideStoredMissIsNotFound(t *testing.T) {
	dir := t.TempDir()
	writeProviderStateFile(t, dir, `{"version":2,"values":{"gomemlimit":"1GiB"}}`)

	if _, _, found, err := queryControlOverride(Provider{StateDir: dir}, "gogc"); err != nil || found {
		t.Fatalf("got (found=%v, err=%v), want a clean miss", found, err)
	}
}

// The queue wins over the store: it holds the operator's latest word, which the
// next start applies over what is on disk now.
func TestQueryControlOverrideQueuedBeatsStored(t *testing.T) {
	dir := t.TempDir()
	writeProviderStateFile(t, dir, `{"version":2,"values":{"gomemlimit":"1GiB"}}`)
	if err := os.WriteFile(filepath.Join(dir, "pending_overrides.json"),
		[]byte(`[{"op":"set","key":"gomemlimit","value":"512MiB"}]`), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}

	val, source, found, err := queryControlOverride(Provider{StateDir: dir}, "gomemlimit")
	if err != nil || !found || val != "512MiB" || source != "pending" {
		t.Fatalf("got (%q, %q, %v, %v), want (512MiB, pending, true, nil)", val, source, found, err)
	}
	if label := overrideSourceLabel(source); label != "queued" {
		t.Fatalf("display label = %q, want queued", label)
	}
}

// A queued clear means the next start drops the stored value, so the answer is
// "not set" even though the store still holds the old value.
func TestQueryControlOverrideQueuedClearHidesStored(t *testing.T) {
	dir := t.TempDir()
	writeProviderStateFile(t, dir, `{"version":2,"values":{"tls_hello":"go"}}`)
	if err := os.WriteFile(filepath.Join(dir, "pending_overrides.json"),
		[]byte(`[{"op":"clear","key":"tls_hello"}]`), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}

	if val, _, found, err := queryControlOverride(Provider{StateDir: dir}, "tls_hello"); err != nil || found {
		t.Fatalf("got (%q, found=%v, err=%v), want a clean miss", val, found, err)
	}
}

// L2: a provider_state.json that cannot be read is an error, not "not set".
func TestQueryControlOverrideReportsAnUnreadableStoredState(t *testing.T) {
	dir := t.TempDir()
	// A directory under the state file name fails every read, for every user.
	if err := os.Mkdir(filepath.Join(dir, providerStateFile), 0o700); err != nil {
		t.Fatal(err)
	}
	_, _, found, err := queryControlOverride(Provider{StateDir: dir}, "node_name")
	if err == nil {
		t.Fatalf("an unreadable provider_state.json was reported as unset (found=%v)", found)
	}
	// A missing file stays a clean miss.
	_, _, found, err = queryControlOverride(Provider{StateDir: t.TempDir()}, "node_name")
	if err != nil || found {
		t.Fatalf("missing state: found=%v err=%v", found, err)
	}
}
