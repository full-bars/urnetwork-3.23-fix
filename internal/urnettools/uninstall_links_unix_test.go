//go:build unix

package urnettools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUninstallRemovesOnlyItsOwnLinksAndPathBlock(t *testing.T) {
	home := t.TempDir()
	system := t.TempDir()
	outside := filepath.Join(t.TempDir(), "rc")
	previous := uninstallSystemBinDir
	uninstallSystemBinDir = system
	defer func() { uninstallSystemBinDir = previous }()

	install := filepath.Join(home, ".local/share/urnetwork-provider")
	binary := filepath.Join(install, "bin/urnetwork")
	local := filepath.Join(home, ".local/bin")
	for _, dir := range []string{filepath.Dir(binary), local} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ours := filepath.Join(install, "bin/urnet-tools")
	links := map[string]string{
		filepath.Join(local, "urnet-tools"):  ours,
		filepath.Join(system, "urnetwork"):   binary,
		filepath.Join(system, "urtop"):       "/elsewhere/bin/urnet-tools",
		filepath.Join(local, "not-our-name"): ours,
	}
	for name, target := range links {
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
	}
	block := "# == urnetwork-provider start\nexport URNETWORK_PROVIDER_INSTALL=\"" + install + "\"\n# == urnetwork-provider end\n"
	other := "# == urnetwork-provider start\nexport URNETWORK_PROVIDER_INSTALL=\"/elsewhere\"\n# == urnetwork-provider end\n"
	open := "# == urnetwork-provider start\nexport URNETWORK_PROVIDER_INSTALL=\"" + install + "\"\nkeep\n"
	for name, content := range map[string]string{".bashrc": "a\n" + block + "b\n" + other, ".profile": open} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// a startup file that leaves the home is not edited
	if err := os.WriteFile(outside, []byte(block), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, ".zshrc")); err != nil {
		t.Fatal(err)
	}

	removeInstallLeftovers(Provider{Binary: binary, StateHome: home})

	for name, gone := range map[string]bool{
		filepath.Join(local, "urnet-tools"):  true,
		filepath.Join(system, "urnetwork"):   true,
		filepath.Join(system, "urtop"):       false,
		filepath.Join(local, "not-our-name"): false,
	} {
		if _, err := os.Lstat(name); os.IsNotExist(err) != gone {
			t.Errorf("%s: gone=%t, expected %t", name, os.IsNotExist(err), gone)
		}
	}
	for name, expected := range map[string]string{
		filepath.Join(home, ".bashrc"):  "a\nb\n" + other,
		filepath.Join(home, ".profile"): open,
		outside:                         block,
	} {
		data, err := os.ReadFile(name)
		if err != nil || string(data) != expected {
			t.Errorf("%s = %q, %v; expected %q", name, data, err, expected)
		}
	}
}
