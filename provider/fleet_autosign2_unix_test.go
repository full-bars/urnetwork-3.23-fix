//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/urfoundation/sn/ss58"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/fleetdevice"
)

func fleetReviewID(t *testing.T, value string) connect.Id {
	t.Helper()
	id, err := connect.ParseId(value)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func fleetReviewPinnedState(t *testing.T, clientId, networkId string) []byte {
	t.Helper()
	var key [32]byte
	key[0], key[31] = 0xaa, 0xbb
	hash, err := fleetdevice.HashColdkey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"schema":       "urnetwork-fleet-device-state-v1",
		"network_id":   networkId,
		"client_id":    clientId,
		"coldkey_hash": hash,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Finding 1: the provider re-reads the payout wallet check after the work
// request, so a change made while the request is outstanding stops pinning and
// signing.
func TestProviderFleetRechecksWalletCheckAfterFetchingWork(t *testing.T) {
	dir := fleetAutoHome(t)
	vectors, _ := fleetAutoReadVectors(t)
	server := newFleetAutoServer(t)
	server.work = vectors.Work
	device := fleetAutoDevice(t, server, dir, fleetAutoClientA)
	device.SetExpectedColdkey(func() (*fleetdevice.SaltedColdkeyHash, error) {
		return loadProviderFleetExpectedColdkey(dir)
	})
	walletPath := filepath.Join(dir, providerFleetStateDirName, providerFleetPayoutWalletFile)
	var b [32]byte
	b[0] = 0x42
	hashB, err := fleetdevice.HashColdkey(b)
	if err != nil {
		t.Fatal(err)
	}
	rawB, err := json.Marshal(hashB)
	if err != nil {
		t.Fatal(err)
	}
	var writeOnce sync.Once
	server.beforeAnswer = func(path string) {
		if path != "/sn/fleet/device" {
			return
		}
		writeOnce.Do(func() {
			fleetAutoWrite(t, walletPath, rawB)
		})
	}
	result, err := device.CheckSync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != fleetdevice.SnFleetDeviceActionRefused || result.RefusalCode != fleetdevice.SnFleetRefusalColdkeyChanged {
		t.Fatalf("expected configured-check refusal, got %+v", result)
	}
	server.lock.Lock()
	defer server.lock.Unlock()
	for _, sent := range server.signatures {
		if sent["client_signature"] != "" {
			t.Fatalf("sent a signature under stale policy: %+v", sent)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, providerFleetStateDirName, fleetAutoClientA+".json")); !os.IsNotExist(err) {
		t.Fatalf("saved a pin under stale policy: %v", err)
	}
}

// Finding 2: an unreadable sibling state is rejected even when a readable pin
// sorts before it.
func TestProviderFleetSiblingScanRejectsUnreadableAfterACleanPin(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), ".urnetwork")
	statePath := func(clientId string) string {
		return filepath.Join(stateDir, providerFleetStateDirName, clientId+".json")
	}
	netA := "019b2e10-0000-4d3e-8f01-000000000001"
	fleetAutoWrite(t, statePath(fleetAutoClientA), fleetReviewPinnedState(t, fleetAutoClientA, netA))
	fleetAutoWrite(t, statePath(fleetAutoClientB), []byte("not json"))
	pin, err := loadProviderFleetSiblingColdkeyPins(stateDir, fleetReviewID(t, "019b2e10-0000-4d3e-8f01-0000000000ff"), fleetReviewID(t, netA))
	if err == nil {
		t.Fatalf("expected an unreadable sibling state to fail the scan, got pin %+v", pin)
	}
}

