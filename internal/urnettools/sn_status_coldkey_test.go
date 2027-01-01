package urnettools

// The coldkey sn-status shows: the wallet consent is what the server pays, so
// it outranks the local file and the previous claim. These tests drive
// FetchSnStatus with a mock platform; no network.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfoundation/sn/ss58"
	"github.com/urnetwork/connect"
)

const (
	// the sr25519 dev accounts //Alice and //Bob
	snStatusConsentAlice = "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY"
	snStatusConsentBob   = "5FHneW46xGXgs5mUiveU4sbTyGBzmstUspZC92UhjJM694ty"
)

// coldkeyStatusMock answers ranking and epoch, and fails the claim, which the
// status drops silently, so no coldkey comes from it.
func coldkeyStatusMock() *mockSnStatusAPI {
	return &mockSnStatusAPI{
		ranking: &connect.NetworkRankingResult{
			NetworkRanking: &connect.NetworkRanking{LeaderboardRank: 7, NetMibCount: 1024, LeaderboardPublic: true},
		},
		epoch: &connect.SnEpochResult{Epoch: 50},
	}
}

func coldkeyStatusWallets(wallets ...*connect.SnWalletEntry) *connect.SnGetWalletResult {
	return &connect.SnGetWalletResult{Wallets: wallets}
}

// coldkeyStatusFetch runs FetchSnStatus against the mock for a provider whose
// state dir is dir.
func coldkeyStatusFetch(t *testing.T, dir string, mock *mockSnStatusAPI) *SnStatusInfo {
	t.Helper()
	origAPI := newSnStatusAPI
	newSnStatusAPI = func(_ context.Context, _ string, _ string, _ string) snStatusAPI { return mock }
	t.Cleanup(func() { newSnStatusAPI = origAPI })
	info, err := FetchSnStatus(Provider{Unit: "test.service", StateDir: dir})
	if err != nil {
		t.Fatalf("FetchSnStatus: %v", err)
	}
	return info
}

func coldkeyStatusDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "jwt"), []byte("test-jwt"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "api_url"), []byte("http://unused"), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestFetchSnStatusColdkeyFromConsentInEffect(t *testing.T) {
	mock := coldkeyStatusMock()
	mock.wallet = coldkeyStatusWallets(&connect.SnWalletEntry{
		ColdkeySs58: snStatusConsentAlice, ConsentScope: "network",
		FromEpoch: 40, ThroughEpoch: 60,
	})
	info := coldkeyStatusFetch(t, coldkeyStatusDir(t), mock)

	if info.ColdkeySs58 != snStatusConsentAlice {
		t.Fatalf("coldkey = %q, want the consent coldkey %q", info.ColdkeySs58, snStatusConsentAlice)
	}
	if info.ColdkeyHex == "" {
		t.Fatal("the consent coldkey was shown without its hex form")
	}
	if info.ColdkeySource != "consent" {
		t.Fatalf("coldkey source = %q, want consent", info.ColdkeySource)
	}
	for _, want := range []string{"network consent", "epochs 40 through 60", "in effect for epoch 50"} {
		if !strings.Contains(info.ColdkeyNote, want) {
			t.Fatalf("coldkey note lacks %q: %q", want, info.ColdkeyNote)
		}
	}
	if text := captureSnStatusRender(t, info); !strings.Contains(text, "Coldkey source:") {
		t.Fatalf("banner does not name the coldkey source:\n%s", text)
	}
}

func TestFetchSnStatusColdkeyFromConsentFutureEpoch(t *testing.T) {
	mock := coldkeyStatusMock()
	mock.wallet = coldkeyStatusWallets(&connect.SnWalletEntry{
		ColdkeySs58: snStatusConsentAlice, ConsentScope: "provider",
		FromEpoch: 60, ThroughEpoch: 70,
	})
	info := coldkeyStatusFetch(t, coldkeyStatusDir(t), mock)

	if info.ColdkeySs58 != snStatusConsentAlice {
		t.Fatalf("a consent that starts later was dropped: %q", info.ColdkeySs58)
	}
	if info.ColdkeySource != "consent" {
		t.Fatalf("coldkey source = %q, want consent", info.ColdkeySource)
	}
	for _, want := range []string{"provider consent", "epochs 60 through 70", "not in effect for epoch 50"} {
		if !strings.Contains(info.ColdkeyNote, want) {
			t.Fatalf("coldkey note lacks %q: %q", want, info.ColdkeyNote)
		}
	}
}

