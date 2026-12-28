// Parity of the signature checks and signed bytes with the reference corpora:
// the fleet consent corpus and the sr25519 corpus, both copied unchanged.
package fleetauth

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"math/rand/v2"
	"os"
	"slices"
	"testing"

	"github.com/urfoundation/sn/protocol"
)

const parityCorpusPath = "testdata/fleet_consent_parity_corpus.json"

func testingParityHex(value string) []byte {
	raw, err := hex.DecodeString(value)
	if err != nil {
		panic(err)
	}
	return raw
}

// A byte field of the corpus, in hex.
type parityBytes []byte

func (self *parityBytes) UnmarshalText(text []byte) error {
	data, err := hex.DecodeString(string(text))
	*self = data
	return err
}

type parityCorpus struct {
	Bindings []struct {
		ChainId         uint64      `json:"chain_id"`
		Netuid          uint16      `json:"netuid"`
		Coordinator     parityBytes `json:"coordinator"`
		FleetId         parityBytes `json:"fleet_id"`
		HotkeySeed      parityBytes `json:"hotkey_seed"`
		Hotkey          parityBytes `json:"hotkey"`
		ClientId        parityBytes `json:"client_id"`
		ClientSeed      parityBytes `json:"client_seed"`
		ClientKey       parityBytes `json:"client_key"`
		Generation      uint64      `json:"generation"`
		ValidFromEpoch  uint64      `json:"valid_from_epoch"`
		ValidToEpoch    uint64      `json:"valid_to_epoch"`
		CommitmentHash  parityBytes `json:"commitment_hash"`
		Payload         parityBytes `json:"payload"`
		Digest          parityBytes `json:"digest"`
		ClientSignature parityBytes `json:"client_signature"`
		HotkeySignature parityBytes `json:"hotkey_signature"`
	} `json:"bindings"`
	Revokes []struct {
		ChainId         uint64      `json:"chain_id"`
		Netuid          uint16      `json:"netuid"`
		Coordinator     parityBytes `json:"coordinator"`
		ClientId        parityBytes `json:"client_id"`
		ClientSeed      parityBytes `json:"client_seed"`
		Generation      uint64      `json:"generation"`
		EffectiveEpoch  uint64      `json:"effective_epoch"`
		Payload         parityBytes `json:"payload"`
		Digest          parityBytes `json:"digest"`
		ClientSignature parityBytes `json:"client_signature"`
	} `json:"revokes"`
}

func loadParityCorpus(t *testing.T) *parityCorpus {
	t.Helper()
	raw, err := os.ReadFile(parityCorpusPath)
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	corpus := &parityCorpus{}
	if err := decoder.Decode(corpus); err != nil {
		t.Fatal(err)
	}
	if len(corpus.Bindings) == 0 || len(corpus.Revokes) == 0 {
		t.Fatalf("%s lacks a section", parityCorpusPath)
	}
	return corpus
}

// Copies with one bit changed in the first, middle and last byte, and two of
// the wrong length.
func parityChangedBytes(data []byte) [][]byte {
	changed := [][]byte{}
	for _, i := range []int{0, len(data) / 2, len(data) - 1} {
		for _, bit := range []byte{0x01, 0x80} {
			c := bytes.Clone(data)
			c[i] ^= bit
			changed = append(changed, c)
		}
	}
	return append(changed, data[:len(data)-1], nil)
}

