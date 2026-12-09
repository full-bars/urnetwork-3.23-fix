package urnettools

import (
	"os"
	"path/filepath"
	"testing"
)

// urnet-tools can run as root over another user's state directory, so
// provider_state.json is read the way the refusal archive is: through the pinned
// directory handle, never following a link.
func TestReadStoredControlValueRefusesLeafSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "elsewhere.json")
	if err := os.WriteFile(target, []byte(`{"version":2,"values":{"node_name":"planted"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, providerStateFile)); err != nil {
		t.Skipf("symlink: %v", err)
	}
	v, _, found, err := queryControlOverride(Provider{StateDir: dir}, "node_name")
	if found || err == nil {
		t.Fatalf("followed a leaf symlink: value=%q found=%v err=%v, want an error", v, found, err)
	}
}

// A state directory that does not exist yet holds no value.
func TestReadStoredControlValueMissingStateDirIsAMiss(t *testing.T) {
	home := t.TempDir()
	for _, p := range []Provider{
		{StateDir: filepath.Join(home, "absent")},
		{StateHome: home, StateDir: filepath.Join(home, "absent", ".urnetwork")},
	} {
		if _, _, found, err := queryControlOverride(p, "node_name"); found || err != nil {
			t.Fatalf("%+v: found=%v err=%v, want a clean miss", p, found, err)
		}
	}
}

// The list form must say that the stored settings cannot be read. "No runtime
// overrides set" would be a claim it cannot make.
func TestListSettingsReportsAnUnreadableStateFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, providerStateFile), []byte(`{"version":2,"values":`), 0o600); err != nil {
		t.Fatal(err)
	}
	var err error
	out := captureStdout(t, func() { err = formatSets(Provider{StateDir: dir}, "") })
	if err == nil {
		t.Fatalf("the list form swallowed the read error; output %q", out)
	}
}