// Finding 2: first pin scans and commits under one lock shared by writers.
func TestProviderFleetPinLockSerializesWriters(t *testing.T) {
	dir := fleetAutoHome(t)
	entered := make(chan struct{})
	attempted := make(chan struct{})
	release := make(chan struct{})
	secondEntered := make(chan struct{}, 1)
	var calls atomic.Int32
	var wg sync.WaitGroup
	work := func() {
		defer wg.Done()
		if err := providerFleetWithPinLock(dir, func() error {
			if calls.Add(1) == 1 {
				close(entered)
				<-release
			} else {
				secondEntered <- struct{}{}
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
	}
	wg.Add(1)
	go work()
	<-entered
	wg.Add(1)
	go func() {
		close(attempted)
		work()
	}()
	<-attempted
	select {
	case <-secondEntered:
		t.Fatal("second writer entered while the first held the lock")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	select {
	case <-secondEntered:
	default:
		t.Fatal("second writer never ran")
	}
}

// Finding 3: leave and reset preserve newer or unreadable state on reachable slots.
func TestProviderFleetLeaveAndResetPreserveUnreadableState(t *testing.T) {
	const newer = `{"schema":"urnetwork-fleet-device-state-v2","signed":{"1":{}}}`
	t.Run("newer schema reset", func(t *testing.T) {
		dir := fleetAutoHome(t)
		_, seed := fleetAutoReadVectors(t)
		fleetAutoWrite(t, filepath.Join(dir, ".provider.key"), seed)
		fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA})
		statePath := filepath.Join(dir, providerFleetStateDirName, fleetAutoClientA+".json")
		fleetAutoWrite(t, statePath, []byte(newer))
		err := fleetReset(&bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "left in place") {
			t.Fatalf("expected reset to report the unreadable state, got %v", err)
		}
		after, readErr := os.ReadFile(statePath)
		if readErr != nil || string(after) != newer {
			t.Fatalf("reset changed the newer state: %q %v", after, readErr)
		}
	})
	t.Run("newer schema leave", func(t *testing.T) {
		dir := fleetAutoHome(t)
		_, seed := fleetAutoReadVectors(t)
		fleetAutoWrite(t, filepath.Join(dir, ".provider.key"), seed)
		fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA})
		statePath := filepath.Join(dir, providerFleetStateDirName, fleetAutoClientA+".json")
		fleetAutoWrite(t, statePath, []byte(newer))
		server := newFleetAutoServer(t)
		err := fleetLeave(parseArgsForTest(t, fleetAutoOpts(t, server)), &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "left in place") {
			t.Fatalf("expected leave to report the unreadable state, got %v", err)
		}
		after, readErr := os.ReadFile(statePath)
		if readErr != nil || string(after) != newer {
			t.Fatalf("leave changed the newer state: %q %v", after, readErr)
		}
	})
	t.Run("read failure reset", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("needs a non-root user for EACCES")
		}
		dir := fleetAutoHome(t)
		_, seed := fleetAutoReadVectors(t)
		fleetAutoWrite(t, filepath.Join(dir, ".provider.key"), seed)
		fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA})
		statePath := filepath.Join(dir, providerFleetStateDirName, fleetAutoClientA+".json")
		fleetAutoWrite(t, statePath, fleetReviewPinnedState(t, fleetAutoClientA, fleetAutoReadVectorsNet(t)))
		if err := os.Chmod(statePath, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(statePath, 0600) })
		err := fleetReset(&bytes.Buffer{})
		if err == nil {
			t.Fatal("expected reset to fail on an unreadable file")
		}
		if _, statErr := os.Stat(statePath); statErr != nil {
			t.Fatalf("unreadable state did not stay in place: %v", statErr)
		}
	})
}

func fleetAutoReadVectorsNet(t *testing.T) string {
	t.Helper()
	vectors, _ := fleetAutoReadVectors(t)
	return vectors.NetworkId
}

// Finding 4: a link or nonregular payout wallet check is rejected, and path
// permissions never change on the target.
func TestProviderFleetExpectedColdkeyRejectsLinksAndNonregular(t *testing.T) {
	dir := fleetAutoHome(t)
	walletPath := filepath.Join(dir, providerFleetStateDirName, providerFleetPayoutWalletFile)
	if err := os.MkdirAll(filepath.Dir(walletPath), 0700); err != nil {
		t.Fatal(err)
	}
	targetDir := t.TempDir()
	target := filepath.Join(targetDir, "target.json")
	var key [32]byte
	key[0] = 0x55
	hash, err := fleetdevice.HashColdkey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(hash)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, raw, 0640); err != nil {
		t.Fatal(err)
	}

	t.Run("live symlink", func(t *testing.T) {
		if err := os.Symlink(target, walletPath); err != nil {
			t.Skip(err)
		}
		t.Cleanup(func() { _ = os.Remove(walletPath) })
		if _, err := loadProviderFleetExpectedColdkey(dir); err == nil {
			t.Fatal("expected a live wallet-check symlink to fail closed")
		}
		info, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0640 {
			t.Fatalf("symlink load changed target mode to %o", info.Mode().Perm())
		}
		got, err := os.ReadFile(target)
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("symlink load changed target bytes: %q %v", got, err)
		}
		_ = os.Remove(walletPath)
	})
	t.Run("dangling symlink", func(t *testing.T) {
		if err := os.Symlink(filepath.Join(targetDir, "missing.json"), walletPath); err != nil {
			t.Skip(err)
		}
		t.Cleanup(func() { _ = os.Remove(walletPath) })
		if _, err := loadProviderFleetExpectedColdkey(dir); err == nil {
			t.Fatal("expected a dangling wallet-check symlink to fail closed")
		}
		_ = os.Remove(walletPath)
	})
	t.Run("nonregular", func(t *testing.T) {
		if err := os.Mkdir(walletPath, 0700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(walletPath) })
		if _, err := loadProviderFleetExpectedColdkey(dir); err == nil {
			t.Fatal("expected a nonregular wallet-check path to fail closed")
		}
		_ = os.Remove(walletPath)
	})
	t.Run("fifo", func(t *testing.T) {
		if err := unix.Mkfifo(walletPath, 0600); err != nil {
			t.Skip(err)
		}
		t.Cleanup(func() { _ = os.Remove(walletPath) })
		if _, err := loadProviderFleetExpectedColdkey(dir); err == nil {
			t.Fatal("expected a fifo wallet-check path to fail closed")
		}
		_ = os.Remove(walletPath)
	})
}

