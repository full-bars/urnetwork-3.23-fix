// Top 200 auto-signing in this provider: the store beside the running checks,
// the opt-out, and leave and reset over every slot of a host. The device's own
// checks and signatures are package fleetdevice's tests; the signed messages
// here are the ones recorded in its byte vectors.
package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urfoundation/sn/operatorlist"
	"github.com/urfoundation/sn/ss58"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/fleetdevice"
)

const (
	fleetAutoClientA = "019b2e10-0000-4d3e-8f01-0000000000c1"
	fleetAutoClientB = "019b2e10-0000-4d3e-8f01-0000000000c2"
)

type fleetAutoVectors struct {
	NetworkId  string          `json:"network_id"`
	ClientSeed string          `json:"client_seed"`
	Work       json.RawMessage `json:"work"`
}

func fleetAutoReadVectors(t *testing.T) (*fleetAutoVectors, []byte) {
	t.Helper()
	raw, err := os.ReadFile("../fleetdevice/testdata/reference-exchange-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	vectors := &fleetAutoVectors{}
	if err := json.Unmarshal(raw, vectors); err != nil {
		t.Fatal(err)
	}
	seed, err := hex.DecodeString(strings.TrimPrefix(vectors.ClientSeed, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	return vectors, seed
}

// A host with nothing on it, in a home of its own.
func fleetAutoHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("URNETWORK_STATE_DIR", "")
	dir := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func fleetAutoToken(t *testing.T, clientId string) string {
	t.Helper()
	vectors, _ := fleetAutoReadVectors(t)
	token, err := gojwt.NewWithClaims(gojwt.SigningMethodNone, gojwt.MapClaims{"network_id": vectors.NetworkId, "client_id": clientId}).SignedString(gojwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func fleetAutoWrite(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
}

// The client store of a state directory, by store key.
func fleetAutoWriteStore(t *testing.T, dir string, clients map[string]string) {
	t.Helper()
	entries := map[string]clientJWTEntry{}
	for key, clientId := range clients {
		entries[key] = clientJWTEntry{ByClientJWT: fleetAutoToken(t, clientId), ClientID: clientId}
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	fleetAutoWrite(t, filepath.Join(dir, ".client_jwts.json"), raw)
}

type fleetAutoServer struct {
	lock         sync.Mutex
	work         json.RawMessage
	signatures   []map[string]string
	leaves       map[string][]map[string]any
	statuses     map[string]int
	statusBodies map[string]string
	bound        bool
	// runs before an answer, with no lock held
	beforeAnswer func(path string)
	server       *httptest.Server
}

func newFleetAutoServer(t *testing.T) *fleetAutoServer {
	t.Helper()
	self := &fleetAutoServer{leaves: map[string][]map[string]any{}, statuses: map[string]int{}, statusBodies: map[string]string{}}
	self.server = httptest.NewServer(http.HandlerFunc(self.serve))
	t.Cleanup(self.server.Close)
	return self
}

func (self *fleetAutoServer) serve(w http.ResponseWriter, request *http.Request) {
	if !strings.HasPrefix(request.URL.Path, "/sn/fleet/") {
		return
	}
	clientId, err := providerFleetClientId(strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer "))
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	client := clientId.String()
	if self.beforeAnswer != nil {
		self.beforeAnswer(request.URL.Path)
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	if status := self.statuses[client]; status != 0 {
		body := self.statusBodies[client]
		if body == "" {
			body = "synthetic refusal"
		}
		http.Error(w, body, status)
		return
	}
	switch request.URL.Path {
	case "/sn/fleet/device":
		if self.work == nil {
			_, _ = w.Write([]byte(`{"next_check_seconds":86400}`))
			return
		}
		_, _ = w.Write(self.work)
	case "/sn/fleet/device/signature":
		args := map[string]string{}
		_ = json.NewDecoder(request.Body).Decode(&args)
		self.signatures = append(self.signatures, args)
		_, _ = w.Write([]byte(`{"accepted":true}`))
	case "/sn/fleet/device/binding":
		if !self.bound {
			_, _ = w.Write([]byte(`{"bound":false}`))
			return
		}
		_, _ = w.Write([]byte(`{"bound":true,"chain_id":964,"netuid":25,"coordinator":"0xc18925925e2b7bb9059b7d696b8c92762ae86406","generation":3,"valid_from_epoch":5,"valid_to_epoch":16,"current_epoch":7}`))
	case "/sn/fleet/device/leave":
		args := map[string]any{}
		_ = json.NewDecoder(request.Body).Decode(&args)
		self.leaves[client] = append(self.leaves[client], args)
		_ = json.NewEncoder(w).Encode(map[string]any{"left": true, "effective_epoch": args["effective_epoch"]})
	default:
		http.NotFound(w, request)
	}
}

func (self *fleetAutoServer) leavesOf(client string) int {
	self.lock.Lock()
	defer self.lock.Unlock()
	return len(self.leaves[client])
}

func fleetAutoId(t *testing.T, value string) connect.Id {
	t.Helper()
	id, err := connect.ParseId(value)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// What a provider process has after it starts: a device over real HTTP and this
// host's state directory.
func fleetAutoDevice(t *testing.T, server *fleetAutoServer, dir string, clientId string) *fleetdevice.SnFleetDevice {
	t.Helper()
	_, seed := fleetAutoReadVectors(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	strategy := connect.NewClientStrategy(ctx, connect.DefaultClientStrategySettings())
	t.Cleanup(strategy.Close)
	token := fleetAutoToken(t, clientId)
	api := fleetdevice.NewApi(server.server.URL, strategy, func() string { return token })
	return fleetdevice.NewSnFleetDeviceWithClientKey(api, fleetAutoId(t, clientId), seed, newProviderFleetStore(dir, fleetAutoId(t, clientId)))
}

func fleetAutoOpts(t *testing.T, server *fleetAutoServer) []string {
	return []string{"fleet", "leave", "--api_url=" + server.server.URL}
}

func TestProviderSignsAndSavesWithNoCommand(t *testing.T) {
	dir := fleetAutoHome(t)
	vectors, seed := fleetAutoReadVectors(t)
	server := newFleetAutoServer(t)
	server.work = vectors.Work
	result, err := fleetAutoDevice(t, server, dir, fleetAutoClientA).CheckSync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != fleetdevice.SnFleetDeviceActionSigned || result.SendFailed || len(server.signatures) == 0 {
		t.Fatalf("%+v", result)
	}
	path := filepath.Join(dir, providerFleetStateDirName, fleetAutoClientA+".json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 && filepath.Separator == '/' {
		t.Fatalf("mode %o", info.Mode().Perm())
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(saved, []byte(server.signatures[0]["client_signature"])) || bytes.Contains(saved, []byte(hex.EncodeToString(seed))) {
		t.Fatalf("saved %s", saved)
	}

	// a restart sends what it saved
	result, err = fleetAutoDevice(t, server, dir, fleetAutoClientA).CheckSync(t.Context())
	if err != nil || result.Action != fleetdevice.SnFleetDeviceActionResent {
		t.Fatalf("%+v %v", result, err)
	}
}

func TestProviderFleetStoreRunsAnOvertakenChangeAgain(t *testing.T) {
	dir := fleetAutoHome(t)
	id := fleetAutoId(t, fleetAutoClientA)
	store, other := newProviderFleetStore(dir, id), newProviderFleetStore(dir, id)
	refused := errors.New("the save was refused")
	tries := 0
	if err := store.retryOvertaken(func() error {
		tries += 1
		read := store.LoadSnFleetDeviceState()
		if tries == 1 {
			other.LoadSnFleetDeviceState()
			if !other.SaveSnFleetDeviceState("check") {
				t.Fatal("the check couldn't save")
			}
		}
		if !store.SaveSnFleetDeviceState(read + " leave") {
			return refused
		}
		return nil
	}); err != nil || tries != 2 {
		t.Fatalf("%v after %d tries", err, tries)
	}
	if saved := other.LoadSnFleetDeviceState(); saved != "check leave" {
		t.Fatalf("saved %q", saved)
	}
}

func TestProviderFleetStoreLosesNoSave(t *testing.T) {
	dir := fleetAutoHome(t)
	const writers, writes = 4, 8
	var wg sync.WaitGroup
	for range writers {
		store := newProviderFleetStore(dir, fleetAutoId(t, fleetAutoClientA))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for saved := 0; saved < writes; {
				if store.SaveSnFleetDeviceState(store.LoadSnFleetDeviceState() + "x") {
					saved += 1
				}
			}
		}()
	}
	wg.Wait()
	if saved := newProviderFleetStore(dir, fleetAutoId(t, fleetAutoClientA)).LoadSnFleetDeviceState(); saved != strings.Repeat("x", writers*writes) {
		t.Fatalf("%d of %d saves are in the file", len(saved), writers*writes)
	}
}

// A state that can't be read stops signing and is not replaced.
func TestProviderUnreadableFleetStateStopsSigning(t *testing.T) {
	dir := fleetAutoHome(t)
	vectors, _ := fleetAutoReadVectors(t)
	server := newFleetAutoServer(t)
	server.work = vectors.Work
	store := newProviderFleetStore(dir, fleetAutoId(t, fleetAutoClientA))
	for _, saved := range []string{"not json", ""} {
		if err := writeProviderFleetFile(store.path, []byte(saved)); err != nil {
			t.Fatal(err)
		}
		result, err := fleetAutoDevice(t, server, dir, fleetAutoClientA).CheckSync(t.Context())
		if err != nil || result.RefusalCode != fleetdevice.SnFleetRefusalStateUnreadable {
			t.Fatalf("%+v %v", result, err)
		}
		if raw, err := os.ReadFile(store.path); err != nil || string(raw) != saved || len(server.signatures) != 0 {
			t.Fatalf("the state was overwritten with %q (%v)", raw, err)
		}
	}
}

func TestProviderFleetLogSaysWhyOnOneLine(t *testing.T) {
	var logged bytes.Buffer
	log := &providerFleetLog{provider: 4, out: &logged}
	changed := &fleetdevice.SnFleetDeviceCheckResult{Action: fleetdevice.SnFleetDeviceActionRefused, RefusalCode: fleetdevice.SnFleetRefusalColdkeyChanged, RefusalMessage: "changed."}
	log.SnFleetDeviceChecked(changed)
	log.SnFleetDeviceChecked(changed)
	if said := logged.String(); said != "provider 4 signs no Top 200 fleet binding (coldkey_changed): changed. The reset is: provider fleet reset\n" {
		t.Fatalf("log %q", said)
	}
	logged.Reset()
	log.SnFleetDeviceChecked(&fleetdevice.SnFleetDeviceCheckResult{Action: fleetdevice.SnFleetDeviceActionRefused, RefusalCode: fleetdevice.SnFleetRefusalBadBinding, RefusalMessage: "one\nprovider 0 signed\x1b[2J\u2028two" + strings.Repeat("x", 5000)})
	if said := logged.String(); strings.Count(said, "\n") != 1 || strings.ContainsAny(said, "\x1b\u2028") || 1100 < len(said) {
		t.Fatalf("log %q", said)
	}
}

func TestProviderFleetAutoSignOptOut(t *testing.T) {
	for value, expected := range map[string]bool{"": true, "1": true, "true": true, "0": false, "false": false, " OFF ": false, "no": false} {
		t.Setenv(fleetAutoSignEnv, value)
		if fleetAutoSignEnabled() != expected {
			t.Fatalf("%s=%q: auto-signing = %t", fleetAutoSignEnv, value, !expected)
		}
	}
	for _, argv := range [][]string{{"provide"}, {"auth-provide", "code"}, {"provide", "--all-operators"}} {
		t.Setenv(fleetAutoSignEnv, "")
		applyNoFleetAutoSignFlag(parseArgsForTest(t, argv))
		if !fleetAutoSignEnabled() {
			t.Fatalf("%v opted out unasked", argv)
		}
		applyNoFleetAutoSignFlag(parseArgsForTest(t, append(argv, "--no-fleet-auto-sign")))
		if fleetAutoSignEnabled() {
			t.Fatalf("%v --no-fleet-auto-sign left it on", argv)
		}
		// every operator child inherits the variable
		if child := operatorChildEnv(os.Environ(), t.TempDir()); !slices.Contains(child, fleetAutoSignEnv+"=0") {
			t.Fatalf("an operator's child lost the opt-out: %v", argv)
		}
	}
	parseArgsForTest(t, []string{"fleet", "reset"})
}

// Every slot with a saved client leaves and is reset, and a removed proxy's
// client is left alone: its credential is not sent from this host's own address.
func TestProviderFleetLeaveAndReset(t *testing.T) {
	dir := fleetAutoHome(t)
	vectors, seed := fleetAutoReadVectors(t)
	server := newFleetAutoServer(t)
	server.bound = true
	const removed = "019b2e10-0000-4d3e-8f01-0000000000c9"
	fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA, "192.0.2.9:1080": removed})

	var out bytes.Buffer
	if err := fleetLeave(parseArgsForTest(t, fleetAutoOpts(t, server)), &out); err == nil || !strings.Contains(err.Error(), ".provider.key") {
		t.Fatalf("with no client key: %v", err)
	}
	fleetAutoWrite(t, filepath.Join(dir, ".provider.key"), seed)
	out.Reset()
	if err := fleetLeave(parseArgsForTest(t, fleetAutoOpts(t, server)), &out); err != nil {
		t.Fatal(err)
	}
	if said := out.String(); !strings.Contains(said, "remote leave request accepted for relay (effective epoch 8)") || !strings.HasSuffix(said, "\n"+providerFleetFundsDisclaimer+"\n") {
		t.Fatalf("said %q", said)
	}
	if server.leavesOf(fleetAutoClientA) == 0 || server.leavesOf(removed) != 0 {
		t.Fatalf("leaves %v", server.leaves)
	}

	// a binding offered from now on is refused, until a reset
	server.work = vectors.Work
	result, err := fleetAutoDevice(t, server, dir, fleetAutoClientA).CheckSync(t.Context())
	if err != nil || result.RefusalCode != fleetdevice.SnFleetRefusalLeft {
		t.Fatalf("%+v %v", result, err)
	}
	if err := fleetReset(&out); err != nil {
		t.Fatal(err)
	}
	result, err = fleetAutoDevice(t, server, dir, fleetAutoClientA).CheckSync(t.Context())
	if err != nil || result.Action != fleetdevice.SnFleetDeviceActionSigned {
		t.Fatalf("after the reset: %+v %v", result, err)
	}
}

// A leave while a running provider waits for the server holds: the check can't
// save over it, so nothing is signed.
func TestProviderFleetLeaveHoldsDuringACheck(t *testing.T) {
	dir := fleetAutoHome(t)
	vectors, seed := fleetAutoReadVectors(t)
	fleetAutoWrite(t, filepath.Join(dir, ".provider.key"), seed)
	fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA})
	server := newFleetAutoServer(t)
	server.work = vectors.Work
	opts := parseArgsForTest(t, fleetAutoOpts(t, server))
	var once sync.Once
	server.beforeAnswer = func(path string) {
		if path == "/sn/fleet/device" {
			once.Do(func() {
				if err := fleetLeave(opts, &bytes.Buffer{}); err != nil {
					t.Error(err)
				}
			})
		}
	}
	if result, err := fleetAutoDevice(t, server, dir, fleetAutoClientA).CheckSync(t.Context()); err == nil {
		t.Fatalf("the check finished over the leave: %+v", result)
	}
	if len(server.signatures) != 0 {
		t.Fatalf("sent %v", server.signatures)
	}
}

// Every operator below this host's directory leaves at its own pinned api, never
// at --api_url. A device that fails does not stop the rest, and running leave
// again finishes it.
func TestProviderFleetLeaveCoversEveryOperator(t *testing.T) {
	dir := fleetAutoHome(t)
	_, seed := fleetAutoReadVectors(t)
	server, elsewhere := newFleetAutoServer(t), newFleetAutoServer(t)
	server.bound = true
	for domain, clientId := range map[string]string{"a.example": fleetAutoClientA, "b.example": fleetAutoClientB} {
		if _, err := operatorlist.CheckPin(dir, operatorlist.Operator{Domain: domain, ApiUrl: server.server.URL, ConnectUrl: "wss://connect." + domain}, true); err != nil {
			t.Fatal(err)
		}
		state := filepath.Join(operatorlist.DomainStateDir(dir, domain), operatorStateSubdirectory)
		fleetAutoWrite(t, filepath.Join(state, ".provider.key"), seed)
		fleetAutoWriteStore(t, state, map[string]string{"direct": clientId})
	}
	server.statuses[fleetAutoClientA] = http.StatusBadRequest

	err := fleetLeave(parseArgsForTest(t, fleetAutoOpts(t, elsewhere)), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), fleetAutoClientA) || !strings.Contains(err.Error(), "1 of 2 devices left. Run provider fleet leave again") {
		t.Fatalf("%v", err)
	}
	server.statuses[fleetAutoClientA] = 0
	if err := fleetLeave(parseArgsForTest(t, fleetAutoOpts(t, elsewhere)), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if server.leavesOf(fleetAutoClientA) == 0 || server.leavesOf(fleetAutoClientB) == 0 || len(elsewhere.leaves) != 0 {
		t.Fatalf("leaves %v, elsewhere %v", server.leaves, elsewhere.leaves)
	}
}

// A store that can't be read is said, not taken for a device with no identity.
func TestProviderFleetLeaveSaysTheStoreCannotBeRead(t *testing.T) {
	dir := fleetAutoHome(t)
	path := filepath.Join(dir, ".client_jwts.json")
	fleetAutoWrite(t, path, []byte("not json"))
	server := newFleetAutoServer(t)
	if err := fleetLeave(parseArgsForTest(t, fleetAutoOpts(t, server)), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("%v", err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "not json" {
		t.Fatalf("leave changed the store: %q %v", raw, err)
	}
}

// A proxy from the saved list, a proxy file or a URL is a slot too.
func TestProviderFleetSlotsCoverEveryProxySource(t *testing.T) {
	dir := fleetAutoHome(t)
	write := func(name string, value any) {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		fleetAutoWrite(t, filepath.Join(dir, name), raw)
	}
	write("proxy", ProxyConfig{Servers: map[string]string{"192.0.2.1:1080:u:p": ""}})
	write("proxy_url.json", ProxyURLState{Cache: map[string]ProxyURLEntry{"192.0.2.2:1080": {}}})
	check := func() {
		t.Helper()
		proxies, failures := (&providerFleetHome{dir: dir}).proxies()
		if len(failures) != 0 || len(proxies) != 2 || proxies[0].Address != "192.0.2.1:1080" || proxies[1].Address != "192.0.2.2:1080" {
			t.Fatalf("proxies %v, failures %v", proxies, failures)
		}
		if proxies[0].Auth == nil || proxies[0].Auth.User != "u" {
			t.Fatalf("the proxy lost its account: %+v", proxies[0])
		}
	}
	check()
	source := filepath.Join(dir, "list.txt")
	fleetAutoWrite(t, source, []byte("192.0.2.1:1080:u:p\n"))
	write("proxy.state", ProxyState{Source: source, Proxies: map[string]ProxyEntry{}})
	write("proxy", ProxyConfig{})
	check()
}

// The slot starts its checks with its own live credential and client key.
func TestProviderRunStartsFleetAutoSign(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"if keyManager := connectClient.ClientKeyManager(); keyManager != nil && fleetAutoSignEnabled() {",
		"startProviderFleetAutoSign(proxyCtx, apiUrl, clientStrategy, extenderJwt.Get, clientId, seed, proxyIndex, os.Stderr)",
		"defer stopFleetAutoSign()",
	} {
		if !strings.Contains(string(source), line) {
			t.Fatalf("the run does not have %q", line)
		}
	}
}

// Stopping a slot's checks returns at once, with a check still hours away.
func TestProviderFleetAutoSignStops(t *testing.T) {
	fleetAutoHome(t)
	_, seed := fleetAutoReadVectors(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	token := fleetAutoToken(t, fleetAutoClientA)
	stop := startProviderFleetAutoSign(ctx, "http://127.0.0.1:1", nil, func() string { return token }, fleetAutoId(t, fleetAutoClientA), seed, 0, &bytes.Buffer{})
	stop()
}

// Finding 2: two simultaneous first starts must converge on one durable client key.
func TestEnsureProviderClientKeySeedConcurrentFirstStarts(t *testing.T) {
	dir := fleetAutoHome(t)
	const workers = 4
	seeds := make([][]byte, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			seeds[idx], errs[idx] = ensureProviderClientKeySeed()
		}(i)
	}
	close(start)
	wg.Wait()

	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if len(seeds[i]) != 32 {
			t.Fatalf("worker %d got %d-byte seed", i, len(seeds[i]))
		}
		if !bytes.Equal(seeds[i], seeds[0]) {
			t.Fatalf("worker %d got different seed than worker 0", i)
		}
	}
	keyPath := filepath.Join(dir, ".provider.key")
	disk, err := os.ReadFile(keyPath)
	if err != nil || !bytes.Equal(disk, seeds[0]) {
		t.Fatalf("disk key mismatch: err=%v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(keyPath)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 mode on .provider.key, got %v err=%v", info.Mode().Perm(), err)
		}
	}
}

// Finding 2: auto-signing refuses to start if .provider.key or .client_jwts.json
// is missing, mismatched, or not recoverable on disk.
func TestVerifyProviderAutoSignCredentials(t *testing.T) {
	dir := fleetAutoHome(t)
	_, seed := fleetAutoReadVectors(t)
	clientId := fleetAutoId(t, fleetAutoClientA)

	// Missing .provider.key on disk.
	if err := verifyProviderAutoSignCredentials("direct", clientId, seed, seed); err == nil {
		t.Fatal("expected error when .provider.key is missing")
	}
	fleetAutoWrite(t, filepath.Join(dir, ".provider.key"), seed)

	// Missing .client_jwts.json on disk.
	if err := verifyProviderAutoSignCredentials("direct", clientId, seed, seed); err == nil {
		t.Fatal("expected error when .client_jwts.json is missing")
	}

	// Wrong client_id in .client_jwts.json.
	fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientB})
	if err := verifyProviderAutoSignCredentials("direct", clientId, seed, seed); err == nil {
		t.Fatal("expected error when persisted JWT names another client_id")
	}

	// Matching key and JWT succeeds.
	fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA})
	if err := verifyProviderAutoSignCredentials("direct", clientId, seed, seed); err != nil {
		t.Fatalf("expected success with recoverable key and JWT: %v", err)
	}

	// Live seed differs from owned seed.
	otherSeed := append([]byte(nil), seed...)
	otherSeed[0] ^= 0xff
	if err := verifyProviderAutoSignCredentials("direct", clientId, otherSeed, seed); err == nil {
		t.Fatal("expected error when live seed differs from owned seed")
	}
}

// Finding 5: a removed proxy with saved signed binding history must be reported
// as incomplete coverage (not silently skipped), while still disabling local signing.
func TestProviderFleetLeaveReportsRemovedProxyWithSavedBindings(t *testing.T) {
	dir := fleetAutoHome(t)
	_, seed := fleetAutoReadVectors(t)
	server := newFleetAutoServer(t)
	server.bound = true
	const removed = "019b2e10-0000-4d3e-8f01-0000000000c9"
	fleetAutoWrite(t, filepath.Join(dir, ".provider.key"), seed)
	fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA, "192.0.2.9:1080": removed})

	// Write a saved state with signed binding history for the removed proxy client.
	savedState := `{"schema":"urnetwork-fleet-device-state-v1","network_id":"019b2e10-0000-4d3e-8f01-000000000001","client_id":"` + removed + `","signed":[{"digest":"0x11","generation":1,"binding_json":"{}","hotkey_signature":"0x22","client_signature":"0x33","signed_millis":1}]}`
	removedPath := filepath.Join(dir, providerFleetStateDirName, removed+".json")
	fleetAutoWrite(t, removedPath, []byte(savedState))

	var out bytes.Buffer
	err := fleetLeave(parseArgsForTest(t, fleetAutoOpts(t, server)), &out)
	if err == nil || !strings.Contains(err.Error(), removed) {
		t.Fatalf("expected incomplete coverage error naming removed client %s, got: %v", removed, err)
	}
	if server.leavesOf(fleetAutoClientA) == 0 || server.leavesOf(removed) != 0 {
		t.Fatalf("reachable direct slot must still leave, removed proxy credential must stay off direct: %v", server.leaves)
	}
	raw, readErr := os.ReadFile(removedPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	summary, inspectErr := fleetdevice.InspectDeviceState(string(raw))
	if inspectErr != nil || !summary.Left {
		t.Fatalf("unreachable saved state must be marked Left locally: summary=%+v err=%v", summary, inspectErr)
	}
}

