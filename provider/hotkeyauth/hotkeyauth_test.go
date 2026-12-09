package hotkeyauth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	schnorrkel "github.com/ChainSafe/go-schnorrkel"

	"github.com/urfoundation/sn/crv4"
	"github.com/urfoundation/sn/ss58"
	"github.com/urnetwork/connect/provider/operatorlist"
)

// The domain the test operator serves under, as the operator list names it.
const testDomain = "operator-one.example"

// Serves the operator's wallet sign-in with the same challenge format and
// checks as the server: single-use challenges bound to the operator's domain,
// refused when they name another operator, and sr25519 in the substrate
// context over the raw or the <Bytes>-wrapped message.
type testOperator struct {
	stateLock sync.Mutex
	// the operator's own domain
	domain string
	// issue challenges in the form from before bound challenges
	unbound bool
	// issue challenges naming this operator instead: one passed on from it
	passOnFrom string
	// the operator each challenge request named
	requested  []string
	challenges map[string]bool
	// wallet address to network name
	networks map[string]string
	taken    map[string]bool
	// set to make every challenge something other than a sign-in challenge
	hostileChallenge string
	// the wallet already has a network the next time a create arrives
	createRace bool
	signedRaw  int
	signedWrap int
	logins     int
}

func newTestOperator() *testOperator {
	return &testOperator{domain: testDomain, challenges: map[string]bool{}, networks: map[string]string{}, taken: map[string]bool{}}
}

// Reaches the test server whatever host a url names, so a test can use the
// names a real operator serves under.
func testClient(server *httptest.Server) *http.Client {
	address := server.Listener.Addr().String()
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}}}
}

// The operator's api, under its own domain.
func testSettings(server *httptest.Server, hotkey *crv4.Keypair) Settings {
	return Settings{ApiUrl: "http://api." + testDomain, Hotkey: hotkey, Client: testClient(server)}
}

func (self *testOperator) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var body struct {
		WalletAddress string      `json:"wallet_address"`
		Blockchain    string      `json:"blockchain"`
		Operator      string      `json:"operator"`
		WalletAuth    *walletAuth `json:"wallet_auth"`
		NetworkName   string      `json:"network_name"`
		Terms         bool        `json:"terms"`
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
	switch request.URL.Path {
	case "/auth/wallet-challenge":
		if body.Blockchain != Blockchain {
			answer(http.StatusOK, map[string]any{"error": map[string]any{"message": "unsupported blockchain"}})
			return
		}
		self.requested = append(self.requested, body.Operator)
		// as the server: a named domain must be this operator's; an address
		// or a loopback name says nothing, and the challenge names this domain
		if operatorlist.ValidDomain(body.Operator) && !operatorlist.HostInDomain(body.Operator, self.domain) {
			answer(http.StatusOK, map[string]any{"error": map[string]any{"message": "400 this operator is " + self.domain}})
			return
		}
		value := make([]byte, 32)
		_, _ = rand.Read(value)
		challenge := base64.StdEncoding.EncodeToString(value)
		switch {
		case self.unbound:
		case self.passOnFrom != "":
			challenge += " for " + self.passOnFrom
		default:
			challenge += " for " + self.domain
		}
		self.challenges[challenge] = false
		message := fmt.Sprintf("Sign in to URnetwork\nChallenge: %s\nTimestamp: %d", challenge, 1791244800)
		if self.hostileChallenge != "" {
			message = self.hostileChallenge
		}
		answer(http.StatusOK, map[string]any{"challenge": challenge, "timestamp": 1791244800, "expires_in": 300, "message_template": message})
	case "/auth/login":
		self.logins++
		if err := self.use(body.WalletAuth); err != nil {
			answer(http.StatusOK, map[string]any{"error": map[string]any{"message": err.Error()}})
			return
		}
		if name, ok := self.networks[body.WalletAuth.WalletAddress]; ok {
			answer(http.StatusOK, map[string]any{"network": map[string]any{"by_jwt": "jwt:" + name}})
			return
		}
		answer(http.StatusOK, map[string]any{"wallet_auth": body.WalletAuth})
	case "/auth/network-create":
		if !body.Terms {
			answer(http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "terms"}})
			return
		}
		if self.taken[body.NetworkName] {
			answer(http.StatusConflict, map[string]any{"error": map[string]any{"message": "Network name not available."}})
			return
		}
		if err := self.use(body.WalletAuth); err != nil {
			answer(http.StatusUnauthorized, map[string]any{"error": map[string]any{"message": err.Error()}})
			return
		}
		if self.createRace {
			self.createRace = false
			self.networks[body.WalletAuth.WalletAddress] = body.NetworkName + "-raced"
		}
		if _, ok := self.networks[body.WalletAuth.WalletAddress]; ok {
			answer(http.StatusConflict, map[string]any{"error": map[string]any{"message": "user exists"}})
			return
		}
		self.networks[body.WalletAuth.WalletAddress] = body.NetworkName
		self.taken[body.NetworkName] = true
		answer(http.StatusOK, map[string]any{"network": map[string]any{"by_jwt": "jwt:" + body.NetworkName, "network_name": body.NetworkName}})
	default:
		http.NotFound(writer, request)
	}
}