func TestParityFleetBindings(t *testing.T) {
	for i, c := range loadParityCorpus(t).Bindings {
		binding := protocol.FleetBinding{
			ChainID: c.ChainId, Netuid: c.Netuid, Coordinator: [20]byte(c.Coordinator), FleetID: [32]byte(c.FleetId), Hotkey: [32]byte(c.Hotkey),
			ClientID: [16]byte(c.ClientId), ClientKey: [32]byte(c.ClientKey), Generation: c.Generation, ValidFromEpoch: c.ValidFromEpoch,
			ValidToEpoch: c.ValidToEpoch, CommitmentHash: [32]byte(c.CommitmentHash),
		}
		if payload, err := binding.Payload(); err != nil || !bytes.Equal(payload, c.Payload) {
			t.Fatalf("binding %d: payload %x, %v; corpus %x", i, payload, err, c.Payload)
		}
		if digest, err := binding.Digest(); err != nil || !bytes.Equal(digest[:], c.Digest) {
			t.Fatalf("binding %d: digest %x, %v; corpus %x", i, digest, err, c.Digest)
		}
		if signature, err := binding.SignClient(ed25519.NewKeyFromSeed(c.ClientSeed)); err != nil || !bytes.Equal(signature, c.ClientSignature) {
			t.Fatalf("binding %d: client signature %x, %v; corpus %x", i, signature, err, c.ClientSignature)
		}
		if !binding.VerifyClient(c.ClientSignature) || !VerifyHotkey(binding, c.HotkeySignature) {
			t.Fatalf("binding %d: a corpus signature is refused", i)
		}
		for _, changed := range parityChangedBytes(c.ClientSignature) {
			if binding.VerifyClient(changed) {
				t.Fatalf("binding %d: changed client signature %x verifies", i, changed)
			}
		}
		for _, changed := range parityChangedBytes(c.HotkeySignature) {
			if VerifyHotkey(binding, changed) {
				t.Fatalf("binding %d: changed hotkey signature %x verifies", i, changed)
			}
		}
	}
}

func TestParityFleetRevokes(t *testing.T) {
	for i, c := range loadParityCorpus(t).Revokes {
		revoke := protocol.FleetRevoke{
			ChainID: c.ChainId, Netuid: c.Netuid, Coordinator: [20]byte(c.Coordinator), ClientID: [16]byte(c.ClientId),
			Generation: c.Generation, EffectiveEpoch: c.EffectiveEpoch,
		}
		key := ed25519.NewKeyFromSeed(c.ClientSeed)
		if payload, err := revoke.Payload(); err != nil || !bytes.Equal(payload, c.Payload) {
			t.Fatalf("revoke %d: payload %x, %v; corpus %x", i, payload, err, c.Payload)
		}
		if digest, err := revoke.Digest(); err != nil || !bytes.Equal(digest[:], c.Digest) {
			t.Fatalf("revoke %d: digest %x, %v; corpus %x", i, digest, err, c.Digest)
		}
		if signature, err := revoke.SignClient(key); err != nil || !bytes.Equal(signature, c.ClientSignature) {
			t.Fatalf("revoke %d: signature %x, %v; corpus %x", i, signature, err, c.ClientSignature)
		}
		if !revoke.VerifyClient(key.Public().(ed25519.PublicKey), c.ClientSignature) {
			t.Fatalf("revoke %d: the corpus signature is refused", i)
		}
		for _, changed := range parityChangedBytes(c.ClientSignature) {
			if revoke.VerifyClient(key.Public().(ed25519.PublicKey), changed) {
				t.Fatalf("revoke %d: changed signature %x verifies", i, changed)
			}
		}
	}
}

type sr25519ParityCorpus struct {
	Context string `json:"context"`
	Keys    []struct {
		MiniSecret string `json:"mini_secret"`
		Secret     string `json:"secret"`
		Public     string `json:"public"`
	} `json:"keys"`
	Signatures []struct {
		Name      string `json:"name"`
		Public    string `json:"public"`
		Message   string `json:"message"`
		Signature string `json:"signature"`
		Valid     bool   `json:"valid"`
	} `json:"signatures"`
}

func testingSr25519ParityCorpus(t *testing.T) *sr25519ParityCorpus {
	t.Helper()
	raw, err := os.ReadFile("testdata/sr25519-parity-corpus.json")
	if err != nil {
		t.Fatal(err)
	}
	corpus := &sr25519ParityCorpus{}
	if err := json.Unmarshal(raw, corpus); err != nil {
		t.Fatal(err)
	}
	if corpus.Context != "substrate" || len(corpus.Keys) < 20 || len(corpus.Signatures) < 200 {
		t.Fatalf("context %q, %d keys, %d signatures", corpus.Context, len(corpus.Keys), len(corpus.Signatures))
	}
	return corpus
}

