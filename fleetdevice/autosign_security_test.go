package fleetdevice

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/urfoundation/sn/ss58"
	"github.com/urnetwork/connect"
)

func TestSaltedColdkeyHashAndParse(t *testing.T) {
	coldkey := testingFleetPublic(t, testingFleetColdkeySeed)
	other := testingFleetPublic(t, testingFleetOtherColdkeySeed)

	ss58Addr, err := ss58.Encode(coldkey, 42)
	if err != nil {
		t.Fatal(err)
	}
	parsedSs58, err := ParseColdkeyAddress(ss58Addr)
	if err != nil || parsedSs58 != coldkey {
		t.Fatalf("ParseColdkeyAddress(ss58): got %x, %v", parsedSs58, err)
	}
	parsedHex, err := ParseColdkeyAddress(snFleetHex(coldkey[:]))
	if err != nil || parsedHex != coldkey {
		t.Fatalf("ParseColdkeyAddress(hex): got %x, %v", parsedHex, err)
	}
	if _, err := ParseColdkeyAddress("not-an-address"); err == nil || strings.Contains(err.Error(), "not-an-address") {
		t.Fatalf("invalid address error must fail without echoing input: %v", err)
	}

	h1, err := HashColdkey(coldkey)
	if err != nil {
		t.Fatal(err)
	}
	h2, err := HashColdkey(coldkey)
	if err != nil {
		t.Fatal(err)
	}
	if h1.Salt == h2.Salt || h1.Hash == h2.Hash {
		t.Fatal("two hashes of the same coldkey must use distinct random salts")
	}
	if !h1.Match(coldkey) || h1.Match(other) {
		t.Fatal("salted hash match check failed")
	}
}

func TestSnFleetDeviceExpectedColdkeyOptionalCheck(t *testing.T) {
	ctx := context.Background()
	goodColdkey := testingFleetPublic(t, testingFleetColdkeySeed)
	otherColdkey := testingFleetPublic(t, testingFleetOtherColdkeySeed)
	goodSS58, _ := ss58.Encode(goodColdkey, 42)
	otherSS58, _ := ss58.Encode(otherColdkey, 42)

	t.Run("mismatch on first consent stops and prints no address", func(t *testing.T) {
		store := &testingFleetMemoryStore{}
		work := testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
		work.Consent = testingFleetConsent(t, testingFleetColdkeySeed, testingFleetNetworkId, 1)
		server := &testingFleetServer{store: store, work: work}
		signer := newTestingFleetSigner(t)
		device := newTestingFleetDevice(t, server, signer, store)

		expectedHash, err := HashColdkey(otherColdkey)
		if err != nil {
			t.Fatal(err)
		}
		device.SetExpectedColdkey(func() (*SaltedColdkeyHash, error) { return expectedHash, nil })

		result, err := device.CheckSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Action != SnFleetDeviceActionRefused || result.RefusalCode != SnFleetRefusalColdkeyChanged || !result.ExpectedColdkeyMismatch {
			t.Fatalf("expected coldkey mismatch refusal, got %+v", result)
		}
		if signer.bindings != 0 {
			t.Fatalf("must not sign on mismatch: signed=%d", signer.bindings)
		}
		if len(server.signatures) != 1 || server.signatures[0].Refusal != SnFleetRefusalColdkeyChanged || server.signatures[0].ClientSignature != "" || server.signatures[0].Digest == "" {
			t.Fatalf("expected refusal report for offered binding with no signature, got %+v", server.signatures)
		}
		if store.saved != "" {
			t.Fatalf("must not pin mismatched coldkey: saved=%s", store.saved)
		}
		for _, secret := range []string{goodSS58, otherSS58, snFleetHex(goodColdkey[:]), snFleetHex(otherColdkey[:])} {
			if strings.Contains(result.RefusalMessage, secret) {
				t.Fatalf("refusal message leaked wallet address: %s", result.RefusalMessage)
			}
		}
	})

	t.Run("matching check allows signing", func(t *testing.T) {
		store := &testingFleetMemoryStore{}
		work := testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
		work.Consent = testingFleetConsent(t, testingFleetColdkeySeed, testingFleetNetworkId, 1)
		server := &testingFleetServer{store: store, work: work}
		signer := newTestingFleetSigner(t)
		device := newTestingFleetDevice(t, server, signer, store)

		expectedHash, err := HashColdkey(goodColdkey)
		if err != nil {
			t.Fatal(err)
		}
		device.SetExpectedColdkey(func() (*SaltedColdkeyHash, error) { return expectedHash, nil })

		result, err := device.CheckSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Action != SnFleetDeviceActionSigned || signer.bindings != 1 {
			t.Fatalf("expected signed, got %+v (signed=%d)", result, signer.bindings)
		}
	})

	t.Run("mismatch against existing pin stops signing", func(t *testing.T) {
		store := &testingFleetMemoryStore{}
		work1 := testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
		work1.Consent = testingFleetConsent(t, testingFleetColdkeySeed, testingFleetNetworkId, 1)
		server := &testingFleetServer{store: store, work: work1}
		signer := newTestingFleetSigner(t)
		device := newTestingFleetDevice(t, server, signer, store)

		// First pin with check unset.
		if result, err := device.CheckSync(ctx); err != nil || result.Action != SnFleetDeviceActionSigned {
			t.Fatalf("initial sign failed: %+v %v", result, err)
		}

		// Operator now configures a check for a different wallet.
		otherHash, err := HashColdkey(otherColdkey)
		if err != nil {
			t.Fatal(err)
		}
		device.SetExpectedColdkey(func() (*SaltedColdkeyHash, error) { return otherHash, nil })

		server.work = testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 2)
		result, err := device.CheckSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Action != SnFleetDeviceActionRefused || result.RefusalCode != SnFleetRefusalColdkeyChanged {
			t.Fatalf("expected mismatch refusal against existing pin, got %+v", result)
		}
		if signer.bindings != 1 {
			t.Fatalf("must not sign generation 2 when check mismatches: signed=%d", signer.bindings)
		}
	})

	t.Run("unreadable check fails closed", func(t *testing.T) {
		store := &testingFleetMemoryStore{}
		work := testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
		work.Consent = testingFleetConsent(t, testingFleetColdkeySeed, testingFleetNetworkId, 1)
		server := &testingFleetServer{store: store, work: work}
		signer := newTestingFleetSigner(t)
		device := newTestingFleetDevice(t, server, signer, store)
		device.SetExpectedColdkey(func() (*SaltedColdkeyHash, error) { return nil, errors.New("corrupt file") })

		result, err := device.CheckSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Action != SnFleetDeviceActionRefused || result.RefusalCode != SnFleetRefusalStateUnreadable || signer.bindings != 0 {
			t.Fatalf("expected fail-closed refusal, got %+v signed=%d", result, signer.bindings)
		}
	})
}

