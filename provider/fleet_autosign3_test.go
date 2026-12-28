package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/fleetdevice"
)

// A first pin, signature and resend through the production pin lock and fleet
// store. On Windows the pin lock is held while the store saves through its own
// lock, so this exercises the real Windows lock stack wherever the package
// tests run.
func TestProviderFleetPinLockCommitsConsentThenSignsAndResends(t *testing.T) {
	dir := fleetAutoHome(t)
	vectors, _ := fleetAutoReadVectors(t)
	server := newFleetAutoServer(t)
	server.work = vectors.Work
	clientA := fleetAutoId(t, fleetAutoClientA)
	device := fleetAutoDevice(t, server, dir, fleetAutoClientA)
	device.SetExpectedColdkey(func() (*fleetdevice.SaltedColdkeyHash, error) {
		return loadProviderFleetExpectedColdkey(dir)
	})
	device.SetSiblingColdkeyPin(providerFleetSiblingLock(dir), func(nid connect.Id) ([]*fleetdevice.SaltedColdkeyHash, error) {
		return loadProviderFleetSiblingColdkeyPins(dir, clientA, nid)
	})
	device.SetSiblingPinCommitLock(func(fn func() error) error {
		return providerFleetWithPinLock(dir, fn)
	})

	first, err := device.CheckSync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if first.Action != fleetdevice.SnFleetDeviceActionSigned || first.SendFailed {
		t.Fatalf("first check: %+v", first)
	}
	statePath := filepath.Join(dir, providerFleetStateDirName, fleetAutoClientA+".json")
	saved, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	server.lock.Lock()
	sentFirst := append([]map[string]string(nil), server.signatures...)
	server.lock.Unlock()
	if len(sentFirst) != 1 || sentFirst[0]["client_signature"] == "" {
		t.Fatalf("first check sent %+v", sentFirst)
	}

	again, err := device.CheckSync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if again.Action != fleetdevice.SnFleetDeviceActionResent || again.SendFailed {
		t.Fatalf("second check: %+v", again)
	}
	after, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(saved) {
		t.Fatalf("the resend changed the saved state")
	}
	server.lock.Lock()
	sent := append([]map[string]string(nil), server.signatures...)
	server.lock.Unlock()
	if len(sent) != 2 || sent[1]["client_signature"] != sentFirst[0]["client_signature"] {
		t.Fatalf("resend sent %+v", sent)
	}
}
