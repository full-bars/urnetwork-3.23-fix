//go:build unix

package urnettools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/connect/fleetdevice"
)

func TestLoadPayoutWalletHashFileRejectsLinksAndNonregular(t *testing.T) {
	stateDir := t.TempDir()
	bindingDir := filepath.Join(stateDir, fleetBindingDirName)
	if err := os.MkdirAll(bindingDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(bindingDir, fleetPayoutWalletFile)
	var key [32]byte
	key[0] = 0x33
	hash, err := fleetdevice.HashColdkey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(hash)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target.json")
	if err := os.WriteFile(target, raw, 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skip(err)
	}
	if _, has, err := loadPayoutWalletHashFile(stateDir); err == nil {
		t.Fatalf("expected a live payout-wallet symlink to fail closed (has=%v)", has)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0640 {
		t.Fatalf("symlink load changed target mode to %o", info.Mode().Perm())
	}
	_ = os.Remove(path)
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing.json"), path); err != nil {
		t.Fatal(err)
	}
	if _, has, err := loadPayoutWalletHashFile(stateDir); err == nil {
		t.Fatalf("expected a dangling payout-wallet symlink to fail closed (has=%v)", has)
	}
	_ = os.Remove(path)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, has, err := loadPayoutWalletHashFile(stateDir); err == nil {
		t.Fatalf("expected a nonregular payout-wallet path to fail closed (has=%v)", has)
	}
	_ = os.Remove(path)
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Skip(err)
	}
	if _, has, err := loadPayoutWalletHashFile(stateDir); err == nil {
		t.Fatalf("expected a payout-wallet FIFO to fail closed (has=%v)", has)
	}
}