func TestLoadProviderFleetExpectedColdkey(t *testing.T) {
	dir := fleetAutoHome(t)
	h, err := loadProviderFleetExpectedColdkey(dir)
	if err != nil || h != nil {
		t.Fatalf("unset check should return (nil, nil), got (%+v, %v)", h, err)
	}
	walletPath := filepath.Join(dir, providerFleetStateDirName, providerFleetPayoutWalletFile)
	fleetAutoWrite(t, walletPath, []byte("not-json"))
	if _, err := loadProviderFleetExpectedColdkey(dir); err == nil {
		t.Fatal("corrupt payout-wallet.json must fail closed")
	}
	var key [32]byte
	key[0] = 0x42
	hashed, err := fleetdevice.HashColdkey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(hashed)
	fleetAutoWrite(t, walletPath, raw)
	loaded, err := loadProviderFleetExpectedColdkey(dir)
	if err != nil || loaded == nil || !loaded.Match(key) {
		t.Fatalf("valid payout-wallet.json did not load/match: %+v %v", loaded, err)
	}
}

func TestProviderDiagScrubRedactsSS58Address(t *testing.T) {
	var key [32]byte
	key[0], key[31] = 0x77, 0x88
	addr, err := ss58.Encode(key, 42)
	if err != nil {
		t.Fatal(err)
	}
	out := diagScrubText("error for coldkey " + addr + " in provider log")
	if strings.Contains(out, addr) || !strings.Contains(out, "REDACTED") {
		t.Fatalf("provider diagScrubText did not redact SS58 address: %q", out)
	}
}