// Consumes the challenge and verifies the signature as the operator does.
func (self *testOperator) use(auth *walletAuth) error {
	if auth == nil || auth.Blockchain != Blockchain {
		return errors.New("401 wallet auth")
	}
	lines := strings.Split(auth.WalletMessage, "\n")
	if len(lines) != 3 {
		return errors.New("400 invalid message format")
	}
	challenge := strings.TrimPrefix(lines[1], "Challenge: ")
	if _, operator, bound := strings.Cut(challenge, " for "); bound && operator != self.domain {
		return errors.New("400 challenge operator mismatch")
	}
	used, ok := self.challenges[challenge]
	if !ok || used {
		return errors.New("401 invalid wallet challenge")
	}
	self.challenges[challenge] = true
	publicKey, err := ss58.DecodeWithPrefix(auth.WalletAddress, ss58.BittensorPrefix)
	if err != nil {
		return err
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(auth.WalletSignature, "0x"))
	if err != nil || len(raw) != 64 {
		return errors.New("400 invalid signature encoding")
	}
	public := &schnorrkel.PublicKey{}
	if err := public.Decode(publicKey); err != nil {
		return err
	}
	signature := &schnorrkel.Signature{}
	if err := signature.Decode([64]byte(raw)); err != nil {
		return err
	}
	verify := func(message string) bool {
		ok, err := public.Verify(signature, schnorrkel.NewSigningContext([]byte("substrate"), []byte(message)))
		return err == nil && ok
	}
	switch {
	case verify("<Bytes>" + auth.WalletMessage + "</Bytes>"):
		self.signedWrap++
	case verify(auth.WalletMessage):
		self.signedRaw++
	default:
		return errors.New("401 invalid signature")
	}
	return nil
}

func testHotkey(t *testing.T, fill byte) *crv4.Keypair {
	t.Helper()
	var seed [32]byte
	for i := range seed {
		seed[i] = fill
	}
	hotkey, err := crv4.KeypairFromSeed(seed)
	if err != nil {
		t.Fatal(err)
	}
	return hotkey
}