func TestFetchSnStatusColdkeyLoginProofOnly(t *testing.T) {
	mock := coldkeyStatusMock()
	mock.wallet = coldkeyStatusWallets(&connect.SnWalletEntry{ColdkeySs58: snStatusConsentAlice})
	info := coldkeyStatusFetch(t, coldkeyStatusDir(t), mock)

	if info.ColdkeySs58 != snStatusConsentAlice {
		t.Fatalf("a login-proof wallet was not shown: %q", info.ColdkeySs58)
	}
	if info.ColdkeySource != "login-proof" {
		t.Fatalf("coldkey source = %q, want login-proof", info.ColdkeySource)
	}
	if info.ColdkeyNote != "login-proof, not paid" {
		t.Fatalf("a login-proof wallet was not labelled: %q", info.ColdkeyNote)
	}
}

// A login-proof wallet is the last resort: a claim coldkey is what paid.
func TestFetchSnStatusColdkeyLoginProofDoesNotOutrankClaim(t *testing.T) {
	claimPubkey, err := ss58.DecodeWithPrefix(snStatusConsentBob, ss58.BittensorPrefix)
	if err != nil {
		t.Fatal(err)
	}
	mock := coldkeyStatusMock()
	mock.claim = &connect.SnPoolClaimResult{Epoch: 49, Coldkey: claimPubkey[:], ShareBps: 250}
	mock.wallet = coldkeyStatusWallets(&connect.SnWalletEntry{ColdkeySs58: snStatusConsentAlice})
	info := coldkeyStatusFetch(t, coldkeyStatusDir(t), mock)

	if info.ColdkeySs58 != snStatusConsentBob {
		t.Fatalf("coldkey = %q, want the claim coldkey %q", info.ColdkeySs58, snStatusConsentBob)
	}
	if info.ColdkeySource != "claim" {
		t.Fatalf("coldkey source = %q, want claim", info.ColdkeySource)
	}
}