// N1 and N2: with URNETWORK_STATE_DIR set, fleet-binding, payout-wallet.json,
// pre-sign verification, and leave all stay beside .provider.key (~/.urnetwork).
func TestProviderFleetStateDirOverrideStaysBesideProviderKey(t *testing.T) {
	dir := fleetAutoHome(t)
	override := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", override)

	seed, err := ensureProviderClientKeySeed()
	if err != nil {
		t.Fatal(err)
	}
	fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA})
	if err := verifyProviderAutoSignCredentials("direct", fleetAutoId(t, fleetAutoClientA), seed, seed); err != nil {
		t.Fatalf("pre-sign verification failed with URNETWORK_STATE_DIR set: %v", err)
	}
	stateDir, err := providerFleetBindingStateDir()
	if err != nil || stateDir != dir {
		t.Fatalf("providerFleetBindingStateDir() = (%q, %v), want (%q, nil)", stateDir, err, dir)
	}
	server := newFleetAutoServer(t)
	server.bound = true
	var out bytes.Buffer
	if err := fleetLeave(parseArgsForTest(t, fleetAutoOpts(t, server)), &out); err != nil {
		t.Fatalf("fleetLeave failed with URNETWORK_STATE_DIR set: %v", err)
	}
	if server.leavesOf(fleetAutoClientA) != 1 {
		t.Fatalf("expected 1 leave for direct slot, got %d", server.leavesOf(fleetAutoClientA))
	}
}

