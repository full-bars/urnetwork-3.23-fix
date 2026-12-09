package operatorlist

import (
	"crypto/ecdsa"
	"testing"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// A generated key in place of the owner's. Nothing here reaches the owner's
// key; a test names this key as the signer through RefreshSettings.Signer.
type testSigner struct {
	key     *ecdsa.PrivateKey
	address common.Address
}

func newTestSigner(t testing.TB) *testSigner {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return &testSigner{key: key, address: crypto.PubkeyToAddress(key.PublicKey)}
}

// raw with the trailer of this key's signature at serial, as the list tool
// attaches it.
func (self *testSigner) sign(t testing.TB, raw string, serial uint64) string {
	t.Helper()
	list, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	signature, err := crypto.Sign(accounts.TextHash([]byte(list.Message(MainnetChainID, MainnetNetuid, serial))), self.key)
	if err != nil {
		t.Fatal(err)
	}
	// as a hardware wallet returns it
	signature[crypto.RecoveryIDOffset] += 27
	signed, err := WithSignature([]byte(raw), Signature{Serial: serial, Bytes: signature})
	if err != nil {
		t.Fatal(err)
	}
	return string(signed)
}
