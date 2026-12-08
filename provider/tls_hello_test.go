package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	connect "github.com/urnetwork/connect"
)

// tls_hello is a control key and a live one: without the controlKeys entry
// set/clear reject it, and without the liveEffectKeys entry every change would
// claim to need a restart it does not need. The gate it drives is what the
// dialers read, so these tests assert connect's gate, not a provider field.
func TestTlsHelloKeyIsLive(t *testing.T) {
	if !controlKeys["tls_hello"] {
		t.Fatal("controlKeys has no tls_hello entry: set/clear would reject it and it could never persist")
	}
	if needsRestart("tls_hello") {
		t.Fatal("tls_hello is applied live: needsRestart must be false")
	}
}

// Nothing but on and off is a hello. The provider's server-side validation and
// urnet-tools' client-side table must agree, and neither accepts the loose
// on-ish spellings the on|off env vars tolerate (URNETWORK_TLS_HELLO=1 is a
// startup convenience, not a value the socket persists).
func TestTlsHelloValidation(t *testing.T) {
	for _, good := range []string{"on", "off", "ON", "Off", "oFf", "chrome", "go", "Chrome", "GO", " go "} {
		if err := validateControlValue("tls_hello", good); err != nil {
			t.Errorf("validateControlValue(tls_hello, %q) = %v, want accepted", good, err)
		}
	}
	for _, bad := range []string{"", "maybe", "1", "true", "yes", "0", "firefox", "go chrome"} {
		if err := validateControlValue("tls_hello", bad); err == nil {
			t.Errorf("validateControlValue(tls_hello, %q) accepted a value that is not go, chrome, on or off", bad)
		}
	}
}

// A set applies at once, in both directions, and a clear hands the decision
// back to URNETWORK_TLS_HELLO: a box whose environment asks for the Chrome
// hello follows it again, one that asks for Go's hello keeps it, and one
// without the variable goes to the default, the Chrome hello.
func TestTlsHelloAppliesLiveAndClearsToEnv(t *testing.T) {
	oldState := globalControlState
	t.Cleanup(func() {
		globalControlState = oldState
		connect.SetTlsClientHelloChrome(false)
	})

	t.Setenv("URNETWORK_TLS_HELLO", "")
	globalControlState = newControlState()

	if err := applyLiveSideEffect("tls_hello", "on"); err != nil || !connect.TlsClientHelloChrome() {
		t.Fatalf("set on: err=%v chrome=%v", err, connect.TlsClientHelloChrome())
	}
	if err := applyLiveSideEffect("tls_hello", "off"); err != nil || connect.TlsClientHelloChrome() {
		t.Fatalf("set off: err=%v chrome=%v", err, connect.TlsClientHelloChrome())
	}

	t.Setenv("URNETWORK_TLS_HELLO", "chrome")
	connect.SetTlsClientHelloChrome(false)
	if err := applyLiveDefault("tls_hello"); err != nil || !connect.TlsClientHelloChrome() {
		t.Fatalf("clear with URNETWORK_TLS_HELLO=chrome: err=%v chrome=%v", err, connect.TlsClientHelloChrome())
	}
	t.Setenv("URNETWORK_TLS_HELLO", "go")
	if err := applyLiveDefault("tls_hello"); err != nil || connect.TlsClientHelloChrome() {
		t.Fatalf("clear with URNETWORK_TLS_HELLO=go: err=%v chrome=%v", err, connect.TlsClientHelloChrome())
	}
	t.Setenv("URNETWORK_TLS_HELLO", "")
	connect.SetTlsClientHelloChrome(false)
	if err := applyLiveDefault("tls_hello"); err != nil || !connect.TlsClientHelloChrome() {
		t.Fatalf("clear with URNETWORK_TLS_HELLO unset: err=%v chrome=%v, want the Chrome default", err, connect.TlsClientHelloChrome())
	}
}