func TestSignInCreatesTheNetworkOnceAndThenLogsIn(t *testing.T) {
	operator := newTestOperator()
	server := httptest.NewServer(operator)
	defer server.Close()
	hotkey := testHotkey(t, 7)
	settings := testSettings(server, hotkey)
	settings.ApiUrl += "/"
	created, err := SignIn(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	name := NetworkName(hotkey.PublicKey())
	if !created.Created || created.ByJwt != "jwt:"+name {
		t.Fatalf("first sign-in did not create the hotkey's network: %+v", created)
	}
	again, err := SignIn(t.Context(), testSettings(server, hotkey))
	if err != nil {
		t.Fatal(err)
	}
	if again.Created || again.ByJwt != created.ByJwt {
		t.Fatalf("second sign-in did not log in to the same network: %+v", again)
	}
	// login and create at the first sign-in, login at the second
	if operator.signedRaw != 0 || operator.signedWrap != 3 {
		t.Fatalf("challenges were not all signed in the <Bytes> wrapper: raw %d wrapped %d", operator.signedRaw, operator.signedWrap)
	}
}

func TestSignInTriesTheNextNameWhenANameIsTaken(t *testing.T) {
	operator := newTestOperator()
	hotkey := testHotkey(t, 9)
	name := NetworkName(hotkey.PublicKey())
	operator.taken[name] = true
	operator.taken[name+"-2"] = true
	server := httptest.NewServer(operator)
	defer server.Close()
	network, err := SignIn(t.Context(), testSettings(server, hotkey))
	if err != nil {
		t.Fatal(err)
	}
	if !network.Created || network.ByJwt != "jwt:"+name+"-3" {
		t.Fatalf("taken names were not skipped: %+v", network)
	}
}

func TestSignInLogsInAfterAConcurrentCreate(t *testing.T) {
	operator := newTestOperator()
	operator.createRace = true
	server := httptest.NewServer(operator)
	defer server.Close()
	hotkey := testHotkey(t, 11)
	settings := testSettings(server, hotkey)
	settings.NetworkName = "miner-one"
	network, err := SignIn(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	if network.Created || network.ByJwt != "jwt:miner-one-raced" {
		t.Fatalf("raced create did not resolve to the existing network: %+v", network)
	}
}

func TestSignInNeverSignsAnotherStatement(t *testing.T) {
	for _, hostile := range []string{
		"Approve URnetwork hotkey wallet mapping\n{}",
		"Sign in to URnetwork\nChallenge: c2hvcnQ=\nTimestamp: 1",
		"Sign in to URnetwork\nChallenge: AAAAAAAAAAAAAAAAAAAAAAAA\nTimestamp: 01",
		"Sign in to URnetwork\nChallenge: AAAAAAAAAAAAAAAAAAAAAAAA\nTimestamp: 1\n",
		"Sign in to URnetwork\nChallenge: AAAA AAAAAAAAAAAAAAAAAAAA\nTimestamp: 1",
		"Sign in to URnetwork\nChallenge: AAAAAAAAAAAAAAAAAAAAAAAA for operator-one.example\nTimestamp: 1\nOperator: x",
		"Sign in to URnetwork\nChallenge: AAAAAAAAAAAAAAAAAAAAAAAA for Operator-One.example\nTimestamp: 1",
		"Sign in to URnetwork\nChallenge: AAAAAAAAAAAAAAAAAAAAAAAA for operator-one.example for x\nTimestamp: 1",
		"Sign in to URnetwork\nChallenge: AAAAAAAAAAAAAAAAAAAAAAAA for \nTimestamp: 1",
		"\x07\x00\x01",
	} {
		operator := newTestOperator()
		operator.hostileChallenge = hostile
		server := httptest.NewServer(operator)
		_, err := SignIn(t.Context(), testSettings(server, testHotkey(t, 13)))
		server.Close()
		if !errors.Is(err, ErrRefused) || operator.logins != 0 {
			t.Errorf("hostile challenge %q was signed or submitted: %v", hostile, err)
		}
	}
}

func TestSignInReportsTheOperatorRefusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Error(writer, "429 too many wallet challenges", http.StatusTooManyRequests)
	}))
	defer server.Close()
	_, err := SignIn(t.Context(), testSettings(server, testHotkey(t, 15)))
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "429") {
		t.Fatalf("operator refusal not reported: %v", err)
	}
}

func TestNetworkNameFollowsTheOperatorNameRules(t *testing.T) {
	name := NetworkName(testHotkey(t, 17).PublicKey())
	if len(name) < 5 || len(name) > 50 || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		t.Fatalf("network name %q breaks the operator name rules", name)
	}
	if other := NetworkName(testHotkey(t, 19).PublicKey()); other == name {
		t.Fatal("two hotkeys share a network name")
	}
}

// An operator from before bound challenges, or anyone answering at an
// operator's address, issues a challenge that names no operator. A signature
// over it would sign in at any operator that accepts it, so it is never made.
func TestSignInRefusesAChallengeThatNamesNoOperator(t *testing.T) {
	operator := newTestOperator()
	operator.unbound = true
	server := httptest.NewServer(operator)
	defer server.Close()
	_, err := SignIn(t.Context(), Settings{ApiUrl: "http://api." + testDomain, Hotkey: testHotkey(t, 21), Client: testClient(server)})
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "names no operator") || operator.logins != 0 {
		t.Fatalf("a challenge naming no operator was signed or submitted: %v (logins %d)", err, operator.logins)
	}
}