// Finding 5: log and CLI paths redact wallet addresses next to underscores and
// letters.
func TestProviderFleetRedactsAdjacentWalletAddresses(t *testing.T) {
	key := fleetReviewKey(t)
	addr, err := ss58.Encode(key, 42)
	if err != nil {
		t.Fatal(err)
	}
	hexKey := "0x" + strings.ToLower(strings.TrimPrefix(fmtHex(key[:]), "0X"))
	var logged bytes.Buffer
	log := &providerFleetLog{provider: 4, out: &logged}
	log.SnFleetDeviceChecked(&fleetdevice.SnFleetDeviceCheckResult{
		Action:         fleetdevice.SnFleetDeviceActionRefused,
		RefusalCode:    fleetdevice.SnFleetRefusalColdkeyChanged,
		RefusalMessage: "rejected wallet _" + addr + "_ and _x" + hexKey + "y_",
	})
	if out := logged.String(); strings.Contains(out, addr) || strings.Contains(out, hexKey) {
		t.Fatalf("log leaked wallet address: %q", out)
	}

	dir := fleetAutoHome(t)
	_, seed := fleetAutoReadVectors(t)
	fleetAutoWrite(t, filepath.Join(dir, ".provider.key"), seed)
	fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA})
	server := newFleetAutoServer(t)
	server.statuses[fleetAutoClientA] = 500
	server.statusBodies[fleetAutoClientA] = "server error for _" + addr + "_ and _" + hexKey + "_"
	err = fleetLeave(parseArgsForTest(t, fleetAutoOpts(t, server)), &bytes.Buffer{})
	if err == nil {
		t.Fatal("expected leave error")
	}
	if strings.Contains(err.Error(), addr) || strings.Contains(err.Error(), hexKey) {
		t.Fatalf("CLI error leaked wallet address: %v", err)
	}
}

func fleetReviewKey(t *testing.T) [32]byte {
	t.Helper()
	var key [32]byte
	for i := range key {
		key[i] = byte(0x11 + i)
	}
	return key
}

func fmtHex(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2+2)
	out = append(out, '0', 'x')
	for _, v := range b {
		out = append(out, digits[v>>4], digits[v&0x0f])
	}
	return string(out)
}

// singleProcessMutexGate models the Windows process-wide mutex the fleet lock
// used to take: one mutex for every lock path, held until unlock.
type singleProcessMutexGate struct {
	mu sync.Mutex
}

func (self *singleProcessMutexGate) tryLock(string) bool { return self.mu.TryLock() }
func (self *singleProcessMutexGate) unlock(string)       { self.mu.Unlock() }