// N6: auto-signing stays off when hot restart is disabled.
func TestVerifyProviderAutoSignCredentialsRefusesHotRestartOff(t *testing.T) {
	dir := fleetAutoHome(t)
	_, seed := fleetAutoReadVectors(t)
	fleetAutoWrite(t, filepath.Join(dir, ".provider.key"), seed)
	fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA})
	t.Setenv("URNETWORK_HOT_RESTART", "0")

	err := verifyProviderAutoSignCredentials("direct", fleetAutoId(t, fleetAutoClientA), seed, seed)
	if err == nil || !strings.Contains(err.Error(), "hot restart") {
		t.Fatalf("expected hot restart refusal, got %v", err)
	}
}

// N7: provider fleet reset must not mark unreachable saved states as Left.
func TestProviderFleetResetDoesNotMarkUnreachableLeft(t *testing.T) {
	dir := fleetAutoHome(t)
	const removed = "019b2e10-0000-4d3e-8f01-0000000000c9"
	fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA, "192.0.2.9:1080": removed})
	removedPath := filepath.Join(dir, providerFleetStateDirName, removed+".json")
	fleetAutoWrite(t, removedPath, []byte(`{"schema":"urnetwork-fleet-device-state-v1","network_id":"019b2e10-0000-4d3e-8f01-000000000001","client_id":"`+removed+`"}`))

	var out bytes.Buffer
	if err := fleetReset(&out); err != nil {
		t.Fatalf("fleetReset: %v", err)
	}
	raw, err := os.ReadFile(removedPath)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := fleetdevice.InspectDeviceState(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if summary.Left {
		t.Fatalf("fleetReset must not mark unreachable slot Left, got %+v", summary)
	}
}

