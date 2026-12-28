package fleetauth

// A small-order ed25519 key never verifies: a fleet hotkey authorization's
// coldkey, a binding's client key, a revocation's key. Before
// connect/protocol.VerifyEd25519 each accepted the identity key with R = B,
// S = 1, which crypto/ed25519 verifies over any message, so anyone could sign
// for it.

import (
	"crypto/ed25519"
	"testing"

	"github.com/urfoundation/sn/protocol"
)

// The identity key, and a signature crypto/ed25519 accepts under it over any
// message.
func testingIdentityKeyForgery() ([32]byte, []byte) {
	publicKey := [32]byte{0x01}
	signature := make([]byte, ed25519.SignatureSize)
	signature[0] = 0x58
	for i := 1; i < 32; i += 1 {
		signature[i] = 0x66
	}
	signature[32] = 0x01
	return publicKey, signature
}

func TestFleetHotkeyAuthorizationRefusesSmallOrderColdkey(t *testing.T) {
	publicKey, signature := testingIdentityKeyForgery()
	authorization := testingFleetAuthorization()
	authorization.Coldkey = publicKey
	message, err := authorization.Message()
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(ed25519.PublicKey(publicKey[:]), []byte(message), signature) {
		t.Fatalf("crypto/ed25519 no longer accepts the identity-key forgery")
	}
	if VerifyWalletSignature(publicKey, message, signature) {
		t.Fatalf("the identity coldkey verifies a forged wallet signature")
	}
	if _, err := VerifyFleetHotkeyAuthorization(message, signature); err == nil {
		t.Fatalf("a hotkey authorization forged under the identity coldkey verifies")
	}
}

func TestFleetBindingAndRevokeRefuseSmallOrderClientKey(t *testing.T) {
	publicKey, signature := testingIdentityKeyForgery()
	binding := protocol.FleetBinding{ChainID: 964, Netuid: 25, Generation: 1, ValidFromEpoch: 1, ValidToEpoch: 2, ClientKey: publicKey}
	binding.Coordinator[0], binding.FleetID[0], binding.Hotkey[0], binding.ClientID[0], binding.CommitmentHash[0] = 0x0a, 0x0b, 0x0c, 0x0d, 0x0e
	if _, err := binding.Digest(); err != nil {
		t.Fatal(err)
	}
	if binding.VerifyClient(signature) {
		t.Errorf("a binding forged under the identity client key verifies")
	}
	revoke := protocol.FleetRevoke{ChainID: 964, Netuid: 25, Generation: 1, EffectiveEpoch: 2}
	revoke.Coordinator[0], revoke.ClientID[0] = 0x0a, 0x0d
	if _, err := revoke.Digest(); err != nil {
		t.Fatal(err)
	}
	if revoke.VerifyClient(publicKey[:], signature) {
		t.Errorf("a revocation forged under the identity client key verifies")
	}
}
