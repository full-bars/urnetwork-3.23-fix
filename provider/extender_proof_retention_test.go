package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// The provider restarts with the proofs it stored when its extender role will
// serve them, and without them when the role is off.
func TestProviderDirectoryKeepsStoredProofsForTheExtenderRole(t *testing.T) {
	withTempHome(t)
	const proofByteCount = 4096
	open := func(setting string) *connect.ExtenderDirectory {
		manager := newExtenderManager()
		manager.environ = func(string) string { return setting }
		manager.directEnabled = func() bool { return true }
		manager.SetApiUrl("https://api.example.com")
		manager.ctx = t.Context()
		return manager.ensureDirectoryLocked()
	}

	rootPub, rootPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	record := signTestVouchRecord(t, rootPriv, pub, "192.0.2.16", time.Now())
	record.PostQuantumProof = make([]byte, proofByteCount)
	directory := open("on")
	directory.SetRootKeys(connect.NewExtenderRootKeySet(rootPub))
	if _, err := directory.ApplyRecord(record, connect.ExtenderSourceFeed); err != nil {
		t.Fatal(err)
	}
	directory.Close()

	held := map[string]connect.ByteCount{}
	for _, setting := range []string{"on", "off"} {
		reloaded := open(setting)
		held[setting] = reloaded.HeldByteCountEstimate()
		if held[setting] == 0 {
			t.Fatalf("extender %s: the record did not load", setting)
		}
		reloaded.Close()
	}
	if got := held["on"] - held["off"]; got != proofByteCount {
		t.Fatalf("the serving directory holds %d proof bytes more, want %d", got, proofByteCount)
	}
}