// The startup replay puts the gate where the setting says, and it runs in both
// directions: an unset key follows URNETWORK_TLS_HELLO (on and off), and a
// persisted value beats the environment either way. Leaving the gate wherever a
// previous run left it would make a restart's hello depend on history.
func TestTlsHelloStartupReplay(t *testing.T) {
	oldState := globalControlState
	t.Cleanup(func() {
		globalControlState = oldState
		connect.SetTlsClientHelloChrome(false)
	})

	state := newControlState()
	globalControlState = state

	// unset key, environment on: the gate must be on at startup
	t.Setenv("URNETWORK_TLS_HELLO", "on")
	connect.SetTlsClientHelloChrome(false)
	applyPersistedRuntimeTuning(state)
	if !connect.TlsClientHelloChrome() {
		t.Fatal("unset key with URNETWORK_TLS_HELLO=on: the gate must follow the environment at startup")
	}

	// unset key, environment go: the gate must go back to Go's hello, not stay
	// where the previous replay left it
	t.Setenv("URNETWORK_TLS_HELLO", "go")
	connect.SetTlsClientHelloChrome(true)
	applyPersistedRuntimeTuning(state)
	if connect.TlsClientHelloChrome() {
		t.Fatal("unset key with URNETWORK_TLS_HELLO=go: the gate must return to Go's hello at startup")
	}

	// unset key, no environment: the default is the Chrome hello
	t.Setenv("URNETWORK_TLS_HELLO", "")
	connect.SetTlsClientHelloChrome(false)
	applyPersistedRuntimeTuning(state)
	if !connect.TlsClientHelloChrome() {
		t.Fatal("unset key and no URNETWORK_TLS_HELLO: the gate must start on the Chrome default")
	}

	// a persisted on is replayed even with the environment asking for Go's hello
	t.Setenv("URNETWORK_TLS_HELLO", "go")
	if err := state.set("tls_hello", "on"); err != nil {
		t.Fatal(err)
	}
	connect.SetTlsClientHelloChrome(false)
	applyPersistedRuntimeTuning(state)
	if !connect.TlsClientHelloChrome() {
		t.Fatal("a persisted on must be replayed at startup")
	}

	// and a persisted off beats an environment that says on
	t.Setenv("URNETWORK_TLS_HELLO", "on")
	if err := state.set("tls_hello", "off"); err != nil {
		t.Fatal(err)
	}
	connect.SetTlsClientHelloChrome(true)
	applyPersistedRuntimeTuning(state)
	if connect.TlsClientHelloChrome() {
		t.Fatal("a persisted off must beat URNETWORK_TLS_HELLO=on at startup")
	}
}

// Through the socket's own set and clear commands, which is what an operator
// runs: the value persists, applying it needs no restart, and clearing it
// returns to URNETWORK_TLS_HELLO rather than to a hardcoded default.
func TestTlsHelloControlSocketSetAndClear(t *testing.T) {
	withTempHome(t)
	oldState := globalControlState
	t.Cleanup(func() {
		globalControlState = oldState
		connect.SetTlsClientHelloChrome(false)
	})

	state := newControlState()
	globalControlState = state
	t.Setenv("URNETWORK_TLS_HELLO", "on")

	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "tls_hello", Value: "on"})
	if !resp.OK || resp.NeedsRestart {
		t.Fatalf("set on: ok=%v needs_restart=%v error=%q", resp.OK, resp.NeedsRestart, resp.Error)
	}
	if !connect.TlsClientHelloChrome() {
		t.Fatal("set on did not turn the Chrome hello on")
	}
	if v, ok := state.get("tls_hello"); !ok || v != "on" {
		t.Fatalf("set on persisted %q, %v", v, ok)
	}

	// off is a real value, not a clear: on a box whose environment says on, a
	// clear would come back up with the Chrome hello
	resp = handleControlRequest(state, controlRequest{Cmd: "set", Key: "tls_hello", Value: "off"})
	if !resp.OK || resp.NeedsRestart {
		t.Fatalf("set off: ok=%v needs_restart=%v error=%q", resp.OK, resp.NeedsRestart, resp.Error)
	}
	if connect.TlsClientHelloChrome() {
		t.Fatal("set off left the Chrome hello on")
	}
	if v, ok := state.get("tls_hello"); !ok || v != "off" {
		t.Fatalf("set off persisted %q, %v", v, ok)
	}

	resp = handleControlRequest(state, controlRequest{Cmd: "clear", Key: "tls_hello"})
	if !resp.OK || resp.NeedsRestart {
		t.Fatalf("clear: ok=%v needs_restart=%v error=%q", resp.OK, resp.NeedsRestart, resp.Error)
	}
	if !connect.TlsClientHelloChrome() {
		t.Fatal("clear on a box with URNETWORK_TLS_HELLO=on must follow the environment")
	}
	if _, ok := state.get("tls_hello"); ok {
		t.Fatal("clear left the key in the persisted state")
	}
}

