package main

// Fixtures for the operators tests, ported from the sn miner's
// operators_fixture_test.go (upstream 4ca8316e) minus the wallet sign-in,
// auth-code and password routes: the v33 operators surface has no sign-in, so
// the synthetic operator here only serves the published list.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/docopt/docopt-go"

	"github.com/urfoundation/sn/crv4"

	"github.com/urnetwork/connect/provider/operatorlist"
)

// operatorTestHome points HOME at an empty directory and clears
// URNETWORK_STATE_DIR, as the other provider tests do, so the state directory
// is the test's own ~/.urnetwork. It returns the home directory.
func operatorTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("URNETWORK_STATE_DIR", "")
	return home
}

// parseOperatorsArgsForTest parses argv against the real usage.
func parseOperatorsArgsForTest(t *testing.T, argv []string) docopt.Opts {
	t.Helper()
	opts, err := docopt.ParseArgs(fmt.Sprintf(mainUsage(), DefaultApiUrl, DefaultConnectUrl), argv, "synthetic")
	if err != nil {
		t.Fatalf("parse %v: %v", argv, err)
	}
	return opts
}

// A synthetic operator that serves the published list and, when it holds a
// hotkey, the wallet sign-in with challenges bound to the operator the request
// names.
type testOperatorListServer struct {
	server *httptest.Server
	// accepted by the wallet sign-in; nil refuses every sign-in
	hotkey *crv4.Keypair

	stateLock  sync.Mutex
	listYaml   string
	listOnline bool
	// single-use: false until a signature consumes it
	challenges map[string]bool
	network    string
	// the operator each challenge request named
	challengeOperators []string
}

func newTestOperatorListServer(t *testing.T) *testOperatorListServer {
	t.Helper()
	self := &testOperatorListServer{listOnline: true, challenges: map[string]bool{}}
	self.server = httptest.NewServer(self)
	t.Cleanup(self.server.Close)
	return self
}

// The operator itself, as a list entry; plaintext urls are listed only
// because the host is loopback.
func (self *testOperatorListServer) operator(domain string) operatorlist.Operator {
	return operatorlist.Operator{
		Domain:     domain,
		ApiUrl:     self.server.URL,
		ConnectUrl: "ws" + strings.TrimPrefix(self.server.URL, "http"),
	}
}

func (self *testOperatorListServer) listUrl() string {
	return self.server.URL + "/operators.yml"
}

// Serves operators as the published list and returns its digest.
func (self *testOperatorListServer) setList(t *testing.T, operators ...operatorlist.Operator) string {
	t.Helper()
	raw := testOperatorListYaml(t, operators...)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.listYaml = raw
	sum := sha256.Sum256([]byte(raw))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// The serial of the list served now.
func (self *testOperatorListServer) servedSerial(t *testing.T) uint64 {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	_, signature, err := operatorlist.ParseSigned([]byte(self.listYaml))
	if err != nil || signature == nil {
		t.Fatalf("the served list is not signed: %v", err)
	}
	return signature.Serial
}

// Serves these exact bytes as the published list.
func (self *testOperatorListServer) setListRaw(raw string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.listYaml = raw
}

func (self *testOperatorListServer) requestedChallengeOperators() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]string(nil), self.challengeOperators...)
}

func (self *testOperatorListServer) setListOnline(online bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.listOnline = online
}

func (self *testOperatorListServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if request.URL.Path == "/operators.yml" {
		if !self.listOnline || self.listYaml == "" {
			http.Error(writer, "503 synthetic outage", http.StatusServiceUnavailable)
			return
		}
		writer.Header().Set("Content-Type", "application/yaml")
		_, _ = writer.Write([]byte(self.listYaml))
		return
	}
	self.serveWalletAuth(writer, request)
}