func TestSnFleetDeviceMigratesLegacyPlaintextPinOnLoad(t *testing.T) {
	ctx := context.Background()
	coldkey := testingFleetPublic(t, testingFleetColdkeySeed)
	coldkeyHex := snFleetHex(coldkey[:])
	coldkeySS58, _ := ss58.Encode(coldkey, 42)
	hotkey := testingFleetPublic(t, testingFleetHotkeySeed)

	legacyState := &snFleetDeviceState{
		Schema:            snFleetDeviceStateSchema,
		NetworkId:         testingFleetNetworkId,
		ClientId:          testingFleetClientId,
		Coldkey:           coldkeyHex,
		ConsentGeneration: 1,
		Hotkey:            snFleetHex(hotkey[:]),
		Signed: []*snFleetSignedBinding{{
			Digest:          "0x" + strings.Repeat("aa", 32),
			Generation:      1,
			BindingJson:     "{}",
			HotkeySignature: "0x" + strings.Repeat("bb", 64),
			ClientSignature: "0x" + strings.Repeat("cc", 64),
			Authorization:   testingFleetAuthorization(t, testingFleetColdkeySeed, hotkey, testingFleetNetworkId),
			SignedMillis:    1,
		}},
	}
	raw, err := json.Marshal(legacyState)
	if err != nil {
		t.Fatal(err)
	}
	store := &testingFleetMemoryStore{saved: string(raw)}
	server := &testingFleetServer{store: store, work: &snFleetDeviceWork{NextCheckSeconds: 3600}}
	device := newTestingFleetDevice(t, server, newTestingFleetSigner(t), store)

	if _, err := device.CheckSync(ctx); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(store.saved, coldkeyHex) || strings.Contains(store.saved, coldkeySS58) {
		t.Fatalf("migrated state still contains plaintext coldkey: %s", store.saved)
	}
	migrated := store.state(t)
	if migrated.Coldkey != "" || migrated.ColdkeyHash == nil || !migrated.ColdkeyHash.Match(coldkey) {
		t.Fatalf("legacy pin was not migrated to salted hash: %+v", migrated)
	}
	if migrated.Signed[0].Authorization != nil {
		t.Fatal("legacy saved authorization was not stripped on migration")
	}
}