// New inputs on every run; the logged seed repeats a failed one.
func testingParityRandom(t *testing.T) *rand.Rand {
	t.Helper()
	seed := rand.Uint64()
	t.Logf("parity seed %d", seed)
	return rand.New(rand.NewPCG(seed, 0))
}

func testingRandomBytes(random *rand.Rand, count int) []byte {
	out := make([]byte, count)
	for i := range out {
		out[i] = byte(random.Uint32())
	}
	return out
}

// Each signature gets the verdict curve25519-voi gives it, through the check of
// a digest and through the check of a wallet's text: good ones, and ones over
// another message or context, for another key, with a bit changed, without the
// schnorrkel mark, with s past the group's order, and with parts that are not
// points.
func TestParitySr25519Signatures(t *testing.T) {
	verdicts := map[string]int{}
	for _, row := range testingSr25519ParityCorpus(t).Signatures {
		verdicts[row.Name] += 1
		public := [32]byte(testingParityHex(row.Public))
		message := testingParityHex(row.Message)
		signature := testingParityHex(row.Signature)
		if row.Name == "the identity key" {
			// The one known difference, on the safe side: (s*B, s) holds for the
			// identity key over any message, so anyone can make it. curve25519-voi
			// says yes to it; go-schnorrkel refuses the key.
			if !row.Valid || sr25519Verify(public, message, [64]byte(signature)) || VerifyWalletSignature(public, string(message), signature) {
				t.Errorf("a signature anyone can make: curve25519-voi says %t, this check does not refuse", row.Valid)
			}
			continue
		}
		if got := sr25519Verify(public, message, [64]byte(signature)); got != row.Valid {
			t.Errorf("%s: key %s, message %s, signature %s: %t, curve25519-voi says %t", row.Name, row.Public, row.Message, row.Signature, got, row.Valid)
		}
		if got := VerifyWalletSignature(public, string(message), signature); got != row.Valid {
			t.Errorf("%s: key %s, text %s, signature %s: %t, curve25519-voi says %t", row.Name, row.Public, row.Message, row.Signature, got, row.Valid)
		}
		if VerifyWalletSignature(public, string(message), signature[:63]) || VerifyWalletSignature(public, string(message), append(slices.Clone(signature), 0)) {
			t.Errorf("%s: a signature of another length verified", row.Name)
		}
	}
	for _, name := range []string{"valid", "another message", "another key", "another context", "a flipped bit of R", "a flipped bit of s", "no schnorrkel mark", "s past the order", "R is not a point", "R is zero", "s is zero", "a key that is not a point", "the identity key"} {
		if verdicts[name] == 0 {
			t.Errorf("no signature: %s", name)
		}
	}
}

// Lines 1, 2, 3 and 61 of the vectors the Go toolchain tests crypto/ed25519 with
// (src/crypto/ed25519/testdata/sign.input.gz, from ed25519.cr.yp.to). The first
// three are also RFC 8032's.
func TestParityEd25519PublishedVectors(t *testing.T) {
	for _, row := range []struct {
		public    string
		message   string
		signature string
	}{
		{
			"d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a",
			"",
			"e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b",
		},
		{
			"3d4017c3e843895a92b70aa74d1b7ebc9c982ccf2ec4968cc0cd55f12af4660c",
			"72",
			"92a009a9f0d4cab8720e820b5f642540a2b27b5416503f8fb3762223ebdb69da085ac1e43e15996e458f3613d0f11d8c387b2eaeb4302aeeb00d291612bb0c00",
		},
		{
			"fc51cd8e6218a1a38da47ed00230f0580816ed13ba3303ac5deb911548908025",
			"af82",
			"6291d657deec24024827e69c3abe01a30ce548a284743a445e3680d7db5ac3ac18ff9b538d16f290ae67f760984dc6594a7c15e9716ed28dc027beceea1ec40a",
		},
		{
			"788de540544d3feb0c919240b390729be487e94b64ad973eb65b4669ecf23501",
			"3a53594f3fba03029318f512b084a071ebd60baec7f55b028dc73bfc9c74e0ca496bf819dd92ab61cd8b74be3c0d6dcd128efc5ed3342cba124f726c",
			"d2fde02791e720852507faa7c3789040d9ef86646321f313ac557f4002491542dd67d05c6990cdb0d495501fbc5d5188bfbb84dc1bf6098bee0603a47fc2690f",
		},
	} {
		public := [32]byte(testingParityHex(row.public))
		message, signature := string(testingParityHex(row.message)), testingParityHex(row.signature)
		if !VerifyWalletSignature(public, message, signature) {
			t.Errorf("%s: the vector does not verify", row.public)
		}
		if VerifyWalletSignature(public, message+"x", signature) {
			t.Errorf("%s: verified over another message", row.public)
		}
	}
}

