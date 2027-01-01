package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// installTestPlatformAuth installs the process check for the urls and removes
// it after the test.
func installTestPlatformAuth(t *testing.T, apiUrl string, connectUrl string, state *controlState) *platformAuthCheck {
	t.Helper()
	previous := globalPlatformAuth.Load()
	t.Cleanup(func() {
		globalPlatformAuth.Store(previous)
		connect.SetDefaultPlatformAuthPolicy(nil)
	})
	installPlatformAuth(apiUrl, connectUrl, state)
	check := globalPlatformAuth.Load()
	if check == nil {
		t.Fatal("no platform auth check installed")
	}
	return check
}

func TestPlatformAuthValues(t *testing.T) {
	for value, want := range map[string]string{
		"default": "default", "DEFAULT": "default", "on": "on", " On ": "on", "off": "off",
	} {
		if got, ok := canonicalPlatformAuthValue(value); !ok || got != want {
			t.Errorf("%q = %q %t, want %q", value, got, ok, want)
		}
	}
	for _, bad := range []string{"", "enforce", "true", "1"} {
		if _, ok := canonicalPlatformAuthValue(bad); ok {
			t.Errorf("%q is accepted", bad)
		}
		if err := validateControlValue("platform_auth", bad); err == nil {
			t.Errorf("the control socket accepts %q", bad)
		}
	}
	if !controlKeys["platform_auth"] || !liveEffectKeys["platform_auth"] {
		t.Fatal("platform_auth is not a live control key")
	}
}

// The stored value beats the environment, and an unset or unknown value follows
// it.
func TestPlatformAuthResolution(t *testing.T) {
	for _, c := range []struct {
		env    string
		stored string
		want   string
	}{
		{want: "default"},
		{env: "on", want: "on"},
		{env: "off", want: "off"},
		{env: "bogus", want: "default"},
		{env: "on", stored: "off", want: "off"},
		{env: "off", stored: "default", want: "default"},
		{env: "on", stored: "bogus", want: "on"},
	} {
		t.Setenv("URNETWORK_PLATFORM_AUTH", c.env)
		state := newControlState()
		if c.stored != "" {
			if err := state.set("platform_auth", c.stored); err != nil {
				t.Fatal(err)
			}
		}
		if got := resolvePlatformAuth(state); got != c.want {
			t.Errorf("env %q stored %q = %q, want %q", c.env, c.stored, got, c.want)
		}
	}
}

// Only the names of the platform whose roots are pinned are checked. A custom
// url is not, and the status says so.
func TestPlatformAuthChecksOnlyThePinnedPlatform(t *testing.T) {
	t.Setenv("URNETWORK_PLATFORM_AUTH", "")
	check := installTestPlatformAuth(t, DefaultApiUrl, DefaultConnectUrl, newControlState())
	for _, host := range []string{
		"api.bringyour.com", "api-v4.bringyour.com", "api-v6.bringyour.com",
		"connect.bringyour.com", "connect-v4.bringyour.com", "connect-v6.bringyour.com",
	} {
		if !check.policy.Applies(host) {
			t.Errorf("%s is not checked", host)
		}
	}
	if connect.DefaultClientStrategySettings().PlatformAuthPolicy != check.policy {
		t.Fatal("new strategies do not carry the check")
	}

	check = installTestPlatformAuth(t, "https://api.other.example", "wss://connect.bringyour.com.evil.example", newControlState())
	for _, host := range []string{"api.other.example", "api-v4.other.example", "connect.bringyour.com.evil.example"} {
		if check.policy.Applies(host) {
			t.Errorf("%s, another operator's host, is checked", host)
		}
	}
	snapshot := check.snapshot()
	if snapshot.State != platformAuthStateCustom || !slices.Equal(snapshot.Unchecked, []string{"api", "connect"}) {
		t.Fatalf("snapshot = %+v", snapshot)
	}

	check = installTestPlatformAuth(t, "https://api.ur.network", "wss://connect.other.example", newControlState())
	if !check.policy.Applies("api.ur.network") || check.policy.Applies("connect.other.example") {
		t.Fatal("want the ur.network api checked and the custom connect url not")
	}
	snapshot = check.snapshot()
	if snapshot.State != platformAuthStateNotChecked || !slices.Equal(snapshot.Unchecked, []string{"connect"}) {
		t.Fatalf("snapshot = %+v", snapshot)
	}
}