// Finding 3: a refused consent must stop that response even when a valid binding
// under the old pins accompanies it in the same response.
func TestSnFleetDeviceConsentRefusalStopsCombinedResponse(t *testing.T) {
	ctx := context.Background()
	store := &testingFleetMemoryStore{}
	work1 := testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
	work1.Consent = testingFleetConsent(t, testingFleetColdkeySeed, testingFleetNetworkId, 1)
	server := &testingFleetServer{store: store, work: work1}
	signer := newTestingFleetSigner(t)
	device := newTestingFleetDevice(t, server, signer, store)

	if result, err := device.CheckSync(ctx); err != nil || result.Action != SnFleetDeviceActionSigned {
		t.Fatalf("setup sign failed: %+v %v", result, err)
	}

	// Send a changed coldkey consent alongside a valid generation 2 binding under the old pin.
	combined := testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 2)
	combined.Consent = testingFleetConsent(t, testingFleetOtherColdkeySeed, testingFleetNetworkId, 2)
	server.work = combined

	result, err := device.CheckSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != SnFleetDeviceActionRefused || result.RefusalCode != SnFleetRefusalColdkeyChanged {
		t.Fatalf("expected consent refusal to stop response, got %+v", result)
	}
	if signer.bindings != 1 {
		t.Fatalf("combined response must not sign binding after consent refusal: signed=%d", signer.bindings)
	}
	if len(server.signatures) != 2 || server.signatures[1].Refusal != SnFleetRefusalColdkeyChanged || server.signatures[1].ClientSignature != "" || server.signatures[1].Digest == "" {
		t.Fatalf("combined response must report refusal for offered binding with no signature: %+v", server.signatures)
	}
}

// Finding 4 (small fix): automatic LeaveAgain retries require matching local binding history.
func TestSnFleetDeviceAutomaticLeaveAgainRefusesUnknownHistory(t *testing.T) {
	ctx := context.Background()
	store := &testingFleetMemoryStore{}
	server := &testingFleetServer{
		store:   store,
		binding: &snFleetDeviceBinding{Bound: true, ChainId: 964, Netuid: 25, Coordinator: testingFleetCoordinatorHex(), Generation: 9, ValidFromEpoch: 5, ValidToEpoch: 16, CurrentEpoch: 7},
		work:    &snFleetDeviceWork{NextCheckSeconds: 21600, LeaveAgain: true},
	}
	signer := newTestingFleetSigner(t)
	device := newTestingFleetDevice(t, server, signer, store)

	// Mark left with no signed history.
	if err := func() error {
		state := &snFleetDeviceState{Schema: snFleetDeviceStateSchema, NetworkId: testingFleetNetworkId, ClientId: testingFleetClientId, Left: true}
		raw, _ := json.Marshal(state)
		store.saved = string(raw)
		return nil
	}(); err != nil {
		t.Fatal(err)
	}

	if _, err := device.CheckSync(ctx); err == nil {
		t.Fatal("expected automatic LeaveAgain without matching local binding history to be refused")
	}
	if len(server.leaves) != 0 {
		t.Fatalf("must not send leave when local history is missing: %+v", server.leaves)
	}
}

// Finding 6 (small fix): an older retained binding generation must not be resent
// once a higher generation has been signed.
func TestSnFleetDeviceRefusesOlderCachedGenerationResend(t *testing.T) {
	ctx := context.Background()
	store := &testingFleetMemoryStore{}
	work1 := testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
	work1.Consent = testingFleetConsent(t, testingFleetColdkeySeed, testingFleetNetworkId, 1)
	server := &testingFleetServer{store: store, work: work1}
	signer := newTestingFleetSigner(t)
	device := newTestingFleetDevice(t, server, signer, store)

	if result, err := device.CheckSync(ctx); err != nil || result.Action != SnFleetDeviceActionSigned {
		t.Fatalf("gen 1 sign failed: %+v %v", result, err)
	}
	work2 := testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 2)
	server.work = work2
	if result, err := device.CheckSync(ctx); err != nil || result.Action != SnFleetDeviceActionSigned {
		t.Fatalf("gen 2 sign failed: %+v %v", result, err)
	}

	// Now re-offer the exact gen 1 binding; must be refused as superseded, not resent.
	work1Again := testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
	server.work = work1Again
	result, err := device.CheckSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != SnFleetDeviceActionRefused || result.RefusalCode != SnFleetRefusalGenerationReplayed {
		t.Fatalf("expected generation_replayed for superseded gen 1, got %+v", result)
	}
	if signer.bindings != 2 {
		t.Fatalf("must not re-sign superseded generation: signed=%d", signer.bindings)
	}
}