// chrome and go are the plain names of the two hellos. on and off are the
// older spellings of the same setting: on is the Chrome hello and off is Go's.
// The state always holds on or off, so an older reader of the state file and a
// downgrade see the vocabulary they know.
func TestTlsHelloNamesMapToOnAndOff(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  string
	}{
		{"chrome", "on"}, {"Chrome", "on"}, {" CHROME ", "on"}, {"on", "on"}, {"ON", "on"},
		{"go", "off"}, {"Go", "off"}, {" go ", "off"}, {"off", "off"}, {"OFF", "off"},
	} {
		got, ok := canonicalTlsHelloValue(tc.value)
		if !ok || got != tc.want {
			t.Errorf("canonicalTlsHelloValue(%q) = %q, %v, want %q", tc.value, got, ok, tc.want)
		}
	}
	for _, bad := range []string{"", "maybe", "1", "firefox"} {
		if got, ok := canonicalTlsHelloValue(bad); ok {
			t.Errorf("canonicalTlsHelloValue(%q) = %q, want it rejected", bad, got)
		}
	}
}

func TestTlsHelloControlSocketSetsByName(t *testing.T) {
	withTempHome(t)
	oldState := globalControlState
	t.Cleanup(func() {
		globalControlState = oldState
		connect.SetTlsClientHelloChrome(false)
	})
	state := newControlState()
	globalControlState = state
	t.Setenv("URNETWORK_TLS_HELLO", "go")

	resp := handleControlRequest(state, controlRequest{Cmd: "set", Key: "tls_hello", Value: "chrome"})
	if !resp.OK || resp.NeedsRestart {
		t.Fatalf("set chrome: ok=%v needs_restart=%v error=%q", resp.OK, resp.NeedsRestart, resp.Error)
	}
	if !connect.TlsClientHelloChrome() {
		t.Fatal("set chrome did not turn the Chrome hello on")
	}
	if v, ok := state.get("tls_hello"); !ok || v != "on" {
		t.Fatalf("set chrome persisted %q, %v, want on", v, ok)
	}

	resp = handleControlRequest(state, controlRequest{Cmd: "set", Key: "tls_hello", Value: "Go"})
	if !resp.OK || resp.NeedsRestart {
		t.Fatalf("set Go: ok=%v needs_restart=%v error=%q", resp.OK, resp.NeedsRestart, resp.Error)
	}
	if connect.TlsClientHelloChrome() {
		t.Fatal("set Go left the Chrome hello on")
	}
	if v, ok := state.get("tls_hello"); !ok || v != "off" {
		t.Fatalf("set Go persisted %q, %v, want off", v, ok)
	}

	resp = handleControlRequest(state, controlRequest{Cmd: "set", Key: "tls_hello", Value: "firefox"})
	if resp.OK {
		t.Fatal("set firefox was accepted")
	}
	if !strings.Contains(resp.Error, "go or chrome") {
		t.Fatalf("the error does not name the choices: %q", resp.Error)
	}
}

