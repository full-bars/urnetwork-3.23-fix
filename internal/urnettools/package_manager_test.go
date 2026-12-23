package urnettools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// installManaged lays out <prefix>/bin/<name> and, when marker is not "",
// <prefix>/share/urnetwork-provider/managed-by, and returns the binary path.
func installManaged(t *testing.T, marker string) string {
	t.Helper()
	prefix := t.TempDir()
	binary := filepath.Join(prefix, "bin", "urnetwork-provider")
	if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("original"), 0o755); err != nil {
		t.Fatal(err)
	}
	if marker != "" {
		dir := filepath.Join(prefix, "share", "urnetwork-provider")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "managed-by"), []byte(marker), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return binary
}

func TestFindPackageManager(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marker string
		want   string
	}{
		{"first non-empty line", "\n  apt upgrade urnetwork-provider  \nsecond\n", "apt upgrade urnetwork-provider"},
		{"empty marker is no manager", "\n\n", ""},
		{"no marker", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := findPackageManager(installManaged(t, tc.marker), "linux")
			switch {
			case tc.want == "" && got != nil:
				t.Fatalf("got manager %q for a binary without one", got.command)
			case tc.want != "" && (got == nil || got.command != tc.want):
				t.Fatalf("got %v, want %q", got, tc.want)
			}
		})
	}
}

func TestFindPackageManagerFollowsSymlinkToKeg(t *testing.T) {
	keg := installManaged(t, "brew upgrade urnetwork-provider")
	link := filepath.Join(t.TempDir(), "urnetwork-provider")
	if err := os.Symlink(keg, link); err != nil {
		t.Skip("no symlinks here:", err)
	}
	got := findPackageManager(link, "darwin")
	if got == nil || got.command != "brew upgrade urnetwork-provider" {
		t.Fatalf("symlinked binary: got %v", got)
	}
}

func TestFindPackageManagerWinget(t *testing.T) {
	path := `C:\Users\u\AppData\Local\Microsoft\WinGet\Packages\URnetwork.Provider_Microsoft.Winget.Source_8wekyb3d8bbwe\urnetwork-provider.exe`
	got := findPackageManager(path, "windows")
	if got == nil || got.command != "winget upgrade --id URnetwork.Provider" {
		t.Fatalf("winget path: got %v", got)
	}
	if findPackageManager(path, "linux") != nil {
		t.Fatal("a winget folder only counts on windows")
	}
	if findPackageManager("", "windows") != nil {
		t.Fatal("empty path is never managed")
	}
}

func TestSplitPackageManaged(t *testing.T) {
	managed := Provider{Unit: "a.service", Binary: installManaged(t, "dnf upgrade urnetwork-provider")}
	free := Provider{Unit: "b.service", Binary: installManaged(t, "")}
	gotFree, gotManaged := splitPackageManaged([]Provider{managed, free}, "linux")
	if len(gotFree) != 1 || gotFree[0].Unit != "b.service" {
		t.Fatalf("free = %+v", gotFree)
	}
	if len(gotManaged) != 1 || gotManaged[0].provider.Unit != "a.service" || gotManaged[0].manager.command != "dnf upgrade urnetwork-provider" {
		t.Fatalf("managed = %+v", gotManaged)
	}
}

// A package-managed binary is reported on and never replaced: no release
// lookup, no lock file, no staging, an unchanged file.
func TestUpdateNeverReplacesPackageManagedBinary(t *testing.T) {
	binary := installManaged(t, "apt install --only-upgrade urnetwork-provider")
	old := updateDiscoverFn
	updateDiscoverFn = func() []Provider { return []Provider{{Unit: "urnetwork.service", Binary: binary, Version: "v1"}} }
	t.Cleanup(func() { updateDiscoverFn = old })
	t.Setenv(urnetUpdateReexecEnv, "")
	t.Setenv(urnetUpdatePinnedEnv, "")

	oldAPI := repoAPIBase
	repoAPIBase = "http://127.0.0.1:1/unreachable"
	t.Cleanup(func() { repoAPIBase = oldAPI })

	// an unattended run (the update timer, -f) has nothing to report as failed
	if err := cmdUpdate([]string{"--all"}, true, false); err != nil {
		t.Fatalf("unattended run: %v", err)
	}
	// a person at a terminal is told it was not updated
	oldTTY := stdinIsInteractiveOverride
	stdinIsInteractiveOverride = func() bool { return true }
	t.Cleanup(func() { stdinIsInteractiveOverride = oldTTY })
	err := cmdUpdate([]string{"--all"}, false, false)
	if err == nil || !strings.Contains(err.Error(), "apt install --only-upgrade urnetwork-provider") {
		t.Fatalf("want an error naming the package manager command, got %v", err)
	}
	if data, rerr := os.ReadFile(binary); rerr != nil || string(data) != "original" {
		t.Fatalf("binary changed: %q, %v", data, rerr)
	}
	if _, serr := os.Stat(binary + ".update.lock"); !os.IsNotExist(serr) {
		t.Fatalf("an update lock was taken for a managed binary: %v", serr)
	}
}

func TestUpdateProviderRefusesPackageManagedBinary(t *testing.T) {
	binary := installManaged(t, "brew upgrade urnetwork-provider")
	err := updateProvider(Provider{Binary: binary}, updateConfig{Tag: "v2", Digest: strings.Repeat("a", 64), StageDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "brew upgrade urnetwork-provider") {
		t.Fatalf("got %v", err)
	}
	if data, _ := os.ReadFile(binary); string(data) != "original" {
		t.Fatalf("binary changed: %q", data)
	}
}

func TestSelfUpdateToolRefusesPackageManagedBinary(t *testing.T) {
	binary := installManaged(t, "apt upgrade urnetwork-provider")
	err := selfUpdateToolTo(binary, updateConfig{Tag: "v2", ToolDigest: strings.Repeat("a", 64), StageDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "apt upgrade urnetwork-provider") {
		t.Fatalf("got %v", err)
	}
	if data, _ := os.ReadFile(binary); string(data) != "original" {
		t.Fatalf("binary changed: %q", data)
	}
}