// An ed25519 signature gets the verdict of the standard library over the wrapped
// text or the bare one, for random keys and texts and each way of spoiling one.
// A small-order key, which the standard library takes, is refused
// (small_order_key_test.go).
func TestParityEd25519Signatures(t *testing.T) {
	random := testingParityRandom(t)
	// the group's order, big endian
	order, ok := new(big.Int).SetString("1000000000000000000000000000000014def9dea2f79cd65812631a5cf5d3ed", 16)
	if !ok {
		t.Fatal("the order")
	}
	accepted, refused := 0, 0
	for range 200 {
		private := ed25519.NewKeyFromSeed(testingRandomBytes(random, 32))
		public := [32]byte(private.Public().(ed25519.PublicKey))
		text := string(testingRandomBytes(random, random.IntN(300)))
		wrapped := []byte("<Bytes>" + text + "</Bytes>")
		good := ed25519.Sign(private, wrapped)
		bare := ed25519.Sign(private, []byte(text))
		flipped := func(signature []byte) []byte {
			out := slices.Clone(signature)
			// the last byte's high bit would make it an sr25519 signature
			out[random.IntN(63)] ^= 1 << random.IntN(8)
			return out
		}
		// s + order is the same scalar: a second encoding of a good signature
		scalar := slices.Clone(good[32:])
		slices.Reverse(scalar)
		raised := new(big.Int).SetBytes(scalar)
		raised = raised.Add(raised, order)
		second := raised.FillBytes(make([]byte, 32))
		slices.Reverse(second)
		otherKey := [32]byte(ed25519.NewKeyFromSeed(testingRandomBytes(random, 32)).Public().(ed25519.PublicKey))
		for _, row := range []struct {
			name      string
			public    [32]byte
			signature []byte
			want      bool
		}{
			{"wrapped", public, good, true},
			{"bare", public, bare, true},
			{"half wrapped", public, ed25519.Sign(private, []byte("<Bytes>"+text)), false},
			{"wrapped twice", public, ed25519.Sign(private, slices.Concat([]byte("<Bytes>"), wrapped, []byte("</Bytes>"))), false},
			{"a flipped bit", public, flipped(good), false},
			{"a flipped bit of the bare one", public, flipped(bare), false},
			{"s past the order", public, slices.Concat(good[:32], second), false},
			{"another key", otherKey, good, false},
			{"short", public, good[:63], false},
			{"none", public, nil, false},
		} {
			reference := len(row.signature) == ed25519.SignatureSize &&
				(ed25519.Verify(row.public[:], wrapped, row.signature) || ed25519.Verify(row.public[:], []byte(text), row.signature))
			if reference != row.want {
				t.Fatalf("%s: CONTROL FAILED: the standard library says %t", row.name, reference)
			}
			if got := VerifyWalletSignature(row.public, text, row.signature); got != reference {
				t.Errorf("%s: key %x, text %x, signature %x: %t, the standard library says %t", row.name, row.public, text, row.signature, got, reference)
			}
			if row.want {
				accepted += 1
			} else {
				refused += 1
			}
		}
		// the mark that says sr25519 sends an ed25519 signature to the other curve
		marked := slices.Clone(good)
		marked[63] |= 0x80
		if VerifyWalletSignature(public, text, marked) || bytes.Equal(marked, good) {
			t.Errorf("a marked ed25519 signature of %x verified", public)
		}
	}
	if accepted != 400 || refused != 1600 {
		t.Errorf("%d accepted, %d refused", accepted, refused)
	}
}