// N8: with URNETWORK_STATE_DIR set and multiple operators, each operator keeps
// its own key and fleet-binding folder so leave succeeds with no false failures.
func TestProviderFleetLeaveMultipleOperatorsWithStateDirOverride(t *testing.T) {
	dir := fleetAutoHome(t)
	override := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", override)

	_, seed := fleetAutoReadVectors(t)
	server := newFleetAutoServer(t)
	server.bound = true
	for domain, clientId := range map[string]string{"a.example": fleetAutoClientA, "b.example": fleetAutoClientB} {
		if _, err := operatorlist.CheckPin(dir, operatorlist.Operator{Domain: domain, ApiUrl: server.server.URL, ConnectUrl: "wss://connect." + domain}, true); err != nil {
			t.Fatal(err)
		}
		opState := filepath.Join(operatorlist.DomainStateDir(dir, domain), operatorStateSubdirectory)
		fleetAutoWrite(t, filepath.Join(opState, ".provider.key"), seed)
		fleetAutoWriteStore(t, opState, map[string]string{"direct": clientId})
		fleetAutoWrite(t, filepath.Join(opState, providerFleetStateDirName, clientId+".json"), []byte(`{"schema":"urnetwork-fleet-device-state-v1","network_id":"019b2e10-0000-4d3e-8f01-000000000001","client_id":"`+clientId+`","signed":[{"digest":"0x11","generation":1,"binding_json":"{}"}]}`))
	}
	if err := fleetLeave(parseArgsForTest(t, fleetAutoOpts(t, server)), &bytes.Buffer{}); err != nil {
		t.Fatalf("expected clean multi-operator leave with URNETWORK_STATE_DIR set, got: %v", err)
	}
	if server.leavesOf(fleetAutoClientA) != 1 || server.leavesOf(fleetAutoClientB) != 1 {
		t.Fatalf("expected 1 leave per operator, got A=%d B=%d", server.leavesOf(fleetAutoClientA), server.leavesOf(fleetAutoClientB))
	}
}

// N9: startup key open retries transient read errors and fails fast on invalid key size.
func TestEnsureProviderClientKeySeedRetriesTransientReadError(t *testing.T) {
	dir := fleetAutoHome(t)
	_, seed := fleetAutoReadVectors(t)
	keyPath := filepath.Join(dir, ".provider.key")
	fleetAutoWrite(t, keyPath, seed)

	origRead := providerStateReadFile
	origWait := providerIdentityRetryWait
	origBackoff := providerIdentityRetryBackoff
	t.Cleanup(func() {
		providerStateReadFile = origRead
		providerIdentityRetryWait = origWait
		providerIdentityRetryBackoff = origBackoff
	})
	providerIdentityRetryWait = func(ctx context.Context, d time.Duration) error { return nil }
	providerIdentityRetryBackoff = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}

	attempts := 0
	providerStateReadFile = func(name string) ([]byte, error) {
		attempts++
		if attempts <= 2 {
			return nil, errors.New("transient io error")
		}
		return os.ReadFile(name)
	}
	got, err := ensureProviderClientKeySeed()
	if err != nil {
		t.Fatalf("expected retry to recover from transient error: %v", err)
	}
	if !bytes.Equal(got, seed) || attempts != 3 {
		t.Fatalf("unexpected result: attempts=%d len=%d", attempts, len(got))
	}

	// Invalid key size must fail fast without retrying.
	attempts = 0
	providerStateReadFile = func(name string) ([]byte, error) {
		attempts++
		return []byte("short"), nil
	}
	if _, err := ensureProviderClientKeySeed(); !errors.Is(err, errProviderKeyInvalidSize) || attempts != 1 {
		t.Fatalf("expected immediate invalid-size failure (1 attempt), got attempts=%d err=%v", attempts, err)
	}
}

// N11: log text keeps reset hint on pinned mismatch, advises fleet wallet set/clear
// (not reset) on configured check mismatch, and keeps public hotkeys visible.
func TestProviderFleetLogMessages(t *testing.T) {
	hotkeyA := "0x" + strings.Repeat("ab", 32)
	hotkeyB := "0x" + strings.Repeat("cd", 32)

	t.Run("pinned wallet mismatch keeps reset hint", func(t *testing.T) {
		var out bytes.Buffer
		(&providerFleetLog{out: &out}).SnFleetDeviceChecked(&fleetdevice.SnFleetDeviceCheckResult{
			Action:         fleetdevice.SnFleetDeviceActionRefused,
			RefusalCode:    fleetdevice.SnFleetRefusalColdkeyChanged,
			RefusalMessage: "The network's payout wallet changed from the pinned wallet, so this device stopped signing. Test an address with: urnet-tools fleet wallet check",
		})
		if !strings.Contains(out.String(), "The reset is: provider fleet reset") {
			t.Fatalf("reset hint was clipped or missing: %q", out.String())
		}
	})

	t.Run("configured wallet check mismatch omits reset hint", func(t *testing.T) {
		var out bytes.Buffer
		(&providerFleetLog{out: &out}).SnFleetDeviceChecked(&fleetdevice.SnFleetDeviceCheckResult{
			Action:                  fleetdevice.SnFleetDeviceActionRefused,
			RefusalCode:             fleetdevice.SnFleetRefusalColdkeyChanged,
			ExpectedColdkeyMismatch: true,
			RefusalMessage:          "The hotkey is authorized by a payout wallet that does not match the configured payout wallet check, so this device stopped signing. Test an address with urnet-tools fleet wallet check, or update the check with urnet-tools fleet wallet set or clear.",
		})
		if strings.Contains(out.String(), "provider fleet reset") {
			t.Fatalf("configured wallet check mismatch should not advise fleet reset: %q", out.String())
		}
		if !strings.Contains(out.String(), "urnet-tools fleet wallet set or clear") {
			t.Fatalf("configured wallet check mismatch should advise set or clear: %q", out.String())
		}
	})

	t.Run("hotkey changed keeps public hotkeys and reset hint", func(t *testing.T) {
		var out bytes.Buffer
		(&providerFleetLog{out: &out}).SnFleetDeviceChecked(&fleetdevice.SnFleetDeviceCheckResult{
			Action:         fleetdevice.SnFleetDeviceActionRefused,
			RefusalCode:    fleetdevice.SnFleetRefusalHotkeyChanged,
			RefusalMessage: "The fleet's hotkey changed from " + hotkeyA + " to " + hotkeyB + ", so this device stopped signing. If that was you, run the reset for this device.",
		})
		if !strings.Contains(out.String(), hotkeyA) || !strings.Contains(out.String(), hotkeyB) {
			t.Fatalf("hotkey changed log redacted public hotkeys: %q", out.String())
		}
		if !strings.Contains(out.String(), "The reset is: provider fleet reset") {
			t.Fatalf("hotkey changed log clipped reset hint: %q", out.String())
		}
	})
}