// The three values set what the policy does, live.
func TestPlatformAuthSetAppliesLive(t *testing.T) {
	withTempHome(t)
	t.Setenv("URNETWORK_PLATFORM_AUTH", "")
	state := newControlState()
	check := installTestPlatformAuth(t, DefaultApiUrl, DefaultConnectUrl, state)
	expect := func(value string, applies bool, refuses bool) {
		t.Helper()
		if got := check.policy.Applies("api.bringyour.com"); got != applies {
			t.Errorf("%s: checks = %t", value, got)
		}
		if got := check.policy.Refuses("api.bringyour.com"); got != refuses {
			t.Errorf("%s: refuses = %t", value, got)
		}
		if got := check.snapshot().Mode; got != value {
			t.Errorf("mode = %q, want %q", got, value)
		}
	}
	expect("default", true, false)
	for _, c := range []struct {
		value   string
		applies bool
		refuses bool
	}{
		{"on", true, true},
		{"off", false, false},
		{"default", true, false},
	} {
		response := handleControlRequest(state, controlRequest{Cmd: "set", Key: "platform_auth", Value: strings.ToUpper(c.value)})
		if !response.OK || response.NeedsRestart {
			t.Fatalf("set %s: %+v", c.value, response)
		}
		if stored, _ := state.get("platform_auth"); stored != c.value {
			t.Errorf("stored %q, want %q", stored, c.value)
		}
		expect(c.value, c.applies, c.refuses)
	}

	// a clear hands the decision back to the environment
	t.Setenv("URNETWORK_PLATFORM_AUTH", "on")
	if response := handleControlRequest(state, controlRequest{Cmd: "clear", Key: "platform_auth"}); !response.OK {
		t.Fatalf("clear: %+v", response)
	}
	expect("on", true, true)
}

// A stored or queued value holds for the commands that never start the control
// socket, such as auth and claim.
func TestPlatformAuthHoldsForOneShotCommands(t *testing.T) {
	home := withTempHome(t)
	t.Setenv("URNETWORK_PLATFORM_AUTH", "")
	dir := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pending_overrides.json"), []byte(`[{"op":"set","key":"platform_auth","value":"on"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	previous := globalPlatformAuth.Load()
	t.Cleanup(func() {
		globalPlatformAuth.Store(previous)
		connect.SetDefaultPlatformAuthPolicy(nil)
	})
	initPlatformAuthForCommand(DefaultApiUrl, DefaultConnectUrl)
	if check := globalPlatformAuth.Load(); check == nil || !check.policy.Refuses("api.bringyour.com") {
		t.Fatal("the queued on does not hold")
	}
}

