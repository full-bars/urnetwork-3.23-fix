package main

// The coldkey `provider sn-status` shows: the wallet consent is what the
// server pays, so it outranks the previous claim. A login-proof wallet is the
// last resort and is labelled so it cannot pass for a payee.

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/urfoundation/sn/ss58"
	"github.com/urnetwork/connect/internal/urnettools"
)

const (
	// the sr25519 dev accounts //Alice and //Bob
	snStatusConsentAlice = "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY"
	snStatusConsentBob   = "5FHneW46xGXgs5mUiveU4sbTyGBzmstUspZC92UhjJM694ty"
)

func TestSnStatusPayeeConsentOutranksClaim(t *testing.T) {
	out := SnStatusOutput{
		ColdkeySs58:   snStatusConsentBob,
		ColdkeyHex:    "0x0102",
		ColdkeySource: "claim",
		ColdkeyNote:   "previous epoch claim, epoch 9",
	}
	applySnStatusPayee(&out, &urnettools.SnPayee{
		ColdkeySs58:  snStatusConsentAlice,
		Kind:         urnettools.SnPayeeKindConsent,
		ConsentScope: "network",
		FromEpoch:    5,
		ThroughEpoch: 20,
		InEffect:     true,
		Epoch:        10,
		EpochKnown:   true,
	})

	if out.ColdkeySs58 != snStatusConsentAlice || out.ColdkeySource != "consent" {
		t.Fatalf("consent did not replace the claim: %+v", out)
	}
	pubkey, err := ss58.DecodeWithPrefix(snStatusConsentAlice, ss58.BittensorPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if out.ColdkeyHex != fmt.Sprintf("0x%x", pubkey) {
		t.Fatalf("hex = %q", out.ColdkeyHex)
	}
	for _, want := range []string{"network consent", "epochs 5 through 20", "in effect for epoch 10"} {
		if !strings.Contains(out.ColdkeyNote, want) {
			t.Fatalf("note lacks %q: %q", want, out.ColdkeyNote)
		}
	}
}

func TestSnStatusPayeeLoginProofKeepsTheClaim(t *testing.T) {
	out := SnStatusOutput{
		ColdkeySs58:   snStatusConsentBob,
		ColdkeySource: "claim",
		ColdkeyNote:   "previous epoch claim, epoch 9",
	}
	applySnStatusPayee(&out, &urnettools.SnPayee{
		ColdkeySs58: snStatusConsentAlice,
		Kind:        urnettools.SnPayeeKindLoginProof,
	})

	if out.ColdkeySs58 != snStatusConsentBob || out.ColdkeySource != "claim" {
		t.Fatalf("a login proof replaced the claim: %+v", out)
	}
}

func TestSnStatusPayeeLoginProofFillsAnEmptyColdkey(t *testing.T) {
	out := SnStatusOutput{}
	applySnStatusPayee(&out, &urnettools.SnPayee{
		ColdkeySs58: snStatusConsentAlice,
		Kind:        urnettools.SnPayeeKindLoginProof,
	})

	if out.ColdkeySs58 != snStatusConsentAlice || out.ColdkeySource != "login-proof" {
		t.Fatalf("the login proof was not shown: %+v", out)
	}
	if out.ColdkeyNote != "login-proof, not paid" {
		t.Fatalf("note = %q", out.ColdkeyNote)
	}
	if out.ColdkeyHex == "" {
		t.Fatal("the login-proof coldkey was shown without its hex form")
	}
}

// The JSON document names where the coldkey came from, so a script does not
// have to guess whether the coldkey pays.
func TestSnStatusOutputJSONNamesTheColdkeySource(t *testing.T) {
	out := SnStatusOutput{ColdkeySs58: snStatusConsentAlice, ColdkeySource: "consent", ColdkeyNote: "network consent, epochs 5 through 20, in effect for epoch 10"}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"coldkey_source":"consent"`, `"coldkey_note":"network consent`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("json lacks %s: %s", want, raw)
		}
	}
}

func TestSnStatusPayeeOutOfEffectConsentKeepsTheKnownColdkey(t *testing.T) {
	out := SnStatusOutput{
		ColdkeySs58:   snStatusConsentBob,
		ColdkeySource: "claim",
		ColdkeyNote:   "previous epoch claim, epoch 9",
	}
	applySnStatusPayee(&out, &urnettools.SnPayee{
		ColdkeySs58:  snStatusConsentAlice,
		Kind:         urnettools.SnPayeeKindConsent,
		ConsentScope: "network",
		FromEpoch:    5,
		ThroughEpoch: 8,
		InEffect:     false,
		Epoch:        10,
		EpochKnown:   true,
	})
	if out.ColdkeySs58 != snStatusConsentBob || out.ColdkeySource != "claim" {
		t.Fatalf("an out of effect consent replaced the claim: %+v", out)
	}
}
