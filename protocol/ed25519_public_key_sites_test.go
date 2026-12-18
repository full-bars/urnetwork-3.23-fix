// The protocol messages a client signs with a key it chose refuse a
// small-order key. Before VerifyEd25519 each accepted the identity-key
// forgery (R = B, S = 1), which holds over any message.
package protocol

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"testing"
)

// The identity key and a signature that verifies under it with
// crypto/ed25519 over any message.
func ed25519TestIdentityForgery() ([32]byte, [ed25519.SignatureSize]byte) {
	publicKey := [32]byte{0x01}
	var signature [ed25519.SignatureSize]byte
	copy(signature[:32], ed25519TestBaseEncoding)
	signature[32] = 0x01
	return publicKey, signature
}

// The post-quantum key's Ed25519 binding: the ML-DSA half is honestly signed,
// so only the Ed25519 half is forged.
func TestClientPostQuantumKeyRefusesSmallOrderEd25519Key(t *testing.T) {
	publicKey, signature := ed25519TestIdentityForgery()
	clientId := [16]byte{0x0c}
	kind := ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87
	privateKey, err := NewClientPostQuantumPrivateKey(kind, bytes.Repeat([]byte{0x5a}, ed25519.SeedSize))
	if err != nil {
		t.Fatal(err)
	}
	postQuantumPublicKey := privateKey.PublicKey().Bytes()
	statement, err := clientPostQuantumKeyBindingBytes(clientId, publicKey[:], kind, postQuantumPublicKey)
	if err != nil {
		t.Fatal(err)
	}
	postQuantumSignature, err := privateKey.Sign(nil, statement, &mldsa.Options{Context: ClientPostQuantumKeyBindingSchema})
	if err != nil {
		t.Fatal(err)
	}
	key := &ClientPostQuantumKey{
		Kind:                        kind,
		PublicKey:                   postQuantumPublicKey,
		Ed25519BindingSignature:     signature[:],
		PostQuantumBindingSignature: postQuantumSignature,
	}
	if err := VerifyClientPostQuantumKey(clientId, publicKey[:], key); err == nil {
		t.Fatalf("post-quantum key binds to the identity Ed25519 key")
	}
}