// A consent outranks the local file: the server pays the consent, not a pin
// left in the state dir.
func TestFetchSnStatusColdkeyConsentOutranksLocalFile(t *testing.T) {
	dir := coldkeyStatusDir(t)
	if err := os.WriteFile(filepath.Join(dir, "coldkey"), []byte(snStatusConsentBob+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mock := coldkeyStatusMock()
	mock.wallet = coldkeyStatusWallets(&connect.SnWalletEntry{
		ColdkeySs58: snStatusConsentAlice, ConsentScope: "network",
		FromEpoch: 10, ThroughEpoch: 0,
	})
	info := coldkeyStatusFetch(t, dir, mock)

	if info.ColdkeySs58 != snStatusConsentAlice {
		t.Fatalf("coldkey = %q, want the consent coldkey %q", info.ColdkeySs58, snStatusConsentAlice)
	}
	if info.ColdkeySource != "consent" {
		t.Fatalf("coldkey source = %q, want consent", info.ColdkeySource)
	}
	if !strings.Contains(info.ColdkeyNote, "from epoch 10") {
		t.Fatalf("an open-ended consent lost its epochs: %q", info.ColdkeyNote)
	}
}

// Without a consent the local file is still used, as before.
func TestFetchSnStatusColdkeyLocalFileKeptWithoutConsent(t *testing.T) {
	dir := coldkeyStatusDir(t)
	if err := os.WriteFile(filepath.Join(dir, "coldkey"), []byte(snStatusConsentBob+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := coldkeyStatusFetch(t, dir, coldkeyStatusMock())

	if info.ColdkeySs58 != snStatusConsentBob {
		t.Fatalf("coldkey = %q, want the file coldkey %q", info.ColdkeySs58, snStatusConsentBob)
	}
	if info.ColdkeySource != "file" {
		t.Fatalf("coldkey source = %q, want file", info.ColdkeySource)
	}
}

// No consent and no wallet: the old text stays, with the sign hint.
func TestFetchSnStatusColdkeyNotConfiguredHint(t *testing.T) {
	info := coldkeyStatusFetch(t, coldkeyStatusDir(t), coldkeyStatusMock())

	if info.ColdkeySs58 != "" || info.ColdkeySource != "" {
		t.Fatalf("a coldkey appeared from nowhere: %+v", info)
	}
	text := captureSnStatusRender(t, info)
	if !strings.Contains(text, "Not configured") {
		t.Fatalf("the Not configured text was lost:\n%s", text)
	}
	if !strings.Contains(text, "provider wallet sign <coldkey_ss58>") {
		t.Fatalf("the hint does not name the sign command:\n%s", text)
	}
	if strings.Contains(text, "wallet set <coldkey>") {
		t.Fatalf("the retired set hint is still printed:\n%s", text)
	}
}

// A wallet read error is shown, and it never fails the whole status read.
func TestFetchSnStatusColdkeyWalletErrorIsShown(t *testing.T) {
	mock := coldkeyStatusMock()
	useMock := func(m *mockSnStatusAPI) *SnStatusInfo {
		origAPI := newSnStatusAPI
		newSnStatusAPI = func(_ context.Context, _ string, _ string, _ string) snStatusAPI { return m }
		t.Cleanup(func() { newSnStatusAPI = origAPI })
		info, err := FetchSnStatus(Provider{Unit: "test.service", StateDir: coldkeyStatusDir(t)})
		if err != nil {
			t.Fatalf("a wallet failure failed the whole read: %v", err)
		}
		return info
	}

	// the mock answers a nil wallet with an error
	info := useMock(mock)
	if info.WalletConsentUnavailable == "" {
		t.Fatal("the wallet failure was hidden")
	}
	if info.Error != "" {
		t.Fatalf("the wallet failure fed the ranking/epoch error tally: %q", info.Error)
	}
	if text := captureSnStatusRender(t, info); !strings.Contains(text, "unavailable") {
		t.Fatalf("the wallet warning is missing from the banner:\n%s", text)
	}

	// the platform's own refusal is shown too, not swallowed
	mock = coldkeyStatusMock()
	var refused connect.SnGetWalletResult
	if err := json.Unmarshal([]byte(`{"error":{"message":"wallet denied"}}`), &refused); err != nil {
		t.Fatal(err)
	}
	mock.wallet = &refused
	info = useMock(mock)
	if !strings.Contains(info.WalletConsentUnavailable, "wallet denied") {
		t.Fatalf("the platform refusal was hidden: %q", info.WalletConsentUnavailable)
	}
}

// With both core reads failing, the wallet is not queried at all: the answer
// could not be shown either.
func TestFetchSnStatusColdkeyNoWalletReadOnTotalFailure(t *testing.T) {
	mock := &mockSnStatusAPI{}
	origAPI := newSnStatusAPI
	newSnStatusAPI = func(_ context.Context, _ string, _ string, _ string) snStatusAPI { return mock }
	t.Cleanup(func() { newSnStatusAPI = origAPI })

	info, err := FetchSnStatus(Provider{Unit: "test.service", StateDir: coldkeyStatusDir(t)})
	if err == nil {
		t.Fatal("expected the all-failed error")
	}
	if mock.walletCalls != 0 {
		t.Fatalf("the wallet was queried on a total failure: %d calls", mock.walletCalls)
	}
	if info.ColdkeySource != "" {
		t.Fatalf("a coldkey source appeared on a total failure: %q", info.ColdkeySource)
	}
}

func TestSnPayeeAtPicksTheConsentInEffect(t *testing.T) {
	result := coldkeyStatusWallets(
		// a newer consent that does not cover epoch 50
		&connect.SnWalletEntry{ColdkeySs58: snStatusConsentBob, ConsentScope: "provider", FromEpoch: 60, ThroughEpoch: 70},
		// the consent that pays epoch 50
		&connect.SnWalletEntry{ColdkeySs58: snStatusConsentAlice, ConsentScope: "network", FromEpoch: 10, ThroughEpoch: 60},
	)
	payee := SnPayeeAt(result, 50, true)
	if payee == nil {
		t.Fatal("no payee")
	}
	if payee.ColdkeySs58 != snStatusConsentAlice || !payee.InEffect {
		t.Fatalf("payee = %+v, want the in-effect consent", payee)
	}
	if payee.Describe() != "network consent, epochs 10 through 60, in effect for epoch 50" {
		t.Fatalf("describe = %q", payee.Describe())
	}
}

func TestSnPayeeAtNewestConsentWhenNoneCoversTheEpoch(t *testing.T) {
	result := coldkeyStatusWallets(
		&connect.SnWalletEntry{ColdkeySs58: snStatusConsentAlice, ConsentScope: "provider", FromEpoch: 10, ThroughEpoch: 40},
		&connect.SnWalletEntry{ColdkeySs58: snStatusConsentBob, ConsentScope: "provider", FromEpoch: 60, ThroughEpoch: 70},
	)
	payee := SnPayeeAt(result, 50, true)
	if payee == nil || payee.ColdkeySs58 != snStatusConsentBob || payee.InEffect {
		t.Fatalf("payee = %+v, want the newer consent, not in effect", payee)
	}
}

func TestSnPayeeAtUnknownEpochIsNeverInEffect(t *testing.T) {
	result := coldkeyStatusWallets(&connect.SnWalletEntry{
		ColdkeySs58: snStatusConsentAlice, ConsentScope: "network", FromEpoch: 10, ThroughEpoch: 60,
	})
	payee := SnPayeeAt(result, 0, false)
	if payee == nil || payee.InEffect {
		t.Fatalf("payee = %+v, an unknown epoch must not be presented as settled", payee)
	}
	if !strings.Contains(payee.Describe(), "current epoch unknown") {
		t.Fatalf("describe = %q", payee.Describe())
	}
}

// The network-level entry wins a tie at the same start epoch.
func TestSnPayeeAtPrefersTheNetworkLevelEntry(t *testing.T) {
	result := coldkeyStatusWallets(
		&connect.SnWalletEntry{ColdkeySs58: snStatusConsentBob, ClientId: "c1", ConsentScope: "provider", FromEpoch: 10, ThroughEpoch: 60},
		&connect.SnWalletEntry{ColdkeySs58: snStatusConsentAlice, ConsentScope: "network", FromEpoch: 10, ThroughEpoch: 60},
	)
	payee := SnPayeeAt(result, 50, true)
	if payee == nil || payee.ColdkeySs58 != snStatusConsentAlice {
		t.Fatalf("payee = %+v, want the network-level consent", payee)
	}
}

func TestSnPayeeAtEmptyAndNil(t *testing.T) {
	if payee := SnPayeeAt(nil, 10, true); payee != nil {
		t.Fatalf("nil result produced a payee: %+v", payee)
	}
	if payee := SnPayeeAt(&connect.SnGetWalletResult{}, 10, true); payee != nil {
		t.Fatalf("an empty result produced a payee: %+v", payee)
	}
	// the single-wallet form is read too
	payee := SnPayeeAt(&connect.SnGetWalletResult{Wallet: &connect.SnWalletEntry{ColdkeySs58: snStatusConsentBob}}, 10, true)
	if payee == nil || payee.Kind != SnPayeeKindLoginProof {
		t.Fatalf("the single wallet was not read as a login proof: %+v", payee)
	}
}