// An operator that passes on another operator's challenge gets no signature:
// the challenge names the other operator, so the hotkey would be signing in
// there.
func TestSignInRefusesAChallengeForAnotherOperator(t *testing.T) {
	for _, settings := range []func(*httptest.Server, *crv4.Keypair) Settings{
		// a configured api url with no list entry
		func(server *httptest.Server, hotkey *crv4.Keypair) Settings {
			return Settings{ApiUrl: "http://api.relay.example", Hotkey: hotkey, Client: testClient(server)}
		},
		// a listed operator
		func(server *httptest.Server, hotkey *crv4.Keypair) Settings {
			return Settings{ApiUrl: "http://api.relay.example", Operator: "relay.example", Hotkey: hotkey, Client: testClient(server)}
		},
		// a local operator, named by its list entry
		func(server *httptest.Server, hotkey *crv4.Keypair) Settings {
			return Settings{ApiUrl: server.URL, Operator: "relay.example", Hotkey: hotkey}
		},
	} {
		operator := newTestOperator()
		operator.domain = "relay.example"
		operator.passOnFrom = testDomain
		server := httptest.NewServer(operator)
		_, err := SignIn(t.Context(), settings(server, testHotkey(t, 23)))
		server.Close()
		if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "for the operator "+testDomain) || operator.logins != 0 {
			t.Errorf("another operator's challenge was signed or submitted: %v (logins %d)", err, operator.logins)
		}
	}
}

// The request names the operator the sign-in is for: its listed domain, or
// the api host when there is no list entry. Both sign in.
func TestSignInNamesTheOperatorItSignsInTo(t *testing.T) {
	operator := newTestOperator()
	server := httptest.NewServer(operator)
	defer server.Close()
	hotkey := testHotkey(t, 25)
	listed := testSettings(server, hotkey)
	listed.Operator = testDomain
	local := Settings{ApiUrl: server.URL, Operator: testDomain, Hotkey: hotkey}
	for _, settings := range []Settings{testSettings(server, hotkey), listed, local} {
		if _, err := SignIn(t.Context(), settings); err != nil {
			t.Fatalf("%+v: %v", settings, err)
		}
	}
	// a login and a create at the first sign-in, then a login each
	if want := []string{"api." + testDomain, "api." + testDomain, testDomain, testDomain}; strings.Join(operator.requested, " ") != strings.Join(want, " ") {
		t.Fatalf("challenge requests named %q, want %q", operator.requested, want)
	}
}

// What cannot be bound is refused before any request: a domain that is no DNS
// name, and an api host outside the domain.
func TestSignInRefusesABindingItCannotCheck(t *testing.T) {
	operator := newTestOperator()
	server := httptest.NewServer(operator)
	defer server.Close()
	hotkey := testHotkey(t, 27)
	for _, settings := range []Settings{
		{ApiUrl: "https://api." + testDomain, Operator: "Operator-One.example", Hotkey: hotkey, Client: testClient(server)},
		{ApiUrl: "https://api.other.example", Operator: testDomain, Hotkey: hotkey, Client: testClient(server)},
		{ApiUrl: "https://evil" + testDomain, Operator: testDomain, Hotkey: hotkey, Client: testClient(server)},
	} {
		if _, err := SignIn(t.Context(), settings); err == nil {
			t.Errorf("%+v: an unbindable sign-in went ahead", settings)
		}
	}
	if len(operator.requested) != 0 || operator.logins != 0 {
		t.Fatalf("an unbindable sign-in reached the operator: %q, logins %d", operator.requested, operator.logins)
	}
}

func TestParseChallengeReturnsTheOperator(t *testing.T) {
	operator, err := ParseChallenge("Sign in to URnetwork\nChallenge: AAAAAAAAAAAAAAAAAAAAAAAA for " + testDomain + "\nTimestamp: 1791244800")
	if err != nil || operator != testDomain {
		t.Fatalf("bound challenge: %q %v", operator, err)
	}
}

// A release config may name a local operator by a loopback api url alone. Its
// challenge must still be bound, to whatever operator it is.
func TestSignInToALoopbackApiWithoutADomainStillNeedsABoundChallenge(t *testing.T) {
	operator := newTestOperator()
	server := httptest.NewServer(operator)
	defer server.Close()
	if _, err := SignIn(t.Context(), Settings{ApiUrl: server.URL, Hotkey: testHotkey(t, 29)}); err != nil {
		t.Fatal(err)
	}
	operator.unbound = true
	if _, err := SignIn(t.Context(), Settings{ApiUrl: server.URL, Hotkey: testHotkey(t, 31)}); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "names no operator") {
		t.Fatalf("a loopback api's unbound challenge was signed: %v", err)
	}
}
