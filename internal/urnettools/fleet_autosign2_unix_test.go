//go:build unix

package urnettools

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// Finding 2 (blocking): wallet set and clear take the pin lock in the shared
// wallet directory, so they serialize with a device's pin, signature and resend
// commit, including for an operator child whose check lives in the base dir.
func TestFleetWalletSetAndClearWaitForPinLock(t *testing.T) {
	baseHome := t.TempDir()
	baseState := filepath.Join(baseHome, ".urnetwork")
	bindingDir := filepath.Join(baseState, fleetBindingDirName)
	if err := os.MkdirAll(bindingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	childState := filepath.Join(baseState, "operators", "alpha.example", ".urnetwork")
	if err := os.MkdirAll(childState, 0o700); err != nil {
		t.Fatal(err)
	}
	const addr = "0x" + "1111111111111111111111111111111111111111111111111111111111111111"
	locked := func(t *testing.T) func() {
		t.Helper()
		h, err := openStateDirHandle(bindingDir)
		if err != nil {
			t.Fatal(err)
		}
		unlock, err := h.lockFile(fleetPinLockFile, 0)
		if err != nil {
			h.Close()
			t.Fatal(err)
		}
		return func() {
			unlock()
			_ = h.Close()
		}
	}
	fleetWalletTestIO := func(t *testing.T) {
		t.Helper()
		origIn, origOut, origErr, origTTY := fleetWalletStdin, fleetWalletStdout, fleetWalletStderr, fleetWalletIsTerminal
		t.Cleanup(func() {
			fleetWalletStdin, fleetWalletStdout, fleetWalletStderr, fleetWalletIsTerminal = origIn, origOut, origErr, origTTY
		})
		fleetWalletIsTerminal = func() bool { return false }
		fleetWalletStdin = strings.NewReader(addr + "\n")
		fleetWalletStdout = &bytes.Buffer{}
		fleetWalletStderr = &bytes.Buffer{}
	}
	fleetWalletTestIO(t)

	// set through an operator child target waits on the shared base pin lock
	unlock := locked(t)
	done := make(chan error, 1)
	go func() { done <- cmdFleetWalletSet([]string{"--state-dir", childState}) }()
	select {
	case err := <-done:
		unlock()
		t.Fatalf("fleet wallet set did not wait for the pin lock: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := os.Stat(filepath.Join(bindingDir, fleetPayoutWalletFile)); !os.IsNotExist(err) {
		unlock()
		t.Fatalf("wallet check written while the pin lock was held: %v", err)
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatalf("fleet wallet set: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bindingDir, fleetPayoutWalletFile)); err != nil {
		t.Fatalf("wallet check missing after set: %v", err)
	}

	// clear waits for the same lock
	unlock = locked(t)
	done = make(chan error, 1)
	go func() { done <- cmdFleetWalletClear([]string{"--state-dir", childState}) }()
	select {
	case err := <-done:
		unlock()
		t.Fatalf("fleet wallet clear did not wait for the pin lock: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := os.Stat(filepath.Join(bindingDir, fleetPayoutWalletFile)); err != nil {
		unlock()
		t.Fatalf("wallet check removed while the pin lock was held: %v", err)
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatalf("fleet wallet clear: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bindingDir, fleetPayoutWalletFile)); !os.IsNotExist(err) {
		t.Fatalf("wallet check still present after clear: %v", err)
	}
}
