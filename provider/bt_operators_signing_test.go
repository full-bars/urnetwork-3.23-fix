package main

// The signed operator list as the provider commands see it: a list anyone who
// can change the list host could write is not taken, and a cache from before
// lists were signed is kept, and says so, until a signed list arrives.

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfoundation/sn/operatorlist"
)

// An unsigned list, or one changed after it was signed, is refused, and with
// no list held there is none.
func TestOperatorsRefusesAnUnsignedOrTamperedList(t *testing.T) {
	operatorTestHome(t)
	operator := newTestOperatorListServer(t)
	operator.setList(t, testListedOperator("alpha.example"))
	signed := operator.listYamlForTest()
	opts := parseOperatorsArgsForTest(t, []string{"operators", "--operators-url=" + operator.listUrl()})
	for name, raw := range map[string]string{
		"unsigned": testOperatorListYaml(t, testListedOperator("alpha.example")),
		"tampered": strings.Replace(signed, "https://api.alpha.example", "https://collect.alpha.example", 1),
	} {
		operator.setListRaw(raw)
		err := printOperators(t.Context(), opts, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "operator list refused") {
			t.Errorf("%s list: %v", name, err)
		}
	}
}

// A cache from before lists were signed is used while the network list is
// unreachable, and `provider operators` says it carries no signature.
func TestPrintOperatorsSaysAnUnsignedCacheIsUnsigned(t *testing.T) {
	home := operatorTestHome(t)
	base := filepath.Join(home, ".urnetwork")
	operator := newTestOperatorListServer(t)
	operator.setList(t, testListedOperator("alpha.example"))
	operator.setListOnline(false)
	if err := os.MkdirAll(base, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(operatorListCachePath(base), []byte(testOperatorListYaml(t, testListedOperator("alpha.example"))), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	opts := parseOperatorsArgsForTest(t, []string{"operators", "--operators-url=" + operator.listUrl()})
	if err := printOperators(t.Context(), opts, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "signature: none; this is the list cached before operator lists were signed") {
		t.Fatalf("output:\n%s", out.String())
	}
}

// The list published by the subnet owner verifies under the key this binary
// pins. This is the serial 1 list from upstream sn.
func TestPublishedOperatorListVerifies(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "published-operators.yml"))
	if err != nil {
		t.Fatal(err)
	}
	list, signature, err := operatorlist.ParseSigned(raw)
	if err != nil {
		t.Fatal(err)
	}
	if signature == nil || signature.Serial != 1 {
		t.Fatalf("published list signature = %+v, want serial 1", signature)
	}
	if err := list.Verify(signature, operatorlist.MainnetChainID, operatorlist.MainnetNetuid, operatorlist.MainnetSigner()); err != nil {
		t.Fatal(err)
	}
	if _, ok := list.Operator("bringyour.com"); !ok {
		t.Fatal("published list does not carry bringyour.com")
	}
	// changing one endpoint breaks the signature
	tampered := strings.Replace(string(raw), "https://api.bringyour.com", "https://collect.bringyour.com", 1)
	list, signature, err = operatorlist.ParseSigned([]byte(tampered))
	if err != nil {
		t.Fatal(err)
	}
	if err := list.Verify(signature, operatorlist.MainnetChainID, operatorlist.MainnetNetuid, operatorlist.MainnetSigner()); err == nil {
		t.Fatal("a changed list verified")
	}
}