// Finding 5: HTTP 404 on POST /leave or on GET /binding with saved signed bindings
// must not be treated as success.
func TestSnFleetDeviceLeave404Handling(t *testing.T) {
	ctx := context.Background()
	notFound := &connect.HttpStatusError{StatusCode: http.StatusNotFound}

	t.Run("GET binding 404 with no local signed bindings marks remote unknown", func(t *testing.T) {
		store := &testingFleetMemoryStore{}
		server := &testingFleetServer{bindingErr: notFound}
		device := newTestingFleetDevice(t, server, newTestingFleetSigner(t), store)
		outcome, err := device.LeaveSync(ctx)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if outcome.Left || !outcome.RemoteUnknown {
			t.Fatalf("expected RemoteUnknown=true, Left=false, got %+v", outcome)
		}
		if !store.state(t).Left {
			t.Fatal("local Left flag must still be saved")
		}
	})

	t.Run("GET binding 404 with local signed bindings fails", func(t *testing.T) {
		store := &testingFleetMemoryStore{}
		work := testingFleetWork(t, testingFleetColdkeySeed, testingFleetHotkeySeed, 1)
		work.Consent = testingFleetConsent(t, testingFleetColdkeySeed, testingFleetNetworkId, 1)
		server := &testingFleetServer{store: store, work: work}
		device := newTestingFleetDevice(t, server, newTestingFleetSigner(t), store)
		if _, err := device.CheckSync(ctx); err != nil {
			t.Fatal(err)
		}
		server.bindingErr = notFound
		if _, err := device.LeaveSync(ctx); err == nil {
			t.Fatal("expected error when GET /binding returns 404 with saved signed bindings")
		}
		if !store.state(t).Left {
			t.Fatal("local Left flag must still be saved on failure")
		}
	})

	t.Run("POST leave 404 fails even with no local bindings", func(t *testing.T) {
		store := &testingFleetMemoryStore{}
		server := &testingFleetServer{
			binding:  &snFleetDeviceBinding{Bound: false},
			leaveErr: notFound,
		}
		device := newTestingFleetDevice(t, server, newTestingFleetSigner(t), store)
		if _, err := device.LeaveSync(ctx); err == nil {
			t.Fatal("expected error when POST /leave returns 404 after binding lookup")
		}
	})
}

func TestRedactColdkeyText(t *testing.T) {
	coldkey := testingFleetPublic(t, testingFleetColdkeySeed)
	addr, err := ss58.Encode(coldkey, 42)
	if err != nil {
		t.Fatal(err)
	}
	hexKey := snFleetHex(coldkey[:])
	out := RedactColdkeyText("server rejected " + addr + " and " + hexKey + "\nwith control")
	if strings.Contains(out, addr) || strings.Contains(out, hexKey) || strings.Contains(out, "\n") {
		t.Fatalf("redaction leaked sensitive text: %q", out)
	}
	if !strings.Contains(out, "[redacted-wallet]") || !strings.Contains(out, "[redacted-hex]") {
		t.Fatalf("expected redaction markers in %q", out)
	}
}

func TestSnFleetDeviceConsentRefusalWithoutBindingSendsNothing(t *testing.T) {
	ctx := context.Background()
	store := &testingFleetMemoryStore{}
	work := &snFleetDeviceWork{
		NextCheckSeconds: 3600,
		Consent:          testingFleetConsent(t, testingFleetColdkeySeed, testingFleetNetworkId, 1),
	}
	server := &testingFleetServer{store: store, work: work}
	signer := newTestingFleetSigner(t)
	device := newTestingFleetDevice(t, server, signer, store)

	otherHash, err := HashColdkey(testingFleetPublic(t, testingFleetOtherColdkeySeed))
	if err != nil {
		t.Fatal(err)
	}
	device.SetExpectedColdkey(func() (*SaltedColdkeyHash, error) { return otherHash, nil })

	result, err := device.CheckSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != SnFleetDeviceActionRefused || result.RefusalCode != SnFleetRefusalColdkeyChanged || !result.ExpectedColdkeyMismatch {
		t.Fatalf("expected coldkey mismatch refusal, got %+v", result)
	}
	if signer.bindings != 0 || len(server.signatures) != 0 {
		t.Fatalf("consent refusal with no binding must not sign or send: signed=%d sent=%d", signer.bindings, len(server.signatures))
	}
}

func TestRedactWalletLogTextKeepsPublicHexAndLength(t *testing.T) {
	coldkey := testingFleetPublic(t, testingFleetColdkeySeed)
	addr, err := ss58.Encode(coldkey, 42)
	if err != nil {
		t.Fatal(err)
	}
	hotkeyA := "0x" + strings.Repeat("ab", 32)
	hotkeyB := "0x" + strings.Repeat("cd", 32)
	msg := "The fleet's hotkey changed from " + hotkeyA + " to " + hotkeyB + " wallet " + addr + " " + strings.Repeat("x", 160) + " The reset is: provider fleet reset"
	out := RedactWalletLogText(msg, true)
	if strings.Contains(out, addr) || !strings.Contains(out, "[redacted-wallet]") {
		t.Fatalf("expected SS58 wallet address to be redacted: %q", out)
	}
	if !strings.Contains(out, hotkeyA) || !strings.Contains(out, hotkeyB) {
		t.Fatalf("expected public hotkeys to remain visible: %q", out)
	}
	if !strings.Contains(out, "The reset is: provider fleet reset") {
		t.Fatalf("expected reset hint to survive past 240 runes: %q", out)
	}
}