func TestPlatformAuthStatusAndWarnings(t *testing.T) {
	t.Setenv("URNETWORK_PLATFORM_AUTH", "")
	check := installTestPlatformAuth(t, DefaultApiUrl, DefaultConnectUrl, newControlState())
	now := time.Unix(1_000_000, 0)
	check.now = func() time.Time { return now }

	if snapshot := check.snapshot(); snapshot.State != platformAuthStateNotChecked {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	check.observe("api.bringyour.com", connect.PlatformAuthOutcomeVerified)
	if snapshot := check.snapshot(); snapshot.State != platformAuthStateVerified || snapshot.Verified != 1 {
		t.Fatalf("snapshot = %+v", snapshot)
	}

	out := captureTlog(t, func() {
		for range 5 {
			check.observe("connect.bringyour.com", connect.PlatformAuthOutcomeUnavailable)
		}
		check.written.Wait()
	})
	if got := strings.Count(out, "[platform-auth]"); got != 1 {
		t.Fatalf("%d warnings for 5 failures at one time: %q", got, out)
	}
	for _, want := range []string{"connect.bringyour.com", "unavailable", "connection kept"} {
		if !strings.Contains(out, want) {
			t.Errorf("the warning lacks %q: %q", want, out)
		}
	}
	snapshot := check.snapshot()
	if snapshot.State != platformAuthStateFailed || snapshot.Failed != 5 || snapshot.Reason != "unavailable" {
		t.Fatalf("snapshot = %+v", snapshot)
	}

	now = now.Add(platformAuthWarnInterval)
	captureTlog(t, func() { check.setValue("on") })
	out = captureTlog(t, func() {
		check.observe("api.bringyour.com", connect.PlatformAuthOutcomeUnavailable)
		check.written.Wait()
	})
	for _, want := range []string{"connection refused", "4 more"} {
		if !strings.Contains(out, want) {
			t.Errorf("the warning lacks %q: %q", want, out)
		}
	}

	captureTlog(t, func() { check.setValue("off") })
	if snapshot := check.snapshot(); snapshot.State != platformAuthStateOff {
		t.Fatalf("snapshot = %+v", snapshot)
	}
}

// The warning and the applied line say what turning on does to connections
// that are already open.
func TestPlatformAuthLinesSayWhatOnDoesToOpenConnections(t *testing.T) {
	withTempHome(t)
	t.Setenv("URNETWORK_PLATFORM_AUTH", "")
	state := newControlState()
	check := installTestPlatformAuth(t, DefaultApiUrl, DefaultConnectUrl, state)
	warning := captureTlog(t, func() {
		check.observe("api.bringyour.com", connect.PlatformAuthOutcomeUnavailable)
		check.written.Wait()
	})
	for _, want := range []string{"urnet-tools set platform-auth on", "dials again", "restart claim daemons"} {
		if !strings.Contains(warning, want) {
			t.Errorf("the warning lacks %q: %q", want, warning)
		}
	}
	applied := captureTlog(t, func() {
		handleControlRequest(state, controlRequest{Cmd: "set", Key: "platform_auth", Value: "on"})
	})
	for _, want := range []string{"applied platform_auth=on", "did not pass the check are closed", "restart claim daemons"} {
		if !strings.Contains(applied, want) {
			t.Errorf("the applied line lacks %q: %q", want, applied)
		}
	}
	applied = captureTlog(t, func() {
		handleControlRequest(state, controlRequest{Cmd: "set", Key: "platform_auth", Value: "default"})
	})
	if !strings.Contains(applied, "open ones keep going until they reconnect") {
		t.Errorf("the applied line for default: %q", applied)
	}
}

// A setting that is lost or not understood is named, since the check then runs
// as default and refuses nothing.
func TestPlatformAuthWarnsWhenTheSettingIsNotUsed(t *testing.T) {
	previous := globalPlatformAuth.Load()
	t.Cleanup(func() {
		globalPlatformAuth.Store(previous)
		connect.SetDefaultPlatformAuthPolicy(nil)
	})
	run := func() string {
		return captureTlog(t, func() { initPlatformAuthForCommand(DefaultApiUrl, DefaultConnectUrl) })
	}

	home := withTempHome(t)
	t.Setenv("URNETWORK_PLATFORM_AUTH", "enforce")
	out := run()
	for _, want := range []string{"URNETWORK_PLATFORM_AUTH", `"enforce"`, "default"} {
		if !strings.Contains(out, want) {
			t.Errorf("unknown env value: the warning lacks %q: %q", want, out)
		}
	}

	t.Setenv("URNETWORK_PLATFORM_AUTH", "")
	if out := run(); strings.Contains(out, "⚠️") {
		t.Errorf("a warning with nothing wrong: %q", out)
	}

	dir := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "provider_state.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	out = run()
	for _, want := range []string{"[platform-auth]", "provider_state.json", "platform_auth", "default"} {
		if !strings.Contains(out, want) {
			t.Errorf("unreadable state: the warning lacks %q: %q", want, out)
		}
	}
}
