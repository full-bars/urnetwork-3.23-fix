package operatorlist

import (
	"errors"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestMessageNamesEveryOperatorInOrder(t *testing.T) {
	list, err := Parse([]byte(testListTwo))
	if err != nil {
		t.Fatal(err)
	}
	want := "UR operator list v1: chain 964, sn 25, serial 7" +
		", operator operator-one.example api https://api.operator-one.example connect wss://connect.operator-one.example" +
		", operator operator-two.example api https://api.operator-two.example connect wss://connect.operator-two.example"
	if got := list.Message(MainnetChainID, MainnetNetuid, 7); got != want {
		t.Fatalf("message:\n got %s\nwant %s", got, want)
	}
}

func TestSignedListVerifiesAndOlderReadersStillParseIt(t *testing.T) {
	signer := newTestSigner(t)
	signed := signer.sign(t, testListTwo, 3)
	if !strings.HasPrefix(signed, testListTwo) || !strings.HasSuffix(signed, "\n") {
		t.Fatalf("the trailer did not leave the list as it was:\n%s", signed)
	}
	list, signature, err := ParseSigned([]byte(signed))
	if err != nil || signature == nil || signature.Serial != 3 {
		t.Fatalf("signed list not read: %+v %v", signature, err)
	}
	if err := list.Verify(signature, MainnetChainID, MainnetNetuid, signer.address); err != nil {
		t.Fatal(err)
	}
	// a reader from before signed lists decodes strictly and sees the same list
	decoder := yaml.NewDecoder(strings.NewReader(signed))
	decoder.KnownFields(true)
	var older List
	if err := decoder.Decode(&older); err != nil || !older.Equal(list) {
		t.Fatalf("an older reader does not read the signed list: %+v %v", older, err)
	}
	// signing again replaces the trailer
	again := signer.sign(t, signed, 4)
	if _, signature, err := ParseSigned([]byte(again)); err != nil || signature.Serial != 4 || strings.Count(again, "# signature: ") != 1 {
		t.Fatalf("a second signature did not replace the first: %v\n%s", err, again)
	}
}

// A list changed after signing, or signed by another key or for another
// deployment, does not verify.
func TestTamperedListsDoNotVerify(t *testing.T) {
	signer := newTestSigner(t)
	signed := signer.sign(t, testListTwo, 3)
	for name, tampered := range map[string]string{
		"moved api url":     strings.Replace(signed, "https://api.operator-two.example", "https://api2.operator-two.example", 1),
		"moved connect url": strings.Replace(signed, "wss://connect.operator-one.example", "wss://edge.operator-one.example", 1),
		"another serial":    strings.Replace(signed, "# serial: 3", "# serial: 4", 1),
		"dropped operator":  strings.Replace(signed, "  - domain: operator-two.example\n    api_url: https://api.operator-two.example\n    connect_url: wss://connect.operator-two.example\n", "", 1),
		"another key":       newTestSigner(t).sign(t, testListTwo, 3),
	} {
		list, signature, err := ParseSigned([]byte(tampered))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := list.Verify(signature, MainnetChainID, MainnetNetuid, signer.address); err == nil {
			t.Errorf("%s: verified", name)
		}
	}
	list, signature, err := ParseSigned([]byte(signed))
	if err != nil {
		t.Fatal(err)
	}
	if err := list.Verify(signature, MainnetChainID, MainnetNetuid+1, signer.address); err == nil {
		t.Error("another deployment's signature verified")
	}
	if err := list.Verify(nil, MainnetChainID, MainnetNetuid, signer.address); !errors.Is(err, ErrUnsigned) {
		t.Errorf("an unsigned list verified: %v", err)
	}
}

func TestSignatureTrailerIsStrict(t *testing.T) {
	signed := newTestSigner(t).sign(t, testListOne, 1)
	serialLine := "# serial: 1\n"
	signatureLine := signed[strings.Index(signed, "# signature: "):]
	for name, raw := range map[string]string{
		"serial alone":           testListOne + serialLine,
		"signature alone":        testListOne + signatureLine,
		"reversed":               testListOne + signatureLine + serialLine,
		"not at the end":         testListOne + serialLine + signatureLine + "# the end\n",
		"no final newline":       strings.TrimSuffix(signed, "\n"),
		"carriage returns":       strings.ReplaceAll(signed, "\n", "\r\n"),
		"serial zero":            strings.Replace(signed, "# serial: 1", "# serial: 0", 1),
		"serial with a sign":     strings.Replace(signed, "# serial: 1", "# serial: +1", 1),
		"short signature":        strings.Replace(signed, "# signature: 0x", "# signature: 0x00", 1)[:len(signed)-3] + "\n",
		"a marker in the middle": strings.Replace(signed, "operators:\n", "operators:\n# signature: 0x\n", 1),
		"inside a value":         "schema: \"urnetwork-operators-v1\n# serial: 1\n# signature: 0x" + strings.Repeat("ab", 65) + "\n\"\n",
	} {
		if _, signature, err := ParseSigned([]byte(raw)); err == nil {
			t.Errorf("%s: trailer admitted: %+v", name, signature)
		}
	}
}

// The canonical list, when this repository carries one, is unsigned until the
// owner signs it, and once signed it must verify under the pinned key. This
// module carries none: the list is published from the sn repository.
func TestThePublishedListIsUnsignedOrSignedByTheOwner(t *testing.T) {
	raw, err := os.ReadFile("../operators.yml")
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("no canonical operator list in this repository; it is published from sn")
	}
	if err != nil {
		t.Fatal(err)
	}
	list, signature, err := ParseSigned(raw)
	if err != nil {
		t.Fatal(err)
	}
	if signature == nil {
		return
	}
	if err := list.Verify(signature, MainnetChainID, MainnetNetuid, MainnetSigner()); err != nil {
		t.Fatal(err)
	}
}

func TestMainnetSignerIsThePriceSheetKey(t *testing.T) {
	if got := MainnetSigner().Hex(); got != "0x16C372dbBb24cd8473345ab13971E40814C8658F" {
		t.Fatalf("operator list signer %s", got)
	}
}