func TestTlsHelloStartupEnvironmentTakesTheNames(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		// the default is chrome, and only go, off, 0, false and no keep Go's hello
		{"", true}, {"chrome", true}, {"Chrome", true}, {"on", true}, {"1", true}, {"true", true}, {"yes", true}, {"unknown", true},
		{"go", false}, {"GO", false}, {"off", false}, {"0", false}, {"false", false}, {"no", false},
	} {
		t.Setenv("URNETWORK_TLS_HELLO", tc.value)
		if got := tlsHelloChromeEnv(); got != tc.want {
			t.Errorf("URNETWORK_TLS_HELLO=%q: chrome=%v, want %v", tc.value, got, tc.want)
		}
	}
}

// A stored tls_hello value can reach the state through the pending file or a
// persisted state file with any spelling, not only the on|off the socket
// stores. The resolver reads every spelling the same way, and an unknown value
// follows the environment.
func TestTlsHelloResolvesEveryStoredSpelling(t *testing.T) {
	for _, c := range []struct {
		env    string
		stored string
		want   bool
	}{
		{"", "chrome", true},
		{"go", "chrome", true},
		{"", "go", false},
		{"chrome", "go", false},
		{"", "on", true},
		{"", "off", false},
		{"", "CHROME", true},
		{"", " Go ", false},
		// an unknown stored value follows the environment
		{"", "nonsense", true},
		{"go", "nonsense", false},
	} {
		t.Setenv("URNETWORK_TLS_HELLO", c.env)
		state := newControlState()
		state.values["tls_hello"] = c.stored
		if got := resolveTlsHello(state); got != c.want {
			t.Errorf("env=%q stored=%q: resolveTlsHello = %v, want %v", c.env, c.stored, got, c.want)
		}
	}
}

// A provider command that does not go through provide() (auth, claim, wallet)
// sets the gate from the stored value, then from the environment default.
func TestInitTlsHelloForCommandFollowsTheStoredValueThenTheEnvironment(t *testing.T) {
	withTempHome(t)
	t.Setenv("URNETWORK_TLS_HELLO", "")
	t.Cleanup(connect.ResetTlsClientHelloGate)

	connect.SetTlsClientHelloChrome(false)
	initTlsHelloForCommand()
	if !connect.TlsClientHelloChrome() {
		t.Fatal("no state file and no environment value: want the Chrome hello")
	}

	t.Setenv("URNETWORK_TLS_HELLO", "go")
	initTlsHelloForCommand()
	if connect.TlsClientHelloChrome() {
		t.Fatal("URNETWORK_TLS_HELLO=go: want Go's hello")
	}

	// a stored on beats an environment that says go
	state := newControlState()
	if err := state.set("tls_hello", "on"); err != nil {
		t.Fatal(err)
	}
	if err := state.persist(); err != nil {
		t.Fatal(err)
	}
	initTlsHelloForCommand()
	if !connect.TlsClientHelloChrome() {
		t.Fatal("a stored on with URNETWORK_TLS_HELLO=go: want the Chrome hello")
	}
}

// A `set tls-hello go` queued while no provider runs holds for auth and claim.
func TestInitTlsHelloForCommandReadsThePendingQueue(t *testing.T) {
	home := withTempHome(t)
	t.Setenv("URNETWORK_TLS_HELLO", "")
	t.Cleanup(connect.ResetTlsClientHelloGate)
	path := filepath.Join(home, ".urnetwork", "pending_overrides.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`[{"op":"set","key":"tls_hello","value":"off"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	initTlsHelloForCommand()
	if connect.TlsClientHelloChrome() {
		t.Fatal("a queued tls_hello off: want Go's hello")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the queue must stay for provide() to merge: %v", err)
	}
}
