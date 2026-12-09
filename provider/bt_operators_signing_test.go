package main

// Signing the operator lists the provider tests serve. Ported from the sn
// miner's operators_signing_test.go: every list a test serves is signed, at a
// later serial than every list before it, by a generated key that stands in
// for the subnet owner's. Nothing here reaches the owner's key.

import (
	"crypto/ecdsa"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/urnetwork/connect/provider/operatorlist"
)

var operatorTestListKey = func() *ecdsa.PrivateKey {
	key, err := crypto.GenerateKey()
	if err != nil {
		panic(err)
	}
	return key
}()

// Each signed list gets a later serial than every list before it, as the
// owner signs them, so a refresher takes each one.
var operatorTestListSerial atomic.Uint64

func init() {
	operatorListSigner = crypto.PubkeyToAddress(operatorTestListKey.PublicKey)
}

// raw with the test key's signature at the next serial, as the list tool
// attaches it, and that serial.
func signOperatorTestList(t testing.TB, raw string) (string, uint64) {
	t.Helper()
	list, err := operatorlist.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	serial := operatorTestListSerial.Add(1)
	signature, err := crypto.Sign(accounts.TextHash([]byte(list.Message(operatorlist.MainnetChainID, operatorlist.MainnetNetuid, serial))), operatorTestListKey)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := operatorlist.WithSignature([]byte(raw), operatorlist.Signature{Serial: serial, Bytes: signature})
	if err != nil {
		t.Fatal(err)
	}
	return string(signed), serial
}