// Finding 1 (blocking): the pin lock must not nest the process-wide mutex. The
// Windows lock needs an in-process gate held for the whole lock tenure, and one
// shared mutex used to be that gate for every path. The pin callback still
// scans and saves through the fleet store, whose lock goes through the cleanup
// gate: with that gate modeled as a single mutex, the pin lock must finish.
func TestProviderFleetPinLockDoesNotNestWindowsProcessMutex(t *testing.T) {
	dir := fleetAutoHome(t)
	prev := clientIdentityLockGate
	clientIdentityLockGate = &singleProcessMutexGate{}
	t.Cleanup(func() { clientIdentityLockGate = prev })

	net := fleetAutoReadVectorsNet(t)
	fleetAutoWrite(t, filepath.Join(dir, providerFleetStateDirName, fleetAutoClientB+".json"), fleetReviewPinnedState(t, fleetAutoClientB, net))
	clientA := fleetAutoId(t, fleetAutoClientA)
	store := newProviderFleetStore(dir, clientA)

	done := make(chan error, 1)
	go func() {
		done <- providerFleetWithPinLock(dir, func() error {
			if _, err := loadProviderFleetSiblingColdkeyPins(dir, clientA, fleetAutoId(t, net)); err != nil {
				return err
			}
			if !store.SaveSnFleetDeviceState(string(fleetReviewPinnedState(t, fleetAutoClientA, net))) {
				return errors.New("the fleet state could not be saved inside the pin lock")
			}
			return nil
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the pin lock callback blocked on the process-wide mutex")
	}
}

func TestPathLockGateKeepsLockPathsIndependent(t *testing.T) {
	gate := newPathLockGate()
	if !gate.tryLock("pin.lock") {
		t.Fatal("first lock not acquired")
	}
	defer gate.unlock("pin.lock")
	if !gate.tryLock("store.lock") {
		t.Fatal("a lock on another path waited on the held path")
	}
	if gate.tryLock("pin.lock") {
		t.Fatal("the same path was locked twice")
	}
	gate.unlock("store.lock")
}

// Finding 3 (blocking): a directory named like a client state file fails the
// sibling scan closed, like any other nonregular sibling.
func TestProviderFleetSiblingScanRejectsDirectoryNamedForClient(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), ".urnetwork")
	netA := "019b2e10-0000-4d3e-8f01-000000000001"
	fleetAutoWrite(t, filepath.Join(stateDir, providerFleetStateDirName, fleetAutoClientA+".json"), fleetReviewPinnedState(t, fleetAutoClientA, netA))
	if err := os.Mkdir(filepath.Join(stateDir, providerFleetStateDirName, fleetAutoClientB+".json"), 0700); err != nil {
		t.Fatal(err)
	}
	pin, err := loadProviderFleetSiblingColdkeyPins(stateDir, fleetReviewID(t, "019b2e10-0000-4d3e-8f01-0000000000ff"), fleetReviewID(t, netA))
	if err == nil {
		t.Fatalf("expected a directory named like a client state to fail the scan, got pin %+v", pin)
	}
}

// Finding 2 (blocking): a wallet check written while the device holds the pin
// lock stops the consent pin and the signature, and the lock lives in the
// shared wallet directory of an operator child.
func TestProviderFleetWalletChangeUnderPinLockStopsPinAndSign(t *testing.T) {
	dir := fleetAutoHome(t)
	vectors, _ := fleetAutoReadVectors(t)
	server := newFleetAutoServer(t)
	server.work = vectors.Work
	device := fleetAutoDevice(t, server, dir, fleetAutoClientA)
	device.SetExpectedColdkey(func() (*fleetdevice.SaltedColdkeyHash, error) {
		return loadProviderFleetExpectedColdkey(dir)
	})
	clientA := fleetAutoId(t, fleetAutoClientA)
	device.SetSiblingColdkeyPin(providerFleetSiblingLock(dir), func(nid connect.Id) ([]*fleetdevice.SaltedColdkeyHash, error) {
		return loadProviderFleetSiblingColdkeyPins(dir, clientA, nid)
	})
	var b [32]byte
	b[0] = 0x42
	hashB, err := fleetdevice.HashColdkey(b)
	if err != nil {
		t.Fatal(err)
	}
	rawB, err := json.Marshal(hashB)
	if err != nil {
		t.Fatal(err)
	}
	walletPath := filepath.Join(dir, providerFleetStateDirName, providerFleetPayoutWalletFile)
	var writeOnce sync.Once
	device.SetSiblingPinCommitLock(func(fn func() error) error {
		return providerFleetWithPinLock(dir, func() error {
			writeOnce.Do(func() { fleetAutoWrite(t, walletPath, rawB) })
			return fn()
		})
	})
	result, err := device.CheckSync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != fleetdevice.SnFleetDeviceActionRefused || result.RefusalCode != fleetdevice.SnFleetRefusalColdkeyChanged || !result.ExpectedColdkeyMismatch {
		t.Fatalf("expected configured-check refusal, got %+v", result)
	}
	server.lock.Lock()
	defer server.lock.Unlock()
	for _, sent := range server.signatures {
		if sent["client_signature"] != "" {
			t.Fatalf("sent a signature under stale policy: %+v", sent)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, providerFleetStateDirName, fleetAutoClientA+".json")); !os.IsNotExist(err) {
		t.Fatalf("saved a pin under stale policy: %v", err)
	}
}

func TestProviderFleetPinLockUsesSharedWalletDirForOperatorChild(t *testing.T) {
	dir := fleetAutoHome(t)
	child := filepath.Join(dir, "operators", "example.com", ".urnetwork")
	if err := os.MkdirAll(child, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(fleetWalletCheckDirEnv, dir)
	if err := providerFleetWithPinLock(child, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, providerFleetStateDirName, "pin.lock")); err != nil {
		t.Fatalf("the pin lock is not in the shared wallet directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(child, providerFleetStateDirName, "pin.lock")); !os.IsNotExist(err) {
		t.Fatalf("the operator child took its own pin lock: %v", err)
	}
}