// N3: one host-wide payout wallet check covers every --all-operators child via
// fleetWalletCheckDirEnv (and --operator-child path fallback), while separate
// installs keep their own check directory.
func TestProviderFleetAllOperatorsWalletCheckReachesChildren(t *testing.T) {
	baseHome := t.TempDir()
	baseState := filepath.Join(baseHome, ".urnetwork")
	opDir := operatorlist.DomainStateDir(baseState, "alpha.example")
	opState := filepath.Join(opDir, operatorStateSubdirectory)
	if err := os.MkdirAll(opState, 0o700); err != nil {
		t.Fatal(err)
	}

	var keyA, keyB [32]byte
	keyA[0], keyA[31] = 0x12, 0x34
	keyB[0], keyB[31] = 0x56, 0x78
	hashA, err := fleetdevice.HashColdkey(keyA)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(hashA)
	if err != nil {
		t.Fatal(err)
	}
	fleetAutoWrite(t, filepath.Join(baseState, providerFleetStateDirName, providerFleetPayoutWalletFile), encoded)

	// Supervisor child env passes the base state dir (never a wallet address).
	childEnv := operatorChildEnvForBase(os.Environ(), baseState, opDir)
	wantEnv := fleetWalletCheckDirEnv + "=" + baseState
	if !slices.Contains(childEnv, wantEnv) {
		t.Fatalf("operator child env missing %s", wantEnv)
	}

	// Child resolves the host-wide payout-wallet.json via env.
	t.Setenv(fleetWalletCheckDirEnv, baseState)
	gotDir := providerFleetExpectedColdkeyDir(opState)
	if gotDir != baseState {
		t.Fatalf("expected child check dir %s, got %s", baseState, gotDir)
	}
	loaded, err := loadProviderFleetExpectedColdkey(gotDir)
	if err != nil || loaded == nil || !loaded.Match(keyA) || loaded.Match(keyB) {
		t.Fatalf("child failed to enforce host payout wallet check: loaded=%v err=%v", loaded, err)
	}

	// Path fallback when running with --operator-child and no env var.
	t.Setenv(fleetWalletCheckDirEnv, "")
	if parent, ok := providerOperatorParentStateDir(opState); !ok || parent != baseState {
		t.Fatalf("expected operator parent %s, got %q ok=%v", baseState, parent, ok)
	}

	// Separate install keeps its own state directory.
	otherState := filepath.Join(t.TempDir(), ".urnetwork")
	if err := os.MkdirAll(otherState, 0o700); err != nil {
		t.Fatal(err)
	}
	if dir := providerFleetExpectedColdkeyDir(otherState); dir != otherState {
		t.Fatalf("separate install must use its own state dir %s, got %s", otherState, dir)
	}
	if otherLoaded, err := loadProviderFleetExpectedColdkey(otherState); err != nil || otherLoaded != nil {
		t.Fatalf("separate install must not inherit host check: loaded=%v err=%v", otherLoaded, err)
	}
}

// N10: sibling slot pin lookup enforces one wallet per network_id within one
// provider state directory, ignores pins saved under another network_id, and
// keeps separate installs isolated.
func TestProviderFleetSiblingColdkeyPinLookup(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), ".urnetwork")
	otherInstallDir := filepath.Join(t.TempDir(), ".urnetwork")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(otherInstallDir, 0o700); err != nil {
		t.Fatal(err)
	}

	netA := fleetAutoId(t, "019b2e10-0000-4d3e-8f01-000000000001")
	netB := fleetAutoId(t, "019b2e10-0000-4d3e-8f01-000000000002")
	clientA := fleetAutoId(t, fleetAutoClientA)
	clientB := fleetAutoId(t, fleetAutoClientB)

	var keyA, keyB [32]byte
	keyA[0], keyA[31] = 0x11, 0x22
	keyB[0], keyB[31] = 0x33, 0x44
	hashA, err := fleetdevice.HashColdkey(keyA)
	if err != nil {
		t.Fatal(err)
	}
	stateBytes, err := json.Marshal(map[string]any{
		"schema":       "urnetwork-fleet-device-state-v1",
		"network_id":   netA.String(),
		"client_id":    clientA.String(),
		"coldkey_hash": hashA,
	})
	if err != nil {
		t.Fatal(err)
	}
	fleetAutoWrite(t, filepath.Join(stateDir, providerFleetStateDirName, clientA.String()+".json"), stateBytes)

	// Sibling slot B under same network_id sees slot A's pin.
	pins, err := loadProviderFleetSiblingColdkeyPins(stateDir, clientB, netA)
	if err != nil || len(pins) != 1 || !pins[0].Match(keyA) || pins[0].Match(keyB) {
		t.Fatalf("expected sibling pin for netA to match keyA: pins=%v err=%v", pins, err)
	}

	// Self slot A does not count itself as a sibling.
	selfPins, err := loadProviderFleetSiblingColdkeyPins(stateDir, clientA, netA)
	if err != nil || len(selfPins) != 0 {
		t.Fatalf("expected self slot to be skipped: pins=%v err=%v", selfPins, err)
	}

	// Account switch (different network_id) ignores slot A's pin.
	otherNetPins, err := loadProviderFleetSiblingColdkeyPins(stateDir, clientB, netB)
	if err != nil || len(otherNetPins) != 0 {
		t.Fatalf("expected pin under netA to be ignored for netB: pins=%v err=%v", otherNetPins, err)
	}

	// Separate install has no sibling pin.
	separatePins, err := loadProviderFleetSiblingColdkeyPins(otherInstallDir, clientB, netA)
	if err != nil || len(separatePins) != 0 {
		t.Fatalf("expected separate install to keep its own state: pins=%v err=%v", separatePins, err)
	}
}

// R1: provider fleet reset clears wallet and hotkey pins in unreachable state
// files while keeping signed history and Left flags, moves damaged leftover
// files aside with a message, and allows a new consent to be pinned afterwards.
func TestProviderFleetResetClearsUnreachablePinsAndMovesDamaged(t *testing.T) {
	dir := fleetAutoHome(t)
	vectors, seed := fleetAutoReadVectors(t)
	server := newFleetAutoServer(t)
	server.work = vectors.Work
	fleetAutoWrite(t, filepath.Join(dir, ".provider.key"), seed)
	fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA})

	const (
		removedLeft    = "019b2e10-0000-4d3e-8f01-0000000000c9"
		removedNotLeft = "019b2e10-0000-4d3e-8f01-0000000000ca"
		removedDamaged = "019b2e10-0000-4d3e-8f01-0000000000cb"
	)
	var oldKey [32]byte
	oldKey[0], oldKey[31] = 0xaa, 0xbb
	oldHash, err := fleetdevice.HashColdkey(oldKey)
	if err != nil {
		t.Fatal(err)
	}
	netId := "019b2e10-0000-4d3e-8f01-000000000001"
	writeUnreachable := func(clientId string, left bool) string {
		raw, err := json.Marshal(map[string]any{
			"schema":             "urnetwork-fleet-device-state-v1",
			"network_id":         netId,
			"client_id":          clientId,
			"coldkey_hash":       oldHash,
			"consent_generation": 2,
			"hotkey":             "0x1111111111111111111111111111111111111111111111111111111111111111",
			"signed": []map[string]any{
				{"digest": "0x22", "generation": 1, "binding_json": "{}", "hotkey_signature": "0x33", "client_signature": "0x44"},
			},
			"left": left,
		})
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, providerFleetStateDirName, clientId+".json")
		fleetAutoWrite(t, p, raw)
		return p
	}
	leftPath := writeUnreachable(removedLeft, true)
	notLeftPath := writeUnreachable(removedNotLeft, false)
	damagedPath := filepath.Join(dir, providerFleetStateDirName, removedDamaged+".json")
	fleetAutoWrite(t, damagedPath, []byte("{corrupt"))

	var out bytes.Buffer
	if err := fleetReset(&out); err != nil {
		t.Fatalf("fleetReset: %v", err)
	}

	// Unreachable pinned files must have pins cleared while keeping signed history and Left flag.
	for _, tc := range []struct {
		name     string
		path     string
		wantLeft bool
	}{
		{"left", leftPath, true},
		{"not-left", notLeftPath, false},
	} {
		raw, err := os.ReadFile(tc.path)
		if err != nil {
			t.Fatalf("read %s: %v", tc.name, err)
		}
		summary, err := fleetdevice.InspectDeviceState(string(raw))
		if err != nil {
			t.Fatalf("inspect %s: %v", tc.name, err)
		}
		if summary.Pinned {
			t.Fatalf("%s: expected pin to be cleared after reset, got %+v", tc.name, summary)
		}
		if summary.SignedCount != 1 {
			t.Fatalf("%s: expected signed history to be kept, got %+v", tc.name, summary)
		}
		if summary.Left != tc.wantLeft {
			t.Fatalf("%s: expected Left=%v to be kept, got %+v", tc.name, tc.wantLeft, summary)
		}
		if strings.Contains(string(raw), "0x1111111111111111111111111111111111111111111111111111111111111111") {
			t.Fatalf("%s: expected hotkey pin to be cleared", tc.name)
		}
	}

	// Damaged file must be moved aside with a message.
	if _, err := os.Stat(damagedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected damaged state file to be moved aside, stat err=%v", err)
	}
	movedMatches, err := filepath.Glob(damagedPath + ".damaged.*")
	if err != nil || len(movedMatches) != 1 {
		t.Fatalf("expected 1 moved-aside damaged file, got %v (err=%v)", movedMatches, err)
	}
	if !strings.Contains(out.String(), removedDamaged) || !strings.Contains(out.String(), "moved aside") {
		t.Fatalf("expected reset output to report moved-aside damaged file, got %q", out.String())
	}

	// After reset, slot A with sibling pin lookup enabled must pin the new consent and sign.
	clientA := fleetAutoId(t, fleetAutoClientA)
	device := fleetAutoDevice(t, server, dir, fleetAutoClientA)
	device.SetSiblingColdkeyPin(providerFleetSiblingLock(dir), func(nid connect.Id) ([]*fleetdevice.SaltedColdkeyHash, error) {
		return loadProviderFleetSiblingColdkeyPins(dir, clientA, nid)
	})
	result, err := device.CheckSync(t.Context())
	if err != nil {
		t.Fatalf("CheckSync after reset: %v", err)
	}
	if result.Action != fleetdevice.SnFleetDeviceActionSigned {
		t.Fatalf("expected signed after reset, got %+v", result)
	}
}

