package urnettools

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/urfoundation/sn/ss58"
	"github.com/urnetwork/connect/fleetdevice"
)

func TestFleetWalletCommandsPrivacyAndMatching(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), ".urnetwork")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	var keyA, keyB [32]byte
	keyA[0], keyA[31] = 0x11, 0x22
	keyB[0], keyB[31] = 0x33, 0x44
	addrA, err := ss58.Encode(keyA, 42)
	if err != nil {
		t.Fatal(err)
	}
	addrB, err := ss58.Encode(keyB, 42)
	if err != nil {
		t.Fatal(err)
	}

	origIn, origOut, origErr, origTTY := fleetWalletStdin, fleetWalletStdout, fleetWalletStderr, fleetWalletIsTerminal
	t.Cleanup(func() {
		fleetWalletStdin, fleetWalletStdout, fleetWalletStderr, fleetWalletIsTerminal = origIn, origOut, origErr, origTTY
	})
	fleetWalletIsTerminal = func() bool { return false }

	// Positional address argument must be refused.
	if err := cmdFleetWalletSet([]string{"--state-dir", stateDir, addrA}); err == nil {
		t.Fatal("expected positional address argument to be rejected")
	}

	// Set via stdin.
	var outBuf, errBuf bytes.Buffer
	fleetWalletStdin = strings.NewReader(addrA + "\n")
	fleetWalletStdout = &outBuf
	fleetWalletStderr = &errBuf
	if err := cmdFleetWalletSet([]string{"--state-dir", stateDir}); err != nil {
		t.Fatalf("fleet wallet set: %v", err)
	}
	if strings.Contains(outBuf.String(), addrA) || strings.Contains(errBuf.String(), addrA) {
		t.Fatalf("fleet wallet set printed address: out=%q err=%q", outBuf.String(), errBuf.String())
	}

	// Verify file exists, is 0600 on unix, and contains no plaintext address.
	walletPath := filepath.Join(stateDir, fleetBindingDirName, fleetPayoutWalletFile)
	info, err := os.Stat(walletPath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 mode, got %o", info.Mode().Perm())
	}
	raw, err := os.ReadFile(walletPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), addrA) {
		t.Fatalf("wallet file leaked plaintext address: %s", raw)
	}
	var saved fleetdevice.SaltedColdkeyHash
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("unmarshal wallet hash: %v", err)
	}
	if !saved.Match(keyA) || saved.Match(keyB) {
		t.Fatal("saved salted hash did not match expected key")
	}

	// Check matching address.
	outBuf.Reset()
	fleetWalletStdin = strings.NewReader(addrA + "\n")
	if err := cmdFleetWalletCheck([]string{"--state-dir", stateDir}); err != nil {
		t.Fatalf("fleet wallet check (match): %v", err)
	}
	if !strings.Contains(outBuf.String(), "MATCH") || strings.Contains(outBuf.String(), addrA) {
		t.Fatalf("unexpected check output: %q", outBuf.String())
	}

	// Check mismatched address.
	outBuf.Reset()
	fleetWalletStdin = strings.NewReader(addrB + "\n")
	if err := cmdFleetWalletCheck([]string{"--state-dir", stateDir}); err == nil {
		t.Fatal("expected mismatch error for wrong address")
	}
	if !strings.Contains(outBuf.String(), "MISMATCH") || strings.Contains(outBuf.String(), addrB) {
		t.Fatalf("unexpected mismatch output: %q", outBuf.String())
	}

	// Status prints no address.
	outBuf.Reset()
	if err := cmdFleetWalletStatus([]string{"--state-dir", stateDir}); err != nil {
		t.Fatalf("fleet wallet status: %v", err)
	}
	if !strings.Contains(outBuf.String(), "set (salted hash)") || strings.Contains(outBuf.String(), addrA) {
		t.Fatalf("unexpected status output: %q", outBuf.String())
	}

	// Clear removes the file.
	outBuf.Reset()
	if err := cmdFleetWalletClear([]string{"--state-dir", stateDir}); err != nil {
		t.Fatalf("fleet wallet clear: %v", err)
	}
	if _, err := os.Stat(walletPath); !os.IsNotExist(err) {
		t.Fatalf("expected wallet file to be removed, err=%v", err)
	}
}

func TestDiagScrubRedactsSS58Address(t *testing.T) {
	var key [32]byte
	key[0], key[31] = 0x55, 0xaa
	addr, err := ss58.Encode(key, 42)
	if err != nil {
		t.Fatal(err)
	}
	scrubbed := diagScrubText("payout wallet " + addr + " seen in log")
	if strings.Contains(scrubbed, addr) || !strings.Contains(scrubbed, "REDACTED") {
		t.Fatalf("diagScrubText did not redact SS58 address: %q", scrubbed)
	}
}

// N1: fleet wallet set/status/check ignore URNETWORK_STATE_DIR and write beside
// .provider.key (~/.urnetwork) both when no provider is running and when one is.
func TestFleetWalletTargetIgnoresStateDirOverride(t *testing.T) {
	home := t.TempDir()
	over := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".urnetwork"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("URNETWORK_STATE_DIR", over)

	origDiscover := discoverForFleet
	origIn, origOut, origTTY := fleetWalletStdin, fleetWalletStdout, fleetWalletIsTerminal
	t.Cleanup(func() {
		discoverForFleet = origDiscover
		fleetWalletStdin, fleetWalletStdout, fleetWalletIsTerminal = origIn, origOut, origTTY
	})
	discoverForFleet = func() []Provider { return nil }
	fleetWalletIsTerminal = func() bool { return false }

	var key [32]byte
	key[0] = 7
	addr, err := ss58.Encode(key, 42)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	fleetWalletStdin = strings.NewReader(addr + "\n")
	fleetWalletStdout = &out
	if err := cmdFleetWalletSet(nil); err != nil {
		t.Fatalf("cmdFleetWalletSet: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".urnetwork", fleetBindingDirName, fleetPayoutWalletFile)); err != nil {
		t.Fatalf("expected payout-wallet.json under HOME/.urnetwork: %v", err)
	}
	if _, err := os.Stat(filepath.Join(over, fleetBindingDirName, fleetPayoutWalletFile)); !os.IsNotExist(err) {
		t.Fatalf("payout-wallet.json must not be written under URNETWORK_STATE_DIR, err=%v", err)
	}
}

// N12: writePayoutWalletHash fails if opening the provider state directory for
// ownership fails instead of silently continuing.
func TestWritePayoutWalletHashFailsWhenStateDirOpenFails(t *testing.T) {
	base := t.TempDir()
	stateDir := filepath.Join(base, ".urnetwork")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var key [32]byte
	key[0] = 9
	hashed, err := fleetdevice.HashColdkey(key)
	if err != nil {
		t.Fatal(err)
	}
	missingStateDir := filepath.Join(base, "missing-state")
	p := &Provider{StateDir: missingStateDir, StateHome: base}
	if err := writePayoutWalletHash(stateDir, p, hashed); err == nil {
		t.Fatal("expected error when openProviderStateDir fails")
	}
}