// The wallet sign-in routes hotkeyauth uses, with a challenge bound to the
// operator the request names.
func (self *testOperatorListServer) serveWalletAuth(writer http.ResponseWriter, request *http.Request) {
	var body struct {
		Operator   string `json:"operator"`
		WalletAuth *struct {
			WalletAddress   string `json:"wallet_address"`
			WalletSignature string `json:"wallet_signature"`
			WalletMessage   string `json:"wallet_message"`
		} `json:"wallet_auth"`
		NetworkName string `json:"network_name"`
	}
	if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
		http.Error(writer, "400 bad json", http.StatusBadRequest)
		return
	}
	answer := func(status int, value any) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(status)
		_ = json.NewEncoder(writer).Encode(value)
	}
	// consumes the challenge, then checks the hotkey signed it in the
	// <Bytes> wrapper, as the operator does
	signedIn := func() bool {
		auth := body.WalletAuth
		if self.hotkey == nil || auth == nil || auth.WalletAddress != self.hotkey.Address() {
			return false
		}
		lines := strings.Split(auth.WalletMessage, "\n")
		if len(lines) != 3 {
			return false
		}
		challenge := strings.TrimPrefix(lines[1], "Challenge: ")
		if used, ok := self.challenges[challenge]; !ok || used {
			return false
		}
		self.challenges[challenge] = true
		signature, err := hex.DecodeString(strings.TrimPrefix(auth.WalletSignature, "0x"))
		return err == nil && self.hotkey.Verify([]byte("<Bytes>"+auth.WalletMessage+"</Bytes>"), signature)
	}
	switch request.URL.Path {
	case "/auth/wallet-challenge":
		self.challengeOperators = append(self.challengeOperators, body.Operator)
		domain := body.Operator
		if !operatorlist.ValidDomain(domain) {
			domain = "operator.example"
		}
		challenge := fmt.Sprintf("SyntheticChallenge%04d for %s", len(self.challenges), domain)
		self.challenges[challenge] = false
		answer(http.StatusOK, map[string]any{"message_template": fmt.Sprintf("Sign in to URnetwork\nChallenge: %s\nTimestamp: %d", challenge, 1791244800)})
	case "/auth/login":
		if !signedIn() {
			answer(http.StatusOK, map[string]any{"error": map[string]any{"message": "invalid wallet sign-in"}})
			return
		}
		answer(http.StatusOK, map[string]any{"network": map[string]any{"by_jwt": "jwt:" + self.network}})
	case "/auth/network-create":
		if !signedIn() {
			answer(http.StatusUnauthorized, map[string]any{"error": map[string]any{"message": "invalid wallet sign-in"}})
			return
		}
		self.network = body.NetworkName
		answer(http.StatusOK, map[string]any{"network": map[string]any{"by_jwt": "jwt:" + self.network, "network_name": self.network}})
	default:
		http.NotFound(writer, request)
	}
}

// A hotkey and a seed file that loads back as it, 64 hex characters.
func testOperatorHotkeyAndSeedFile(t *testing.T, fill byte) (*crv4.Keypair, string) {
	t.Helper()
	seed := bytes.Repeat([]byte{fill}, 32)
	var fixed [32]byte
	copy(fixed[:], seed)
	hotkey, err := crv4.KeypairFromSeed(fixed)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "hotkey.seed")
	if err := os.WriteFile(path, []byte(hex.EncodeToString(seed)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return hotkey, path
}

// Synthetic operators under .example, with the urls the published list
// would carry.
func testListedOperator(domain string) operatorlist.Operator {
	return operatorlist.Operator{Domain: domain, ApiUrl: "https://api." + domain, ConnectUrl: "wss://connect." + domain}
}

// A valid published list, signed at a later serial than any before it, so
// every fixture passes the client's own checks.
func testOperatorListYaml(t *testing.T, operators ...operatorlist.Operator) string {
	t.Helper()
	signed, _ := signOperatorTestList(t, testUnsignedOperatorListYaml(t, operators...))
	return signed
}

// The list as published before lists were signed.
func testUnsignedOperatorListYaml(t *testing.T, operators ...operatorlist.Operator) string {
	t.Helper()
	var raw strings.Builder
	raw.WriteString("schema: " + operatorlist.Schema + "\noperators:\n")
	for _, operator := range operators {
		fmt.Fprintf(&raw, "  - domain: %s\n    api_url: %s\n    connect_url: %s\n", operator.Domain, operator.ApiUrl, operator.ConnectUrl)
	}
	if _, err := operatorlist.Parse([]byte(raw.String())); err != nil {
		t.Fatal(err)
	}
	return raw.String()
}

// writeOperatorJwt writes one operator's jwt the way the operator would:
// owner-only, under the operator's state directory.
func writeOperatorJwt(t *testing.T, base string, domain string, token string) {
	t.Helper()
	path := operatorJwtPath(base, domain)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
}

func mustReadOperatorFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