// fleetAutoPinnedState writes an unreachable saved state with a pinned payout
// wallet, hotkey and one signed binding for the given network.
func fleetAutoPinnedState(t *testing.T, dir, clientId, networkId string, left bool) string {
	t.Helper()
	var key [32]byte
	key[0], key[31] = 0xaa, 0xbb
	hash, err := fleetdevice.HashColdkey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"schema":             "urnetwork-fleet-device-state-v1",
		"network_id":         networkId,
		"client_id":          clientId,
		"coldkey_hash":       hash,
		"consent_generation": 2,
		"hotkey":             "0x1111111111111111111111111111111111111111111111111111111111111111",
		"signed": []map[string]any{
			{"digest": "0x22", "generation": 1, "binding_json": "{}", "hotkey_signature": "0x33", "client_signature": "0x44"},
		},
		"left": left,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, providerFleetStateDirName, clientId+".json")
	fleetAutoWrite(t, path, raw)
	return path
}

// S1: reset clears pins only in unreachable states saved for the home's current
// network. A state another network saved keeps its pins and history.
func TestProviderFleetResetKeepsUnreachablePinsOfAnotherNetwork(t *testing.T) {
	dir := fleetAutoHome(t)
	vectors, seed := fleetAutoReadVectors(t)
	fleetAutoWrite(t, filepath.Join(dir, ".provider.key"), seed)
	fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA})

	const (
		ownClient   = "019b2e10-0000-4d3e-8f01-0000000000c9"
		otherClient = "019b2e10-0000-4d3e-8f01-0000000000ca"
		otherNet    = "019b2e10-0000-4d3e-8f01-0000000000ff"
	)
	ownPath := fleetAutoPinnedState(t, dir, ownClient, vectors.NetworkId, false)
	otherPath := fleetAutoPinnedState(t, dir, otherClient, otherNet, true)
	otherBefore, err := os.ReadFile(otherPath)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := fleetReset(&out); err != nil {
		t.Fatalf("fleetReset: %v", err)
	}

	ownRaw, err := os.ReadFile(ownPath)
	if err != nil {
		t.Fatal(err)
	}
	ownSummary, err := fleetdevice.InspectDeviceState(string(ownRaw))
	if err != nil || ownSummary.Pinned || ownSummary.SignedCount != 1 {
		t.Fatalf("expected the current network's unreachable state to forget its pin and keep history, got %+v err=%v", ownSummary, err)
	}
	otherRaw, err := os.ReadFile(otherPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(otherRaw, otherBefore) {
		t.Fatalf("expected another network's saved state to stay untouched, got %s", otherRaw)
	}
	otherSummary, err := fleetdevice.InspectDeviceState(string(otherRaw))
	if err != nil || !otherSummary.Pinned || otherSummary.SignedCount != 1 || !otherSummary.Left {
		t.Fatalf("expected another network's pins, history and leave state to be kept, got %+v err=%v", otherSummary, err)
	}
}

// S2: reset moves aside only state text it read and does not parse. A file it
// cannot read now, and a state of an unknown schema, stay in place.
func TestProviderFleetResetLeavesUnreadableAndUnknownSchemaStates(t *testing.T) {
	t.Run("unknown schema", func(t *testing.T) {
		dir := fleetAutoHome(t)
		vectors, seed := fleetAutoReadVectors(t)
		fleetAutoWrite(t, filepath.Join(dir, ".provider.key"), seed)
		fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA})
		const client = "019b2e10-0000-4d3e-8f01-0000000000cb"
		path := filepath.Join(dir, providerFleetStateDirName, client+".json")
		before := []byte(`{"schema":"urnetwork-fleet-device-state-v2","network_id":"` + vectors.NetworkId + `","client_id":"` + client + `"}`)
		fleetAutoWrite(t, path, before)

		var out bytes.Buffer
		err := fleetReset(&out)
		if err == nil || !strings.Contains(err.Error(), "unknown schema") {
			t.Fatalf("expected reset to report the unknown schema, got err=%v out=%q", err, out.String())
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil || !bytes.Equal(raw, before) {
			t.Fatalf("expected the newer state to stay in place, got %q err=%v", raw, readErr)
		}
		if moved, _ := filepath.Glob(path + ".damaged.*"); len(moved) != 0 {
			t.Fatalf("expected no moved-aside copy, got %v", moved)
		}
	})

	t.Run("unreadable now", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("needs a non-root user for the EACCES on the state file")
		}
		if runtime.GOOS == "windows" {
			t.Skip("file modes do not deny a read on Windows")
		}
		dir := fleetAutoHome(t)
		vectors, seed := fleetAutoReadVectors(t)
		fleetAutoWrite(t, filepath.Join(dir, ".provider.key"), seed)
		fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA})
		const client = "019b2e10-0000-4d3e-8f01-0000000000cc"
		path := fleetAutoPinnedState(t, dir, client, vectors.NetworkId, true)
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

		var out bytes.Buffer
		err := fleetReset(&out)
		if err == nil || !strings.Contains(err.Error(), "left in place") {
			t.Fatalf("expected reset to report the unreadable file and leave it, got err=%v out=%q", err, out.String())
		}
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("expected the unreadable state to stay in place, stat err=%v", statErr)
		}
		if moved, _ := filepath.Glob(path + ".damaged.*"); len(moved) != 0 {
			t.Fatalf("expected no moved-aside copy, got %v", moved)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatal(readErr)
		}
		summary, inspectErr := fleetdevice.InspectDeviceState(string(raw))
		if inspectErr != nil || !summary.Pinned || !summary.Left || summary.SignedCount != 1 {
			t.Fatalf("expected the healthy file to keep its pins and history, got %+v err=%v", summary, inspectErr)
		}
	})
}

// T1: reset reads the current network from the home's own jwt file, and uses
// the slot tokens only when that file names no network. A configured proxy
// that has not started since an account switch still holds an old token.
func TestProviderFleetResetReadsNetworkFromHomeJwt(t *testing.T) {
	const (
		ownClient   = "019b2e10-0000-4d3e-8f01-0000000000c9"
		otherClient = "019b2e10-0000-4d3e-8f01-0000000000ca"
		otherNet    = "019b2e10-0000-4d3e-8f01-0000000000ff"
	)
	setup := func(t *testing.T) (string, string, string) {
		dir := fleetAutoHome(t)
		vectors, seed := fleetAutoReadVectors(t)
		fleetAutoWrite(t, filepath.Join(dir, ".provider.key"), seed)
		fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA})
		ownPath := fleetAutoPinnedState(t, dir, ownClient, vectors.NetworkId, false)
		otherPath := fleetAutoPinnedState(t, dir, otherClient, otherNet, true)
		return dir, ownPath, otherPath
	}
	t.Run("home jwt names the current account", func(t *testing.T) {
		dir, ownPath, otherPath := setup(t)
		otherToken, err := gojwt.NewWithClaims(gojwt.SigningMethodNone, gojwt.MapClaims{"network_id": otherNet, "client_id": ownClient}).SignedString(gojwt.UnsafeAllowNoneSignatureType)
		if err != nil {
			t.Fatal(err)
		}
		fleetAutoWrite(t, filepath.Join(dir, "jwt"), []byte(otherToken))
		ownBefore, err := os.ReadFile(ownPath)
		if err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer
		if err := fleetReset(&out); err != nil {
			t.Fatalf("fleetReset: %v", err)
		}
		ownAfter, err := os.ReadFile(ownPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(ownAfter, ownBefore) {
			t.Fatalf("expected the old account's state to stay untouched, got %s", ownAfter)
		}
		otherAfter, err := os.ReadFile(otherPath)
		if err != nil {
			t.Fatal(err)
		}
		otherSummary, err := fleetdevice.InspectDeviceState(string(otherAfter))
		if err != nil || otherSummary.Pinned || otherSummary.SignedCount != 1 {
			t.Fatalf("expected the home jwt's network state to forget its pin and keep history, got %+v err=%v", otherSummary, err)
		}
	})
	t.Run("slot tokens when the home jwt names no network", func(t *testing.T) {
		_, ownPath, otherPath := setup(t)
		var out bytes.Buffer
		if err := fleetReset(&out); err != nil {
			t.Fatalf("fleetReset: %v", err)
		}
		ownAfter, err := os.ReadFile(ownPath)
		if err != nil {
			t.Fatal(err)
		}
		ownSummary, err := fleetdevice.InspectDeviceState(string(ownAfter))
		if err != nil || ownSummary.Pinned || ownSummary.SignedCount != 1 {
			t.Fatalf("expected the slot token's network state to forget its pin and keep history, got %+v err=%v", ownSummary, err)
		}
		otherAfter, err := os.ReadFile(otherPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(otherAfter), `"left":true`) || !strings.Contains(string(otherAfter), `"coldkey_hash"`) {
			t.Fatalf("expected another network's state to keep its pins and leave state, got %s", otherAfter)
		}
	})
}

// T2: a state of a newer schema whose other fields changed type is still read
// as a newer schema and left in place, not moved aside as damaged text.
func TestProviderFleetResetLeavesNewerSchemaWithChangedFieldTypes(t *testing.T) {
	dir := fleetAutoHome(t)
	vectors, seed := fleetAutoReadVectors(t)
	fleetAutoWrite(t, filepath.Join(dir, ".provider.key"), seed)
	fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA})
	const client = "019b2e10-0000-4d3e-8f01-0000000000cd"
	path := filepath.Join(dir, providerFleetStateDirName, client+".json")
	before := []byte(`{"schema":"urnetwork-fleet-device-state-v2","network_id":"` + vectors.NetworkId + `","signed":{"1":{}}}`)
	fleetAutoWrite(t, path, before)

	var out bytes.Buffer
	err := fleetReset(&out)
	if err == nil || !strings.Contains(err.Error(), "unknown schema") {
		t.Fatalf("expected reset to report the unknown schema, got err=%v out=%q", err, out.String())
	}
	raw, readErr := os.ReadFile(path)
	if readErr != nil || !bytes.Equal(raw, before) {
		t.Fatalf("expected the newer state to stay in place, got %q err=%v", raw, readErr)
	}
	if moved, _ := filepath.Glob(path + ".damaged.*"); len(moved) != 0 {
		t.Fatalf("expected no moved-aside copy, got %v", moved)
	}
}

// S3: a provider home that happens to sit under a folder named operators keeps
// its own check directory. Only a provider state folder below the home is an
// operator child's base.
func TestProviderOperatorParentStateDirNeedsURNStateBase(t *testing.T) {
	standalone := filepath.Join(t.TempDir(), "operators", "bob", ".urnetwork")
	if parent, ok := providerOperatorParentStateDir(standalone); ok || parent != "" {
		t.Fatalf("expected a standalone home under an operators folder to map nowhere, got %q ok=%v", parent, ok)
	}
	base := filepath.Join(t.TempDir(), ".urnetwork")
	child := filepath.Join(base, "operators", "alpha.example", ".urnetwork")
	if parent, ok := providerOperatorParentStateDir(child); !ok || parent != base {
		t.Fatalf("expected the operator child to map to %s, got %q ok=%v", base, parent, ok)
	}
}

// R3: ensureProviderClientKeySeed lock wait exceeds the full retry backoff total.
func TestProviderClientKeyLockTimeoutExceedsRetryTotal(t *testing.T) {
	var retryTotal time.Duration
	for _, d := range providerIdentityRetryBackoff {
		retryTotal += d
	}
	wait := providerClientKeyLockTimeout()
	if wait <= retryTotal {
		t.Fatalf("lock wait %v must exceed retry total %v", wait, retryTotal)
	}
}

// R4: turning hot restart off at runtime stops new bindings from being signed.
func TestProviderFleetHotRestartOffAtRuntimeStopsSigning(t *testing.T) {
	dir := fleetAutoHome(t)
	vectors, seed := fleetAutoReadVectors(t)
	server := newFleetAutoServer(t)
	server.work = vectors.Work
	fleetAutoWrite(t, filepath.Join(dir, ".provider.key"), seed)
	fleetAutoWriteStore(t, dir, map[string]string{"direct": fleetAutoClientA})

	var logBuf bytes.Buffer
	device := fleetAutoDevice(t, server, dir, fleetAutoClientA)
	device.SetCanSign(providerFleetHotRestartCheck(0, &logBuf))

	// Flip hot_restart off at runtime via control state (same path as control_socket.go).
	prev, hadPrev := globalControlState.get("hot_restart")
	globalControlState.set("hot_restart", "off")
	t.Cleanup(func() {
		if hadPrev {
			globalControlState.set("hot_restart", prev)
		} else {
			globalControlState.clear("hot_restart")
		}
	})

	if _, err := device.CheckSync(t.Context()); err == nil || !strings.Contains(err.Error(), "hot restart") {
		t.Fatalf("expected runtime hot restart refusal, got %v", err)
	}
	if len(server.signatures) != 0 {
		t.Fatalf("expected no signature sent while hot restart is off, got %v", server.signatures)
	}
	if !strings.Contains(logBuf.String(), "hot restart is off") {
		t.Fatalf("expected log message about hot restart off, got %q", logBuf.String())
	}

	// Re-enabling hot_restart allows signing to proceed.
	globalControlState.set("hot_restart", "on")
	result, err := device.CheckSync(t.Context())
	if err != nil || result.Action != fleetdevice.SnFleetDeviceActionSigned {
		t.Fatalf("expected signed after re-enabling hot restart, got result=%+v err=%v", result, err)
	}
}
