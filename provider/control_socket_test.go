package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// TestSmartDialerSetRequiresRestart pins the classification the probe-loop gate
// made necessary. The probe loop that feeds the measurement is created once per
// identity when it starts, so a live enable would flip selection onto a stream
// nothing is feeding. The control surface the CLI reads must therefore report a
// restart is needed, and the set must not touch the running dialer.
//
// Each case starts the running dialer on the OPPOSITE of the value it sends, so
// "the running dialer did not move" is a real assertion. Starting each case
// from the value being set would pass even if the socket handler applied it
// live, which is exactly the regression this test exists to catch.
func TestSmartDialerSetRequiresRestart(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()
	previous := connect.SetSmartDialer(false)
	defer connect.SetSmartDialer(previous)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	for _, tc := range []struct {
		value string
		// running is what the dialer is set to before the change; it must
		// still be that afterwards.
		running bool
	}{
		{"on", false},
		{"off", true},
	} {
		connect.SetSmartDialer(tc.running)
		resp, err := dialControlSocket(controlRequest{Cmd: "set", Key: "smart_dialer", Value: tc.value})
		if err != nil {
			t.Fatalf("dial set smart_dialer=%s: %v", tc.value, err)
		}
		if !resp.OK {
			t.Fatalf("set smart_dialer=%s rejected: %s", tc.value, resp.Error)
		}
		if !resp.NeedsRestart {
			t.Errorf("set smart_dialer=%s did not report needs_restart: a live change cannot take effect without the probe loop its class lacks", tc.value)
		}
		if got, found := globalControlState.get("smart_dialer"); !found || got != tc.value {
			t.Errorf("set smart_dialer=%s did not persist: got %q found=%v", tc.value, got, found)
		}
		if got := connect.SmartDialerEnabled(); got != tc.running {
			t.Errorf("set smart_dialer=%s changed the running dialer from %v to %v; that effect belongs to the next start", tc.value, tc.running, got)
		}
	}

	// clear must leave a running dialer alone too, in the direction that can be
	// observed: start it on and require it still on afterwards.
	connect.SetSmartDialer(true)
	resp, err := dialControlSocket(controlRequest{Cmd: "clear", Key: "smart_dialer"})
	if err != nil {
		t.Fatalf("dial clear smart_dialer: %v", err)
	}
	if !resp.OK {
		t.Fatalf("clear smart_dialer rejected: %s", resp.Error)
	}
	if !resp.NeedsRestart {
		t.Error("clear smart_dialer did not report needs_restart")
	}
	if !connect.SmartDialerEnabled() {
		t.Error("clear smart_dialer changed the running dialer; that effect belongs to the next start")
	}
}

func TestControlSocket_SetGetClear_EndToEnd(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	resp, err := dialControlSocket(controlRequest{Cmd: "set", Key: "node_name", Value: "nyc-1"})
	if err != nil {
		t.Fatalf("dial set: %v", err)
	}
	if !resp.OK {
		t.Fatalf("set response: %+v", resp)
	}

	resp, err = dialControlSocket(controlRequest{Cmd: "get", Key: "node_name"})
	if err != nil {
		t.Fatalf("dial get: %v", err)
	}
	if !resp.OK || !resp.Found || resp.Value != "nyc-1" {
		t.Fatalf("get response: %+v", resp)
	}

	// The live provider read path sees it immediately — no restart, no poll.
	if got := resolveNodeName("startup-host"); got != "nyc-1" {
		t.Fatalf("resolveNodeName after socket set = %q, want %q", got, "nyc-1")
	}

	resp, err = dialControlSocket(controlRequest{Cmd: "clear", Key: "node_name"})
	if err != nil {
		t.Fatalf("dial clear: %v", err)
	}
	if !resp.OK {
		t.Fatalf("clear response: %+v", resp)
	}
	if got := resolveNodeName("startup-host"); got != "startup-host" {
		t.Fatalf("resolveNodeName after clear = %q, want startup default", got)
	}
}

func TestControlSocket_UnknownKeyRejected(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	resp, err := dialControlSocket(controlRequest{Cmd: "set", Key: "not-a-real-key", Value: "x"})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if resp.OK {
		t.Fatalf("expected rejection for unknown key, got %+v", resp)
	}
}

func TestControlSocket_UnknownCommandRejected(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	resp, err := dialControlSocket(controlRequest{Cmd: "delete-everything", Key: "node_name"})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if resp.OK {
		t.Fatalf("expected rejection for unknown command, got %+v", resp)
	}
}

// TestDialControlSocket_NoProviderRunning is the fallback signal PR 3
// (urnet-tools client) depends on: when nothing is listening, the caller
// must be able to tell "provider is down, fall back to the pending-queue
// file" apart from a real protocol error.
func TestDialControlSocket_NoProviderRunning(t *testing.T) {
	withTempHome(t)

	_, err := dialControlSocket(controlRequest{Cmd: "get", Key: "node_name"})
	if err != errNoProvider {
		t.Fatalf("got err=%v, want errNoProvider", err)
	}
}

// TestStartControlSocket_RemovesStaleSocketFile covers the crash-recovery
// path: a previous process left the socket file behind without cleaning up
// (e.g. SIGKILL). A fresh start must reclaim it instead of failing forever.
func TestStartControlSocket_RemovesStaleSocketFile(t *testing.T) {
	home := withTempHome(t)
	resetGlobalControlStateForTest()

	dir := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	stalePath := filepath.Join(dir, "provider.sock")
	if err := os.WriteFile(stalePath, nil, 0o600); err != nil {
		t.Fatalf("write stale socket file: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket should reclaim a stale socket file, got: %v", err)
	}
	defer cleanup()

	resp, err := dialControlSocket(controlRequest{Cmd: "get", Key: "node_name"})
	if err != nil {
		t.Fatalf("dial after reclaiming stale socket: %v", err)
	}
	if !resp.OK {
		t.Fatalf("get response: %+v", resp)
	}
}

// TestStartControlSocket_DoesNotStealWhenAlreadyListening ensures a second
// startControlSocket call against a socket a live listener already owns
// never steals it. It keeps retrying in the background instead of failing,
// because the live listener is usually the old provider of a restart that is
// still shutting down. The holder stays reachable, and the second provider's
// cleanup leaves the holder's socket file alone.
func TestStartControlSocket_DoesNotStealWhenAlreadyListening(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	second := newControlState()
	secondCleanup, err := startControlSocket(ctx, second)
	if err != nil {
		t.Fatalf("a live holder must not be a start error: %v", err)
	}
	secondCleanup()

	resp, err := dialControlSocket(controlRequest{Cmd: "set", Key: "node_name", Value: "holder"})
	if err != nil || !resp.OK {
		t.Fatalf("holder lost its socket: ok=%v err=%v", resp.OK, err)
	}
	if _, ok := second.get("node_name"); ok {
		t.Fatalf("the second provider served a request meant for the holder")
	}
}

func TestStartControlSocket_SocketFilePermissions(t *testing.T) {
	home := withTempHome(t)
	resetGlobalControlStateForTest()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	path := filepath.Join(home, ".urnetwork", "provider.sock")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket perms = %o, want 0600 (owner-only)", perm)
	}
}

// TestControlSocket_PersistFailureRollsBackInMemoryState covers the set/
// clear rollback path: if persisting to disk fails after the in-memory
// change was applied, memory and disk must not be left disagreeing about
// what's set.
func TestControlSocket_PersistFailureRollsBackInMemoryState(t *testing.T) {
	home := withTempHome(t)
	resetGlobalControlStateForTest()
	globalControlState.set("node_name", "old-value")

	// Make the state directory read-only so persist() (which needs to
	// create a temp file there) fails, without touching the socket itself.
	dir := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(dir, 0o500); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) }) // let t.TempDir() clean up

	resp := handleControlRequest(globalControlState, controlRequest{Cmd: "set", Key: "node_name", Value: "new-value"})
	if resp.OK {
		t.Fatalf("expected persist failure to surface as an error, got %+v", resp)
	}
	if v, _ := globalControlState.get("node_name"); v != "old-value" {
		t.Fatalf("in-memory state after failed persist = %q, want rollback to %q", v, "old-value")
	}
}

// TestControlSocket_ConcurrentSetsMemoryMatchesDisk hammers the same key with
// many concurrent `set`s through handleControlRequest and asserts the contract
// that motivated txMu: once every set has settled, the in-memory state and the
// persisted provider_state.json must agree (last-writer-wins with no lost
// update). This is exactly the write that raced before txMu serialized the
// get-old -> set -> persist -> rollback unit — a concurrent set could interleave
// between a persist's snapshot and a rollback, leaving memory and disk
// disagreeing. Run with -race.
//
// Every writer writes a DISTINCT value (w%d-%d, writer index and round), not
// the same literal for all of them — with every writer writing "w", memory
// and disk would trivially agree even if the ordering regression this test
// exists to catch had occurred (any interleaving still lands on "w"). This
// does NOT assert which value ends up final: concurrent completion order is
// unspecified, so the only two things pinned are (1) memory and the
// just-reloaded-from-disk value agree, and (2) whatever that value is, it
// really was one of the values a writer wrote (not corrupted by a lost
// update or a torn persist).
func TestControlSocket_ConcurrentSetsMemoryMatchesDisk(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()

	const writers = 12
	const rounds = 40
	written := make(map[string]bool, writers*rounds)
	var writtenMu sync.Mutex
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				value := fmt.Sprintf("w%d-%d", w, i)
				writtenMu.Lock()
				written[value] = true
				writtenMu.Unlock()
				handleControlRequest(globalControlState, controlRequest{
					Cmd: "set", Key: "node_name", Value: value,
				})
			}
		}(w)
	}
	wg.Wait()

	// In-memory final value.
	memVal, memFound := globalControlState.get("node_name")
	if !memFound {
		t.Fatalf("node_name should be set after concurrent sets")
	}

	// Reload exactly what the last persist wrote.
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	diskVal, diskFound := reloaded.get("node_name")
	if !diskFound {
		t.Fatalf("node_name should be persisted after concurrent sets")
	}
	if memVal != diskVal {
		t.Fatalf("memory = %q, disk = %q — concurrent set/persist lost an update", memVal, diskVal)
	}
	if !written[memVal] {
		t.Fatalf("final value %q was never written by any writer — corrupted by the concurrent set/persist path", memVal)
	}
}

func TestIsTruthyOn(t *testing.T) {
	on := []string{"on", "1", "true", "yes"}
	off := []string{"off", "0", "false", "no", "", "2", "bogus"}
	for _, v := range on {
		if !isTruthyOn(v) {
			t.Errorf("isTruthyOn(%q) = false, want true", v)
		}
	}
	for _, v := range off {
		if isTruthyOn(v) {
			t.Errorf("isTruthyOn(%q) = true, want false", v)
		}
	}
}

func TestHotRestartEnabled_GuessBooleanForms(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()

	cases := []struct {
		stored string
		want   bool
	}{
		{"off", false}, {"0", false}, {"false", false}, {"no", false},
		{"on", true}, {"1", true}, {"true", true}, {"yes", true},
		{"bogus", true}, // unknown value keeps default-on baseline
	}
	for _, tc := range cases {
		globalControlState.set("hot_restart", tc.stored)
		if got := hotRestartEnabled(); got != tc.want {
			t.Errorf("hot_restart=%q -> hotRestartEnabled()=%v, want %v", tc.stored, got, tc.want)
		}
	}
	globalControlState.clear("hot_restart")
	if got := hotRestartEnabled(); got != true {
		t.Errorf("cleared hot_restart (env unset) -> hotRestartEnabled()=%v, want true", got)
	}
}

// TestControlSocket_WaitForReleaseUnblocksWhenListenerGone pins the
// hotswap-takeover gate (main.go candidateAckOnce.Do): a promoted candidate
// must not reload+bind its control socket until the parent's listener at the
// same path is actually gone. While a listener is up, waitForControlSocketRelease
// must block; once it's closed (parent released the socket), it must return
// promptly.
func TestControlSocket_WaitForReleaseUnblocksWhenListenerGone(t *testing.T) {
	withTempHome(t)
	// controlSocketPath() is derived from the HOME redirected by withTempHome.
	path, err := controlSocketPath()
	if err != nil {
		t.Fatalf("controlSocketPath: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })

	// 1. Listening: the wait must NOT return within 300ms.
	done := make(chan struct{})
	go func() {
		waitForControlSocketRelease(5 * time.Second)
		close(done)
	}()
	select {
	case <-done:
		t.Fatalf("waitForControlSocketRelease returned while the listener was still live")
	case <-time.After(300 * time.Millisecond):
		// correct: blocks while parent is still listening
	}

	// 2. Close the listener (parent released the socket): wait must return.
	ln.Close()
	select {
	case <-done:
		// correct: unblocked promptly after the socket was released
	case <-time.After(2 * time.Second):
		t.Fatalf("waitForControlSocketRelease did not return after the listener closed")
	}
}

// captureTlog runs fn with os.Stdout redirected and returns what tlog wrote.
// tlog goes through fmt.Printf to os.Stdout, so this is the same approach the
// rest of the package's log assertions use.
func captureTlog(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	fn()
	w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)
	return string(out)
}

// TestControlSocketLogsSetAndClear covers the operator-visible half of the
// control socket: a setting that reaches the running provider must say so in
// the provider's own log. Without it, `urnet-tools set` succeeding is visible
// only in the CLI, and there is no way to confirm from the node's logs that
// the daemon actually registered the change.
func TestControlSocketLogsSetAndClear(t *testing.T) {
	withTempHome(t)
	s := newControlState()

	out := captureTlog(t, func() {
		if resp := handleControlRequest(s, controlRequest{Cmd: "set", Key: "node_name", Value: "nyc-1"}); !resp.OK {
			t.Fatalf("set failed: %s", resp.Error)
		}
	})
	if !strings.Contains(out, "[control] set node_name=nyc-1") {
		t.Errorf("first set must be logged, got: %q", out)
	}
	if !strings.Contains(out, "was unset") {
		t.Errorf("a key with no previous value must log 'was unset', got: %q", out)
	}

	// Overwriting must report the value it replaced, so a log reader can see
	// what the node was running before.
	out = captureTlog(t, func() {
		if resp := handleControlRequest(s, controlRequest{Cmd: "set", Key: "node_name", Value: "nyc-2"}); !resp.OK {
			t.Fatalf("second set failed: %s", resp.Error)
		}
	})
	if !strings.Contains(out, "set node_name=nyc-2") || !strings.Contains(out, "was nyc-1") {
		t.Errorf("overwrite must log the previous value, got: %q", out)
	}

	out = captureTlog(t, func() {
		if resp := handleControlRequest(s, controlRequest{Cmd: "clear", Key: "node_name"}); !resp.OK {
			t.Fatalf("clear failed: %s", resp.Error)
		}
	})
	if !strings.Contains(out, "cleared node_name") || !strings.Contains(out, "was nyc-2") {
		t.Errorf("clear must be logged with the previous value, got: %q", out)
	}
}

// TestControlSocketLogsRejectedSet pins that a refused change is logged too:
// a silent rejection is exactly the case where an operator most needs the
// node's log to explain why their setting did not take.
func TestControlSocketLogsRejectedSet(t *testing.T) {
	withTempHome(t)
	s := newControlState()

	out := captureTlog(t, func() {
		if resp := handleControlRequest(s, controlRequest{Cmd: "set", Key: "not_a_real_key", Value: "x"}); resp.OK {
			t.Fatal("an unknown control key must not be accepted")
		}
	})
	if !strings.Contains(out, "not_a_real_key") || !strings.Contains(out, "rejected") {
		t.Errorf("a rejected set must be logged, got: %q", out)
	}
}

// TestControlSocketGetIsNotLogged keeps reads quiet. `urnet-tools status` polls
// get on every invocation, so logging it would bury the writes that matter.
func TestControlSocketGetIsNotLogged(t *testing.T) {
	withTempHome(t)
	s := newControlState()
	if err := s.set("node_name", "nyc-1"); err != nil {
		t.Fatal(err)
	}

	out := captureTlog(t, func() {
		if resp := handleControlRequest(s, controlRequest{Cmd: "get", Key: "node_name"}); !resp.OK {
			t.Fatalf("get failed: %s", resp.Error)
		}
	})
	if strings.TrimSpace(out) != "" {
		t.Errorf("get must not log, got: %q", out)
	}
}

// TestDashboardLabelLoggedOnceAndOnChange covers the other half of the
// operator's confirmation path. `urnet-tools rename` and `urnet-tools show-ip`
// take effect at the next renewal rather than immediately, so the node's log is
// the only place their effect can be observed. providerDescription runs per
// proxy per renewal, so the line must appear on first resolve and on change,
// and stay quiet otherwise.
func TestDashboardLabelLoggedOnceAndOnChange(t *testing.T) {
	lastDashboardLabelMu.Lock()
	lastDashboardLabel = ""
	lastDashboardLabelMu.Unlock()

	first := captureTlog(t, func() { logDashboardLabel("nyc-1 [v1]") })
	if !strings.Contains(first, "dashboard label: nyc-1 [v1]") {
		t.Errorf("first resolve must log the label, got: %q", first)
	}

	repeat := captureTlog(t, func() {
		logDashboardLabel("nyc-1 [v1]")
		logDashboardLabel("nyc-1 [v1]")
	})
	if strings.TrimSpace(repeat) != "" {
		t.Errorf("an unchanged label must stay quiet, got: %q", repeat)
	}

	changed := captureTlog(t, func() { logDashboardLabel("nyc-2 [v1]") })
	if !strings.Contains(changed, "nyc-1 [v1] -> nyc-2 [v1]") {
		t.Errorf("a changed label must log the transition, got: %q", changed)
	}
}

func TestValidateControlValue(t *testing.T) {
	tests := []struct {
		key, value string
		wantErr    bool
	}{
		// valid values
		{"node_name", "nyc-1", false},
		{"profile", "turbo-v4", false},
		{"profile", "auto", false},
		{"profile", "eco", false},
		{"profile", "lowmem", false},
		{"profile", "turbo-v8", false},
		{"profile", "v4", false},
		{"profile", "v8", false},
		{"ramlogs", "on", false},
		{"ramlogs", "off", false},
		{"fast_auth", "on", false},
		{"fast_auth", "off", false},
		{"proxy_self_heal", "on", false},
		{"proxy_self_heal", "off", false},
		{"hot_restart", "on", false},
		{"hot_restart", "off", false},
		{"hot_restart", "true", false},
		{"hot_restart", "false", false},
		{"hot_restart", "yes", false},
		{"hot_restart", "no", false},
		{"hot_restart", "1", false},
		{"hot_restart", "0", false},
		{"proxy_url_refresh", "10s", false},
		{"proxy_dead_cleanup_interval", "1m", false},
		{"proxy_dead_cleanup_interval", "5m", false},
		{"proxy_dead_cleanup_scope", "none", false},
		{"proxy_dead_cleanup_scope", "url", false},
		{"proxy_dead_cleanup_scope", "all", false},
		{"proxy_url_max", "0", false},
		{"proxy_url_max", "50", false},
		{"gomemlimit", "2048mib", false},
		{"gomemlimit", "2gib", false},
		{"gogc", "50", false},
		{"gogc", "off", false},

		// invalid values
		{"node_name", "", true},
		{"node_name", "has\x00null", true},
		{"profile", "turbo", true},
		{"profile", "turbo-v6", true},
		{"ramlogs", "maybe", true},
		{"fast_auth", "1", true},
		{"proxy_self_heal", "true", true},
		{"hot_restart", "y", true},
		{"proxy_url_refresh", "invalid", true},
		{"proxy_dead_cleanup_interval", "30s", true},
		{"proxy_dead_cleanup_scope", "all-proxies", true},
		{"proxy_url_max", "-1", true},
		{"proxy_url_max", "abc", true},
		{"gogc", "-1", true},
		// case-insensitive: uppercase/TitleCase should work
		{"fast_auth", "ON", false},
		{"fast_auth", "Off", false},
		{"proxy_self_heal", "ON", false},
		{"proxy_self_heal", "Off", false},
		// proxy_self_heal/ramlogs only accept on/off, NOT true/false/yes/no
		{"proxy_self_heal", "TRUE", true},
		{"ramlogs", "YES", true},
		{"ramlogs", "On", false},
		{"hot_restart", "TRUE", false},
		{"hot_restart", "No", false},
		{"profile", "AUTO", false},
		{"profile", "Turbo-V4", false},
		{"profile", "ECO", false},
		{"gogc", "OFF", false},
		{"gogc", "Off", false},
		// unknown keys pass validation (unknown-key check is in controlKeys)
		{"unknown_key", "anything", false},
	}

	for _, tt := range tests {
		err := validateControlValue(tt.key, tt.value)
		if (err != nil) != tt.wantErr {
			t.Errorf("validateControlValue(%q, %q): err=%v, wantErr=%v", tt.key, tt.value, err, tt.wantErr)
		}
	}
}

func TestNeedsRestart_AutoComputed(t *testing.T) {
	// Keys that can be applied live — no restart needed
	liveKeys := []string{
		"gomemlimit", "gogc",
		"fast_auth", "proxy_self_heal",
		"proxy_url_refresh", "proxy_url_max",
		"proxy_dead_cleanup_scope", "proxy_dead_cleanup_interval",
		"node_name", "hot_restart", "h3", "h3_datagram", "h3_datagram_send", "ip_version", "h1_plus", "tls_hello",
	}
	for _, k := range liveKeys {
		if needsRestart(k) {
			t.Errorf("needsRestart(%q) = true, expected false (has live side effect)", k)
		}
	}

	// Keys that genuinely require restart
	restartKeys := []string{"profile", "ramlogs"}
	for _, k := range restartKeys {
		if !needsRestart(k) {
			t.Errorf("needsRestart(%q) = false, expected true (no live side effect)", k)
		}
	}
}

func TestServerSideValidation_RejectsInvalidViaSocket(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	// Valid set should work and return needs_restart
	resp, err := dialControlSocket(controlRequest{Cmd: "set", Key: "node_name", Value: "nyc-1"})
	if err != nil {
		t.Fatalf("dial set: %v", err)
	}
	if !resp.OK {
		t.Fatalf("valid set should succeed: %v", resp.Error)
	}
	if resp.NeedsRestart {
		t.Errorf("node_name should NOT need restart (live key)")
	}

	// Invalid profile value should be rejected
	resp, err = dialControlSocket(controlRequest{Cmd: "set", Key: "profile", Value: "turbo"})
	if err != nil {
		t.Fatalf("dial set: %v", err)
	}
	if resp.OK {
		t.Errorf("invalid profile value 'turbo' should be rejected, got OK=true")
	}
	if !strings.Contains(resp.Error, "must be auto") {
		t.Errorf("error should mention valid options, got: %s", resp.Error)
	}

	// gomemlimit valid set should NOT need restart
	resp, err = dialControlSocket(controlRequest{Cmd: "set", Key: "gomemlimit", Value: "2048mib"})
	if err != nil {
		t.Fatalf("dial set: %v", err)
	}
	if !resp.OK {
		t.Fatalf("valid gomemlimit set should succeed: %v", resp.Error)
	}
	if resp.NeedsRestart {
		t.Errorf("gomemlimit should NOT need restart (applies live)")
	}

	// profile set should need restart
	resp, err = dialControlSocket(controlRequest{Cmd: "set", Key: "profile", Value: "eco"})
	if err != nil {
		t.Fatalf("dial set: %v", err)
	}
	if !resp.OK {
		t.Fatalf("valid profile set should succeed: %v", resp.Error)
	}
	if !resp.NeedsRestart {
		t.Errorf("profile should need restart")
	}
}

func TestClearLiveKey_ReappliesDefault(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	// Set gomemlimit, then clear it — should NOT need restart
	resp, err := dialControlSocket(controlRequest{Cmd: "set", Key: "gomemlimit", Value: "256mib"})
	if err != nil {
		t.Fatalf("dial set: %v", err)
	}
	if !resp.OK {
		t.Fatalf("set gomemlimit failed: %v", resp.Error)
	}

	resp, err = dialControlSocket(controlRequest{Cmd: "clear", Key: "gomemlimit"})
	if err != nil {
		t.Fatalf("dial clear: %v", err)
	}
	if !resp.OK {
		t.Fatalf("clear gomemlimit failed: %v", resp.Error)
	}
	if resp.NeedsRestart {
		t.Errorf("clear gomemlimit should NOT need restart (default applied live)")
	}

	// Set gogc, then clear it — should NOT need restart
	resp, err = dialControlSocket(controlRequest{Cmd: "set", Key: "gogc", Value: "50"})
	if err != nil {
		t.Fatalf("dial set: %v", err)
	}
	if !resp.OK {
		t.Fatalf("set gogc failed: %v", resp.Error)
	}

	resp, err = dialControlSocket(controlRequest{Cmd: "clear", Key: "gogc"})
	if err != nil {
		t.Fatalf("dial clear: %v", err)
	}
	if !resp.OK {
		t.Fatalf("clear gogc failed: %v", resp.Error)
	}
	if resp.NeedsRestart {
		t.Errorf("clear gogc should NOT need restart (default applied live)")
	}

	// Clear node_name — SHOULD need restart
	resp, err = dialControlSocket(controlRequest{Cmd: "set", Key: "node_name", Value: "test"})
	if err != nil {
		t.Fatalf("dial set: %v", err)
	}

	resp, err = dialControlSocket(controlRequest{Cmd: "clear", Key: "node_name"})
	if err != nil {
		t.Fatalf("dial clear: %v", err)
	}
	if !resp.OK {
		t.Fatalf("clear node_name failed: %v", resp.Error)
	}
	if resp.NeedsRestart {
		t.Errorf("clear node_name should NOT need restart (live key)")
	}
}

func TestGogcOff_AppliesLive(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	// gogc=OFF (uppercase) should succeed and NOT need restart
	resp, err := dialControlSocket(controlRequest{Cmd: "set", Key: "gogc", Value: "OFF"})
	if err != nil {
		t.Fatalf("dial set: %v", err)
	}
	if !resp.OK {
		t.Fatalf("gogc=OFF should succeed: %v", resp.Error)
	}
	if resp.NeedsRestart {
		t.Errorf("gogc should NOT need restart (applies live)")
	}

	// gogc=Off (mixed case) should also work
	resp, err = dialControlSocket(controlRequest{Cmd: "set", Key: "gogc", Value: "Off"})
	if err != nil {
		t.Fatalf("dial set: %v", err)
	}
	if !resp.OK {
		t.Fatalf("gogc=Off should succeed: %v", resp.Error)
	}
}

// TestEveryControlKeyClassified verifies that every key in controlKeys
// is either in liveEffectKeys (no restart needed) or explicitly classified
// as restart-only. This catches accidental omissions when new keys are added.
// TestProfileAliasCanonicalization verifies that v4/v8 are accepted at the
// socket level but stored as turbo-v4/turbo-v8 in provider_state.json.
func TestProfileAliasCanonicalization(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	aliases := map[string]string{
		"v4": "turbo-v4",
		"v8": "turbo-v8",
	}
	for alias, canonical := range aliases {
		resp, err := dialControlSocket(controlRequest{Cmd: "set", Key: "profile", Value: alias})
		if err != nil {
			t.Fatalf("set profile=%s: %v", alias, err)
		}
		if !resp.OK {
			t.Fatalf("profile=%s should be accepted: %s", alias, resp.Error)
		}
		// Verify persisted value is canonical
		val, found := globalControlState.get("profile")
		if !found || val != canonical {
			t.Errorf("profile=%s should persist as %q, got %q (found=%v)", alias, canonical, val, found)
		}
	}
}

func TestEveryControlKeyClassified(t *testing.T) {
	restartOnly := map[string]bool{
		"profile":      true, // initGlog/SHMLogger one-shot at startup
		"ramlogs":      true, // stdout/stderr redirect irreversible
		"smart_dialer": true, // probe loop is created per identity at start; a live enable would never probe
	}

	for key := range controlKeys {
		isLive := liveEffectKeys[key]
		isRestart := restartOnly[key]
		if !isLive && !isRestart {
			t.Errorf("control key %q is neither in liveEffectKeys nor restartOnly — classify it", key)
		}
		if isLive && isRestart {
			t.Errorf("control key %q is in both liveEffectKeys and restartOnly — pick one", key)
		}
	}
}

func TestStatusCommand(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	// Set values via socket
	resp, err := dialControlSocket(controlRequest{Cmd: "set", Key: "node_name", Value: "nyc-1"})
	if err != nil {
		t.Fatalf("dial set: %v", err)
	}
	if !resp.OK {
		t.Fatalf("set response: %+v", resp)
	}

	resp, err = dialControlSocket(controlRequest{Cmd: "set", Key: "fast_auth", Value: "on"})
	if err != nil {
		t.Fatalf("dial set: %v", err)
	}
	if !resp.OK {
		t.Fatalf("set response: %+v", resp)
	}

	// Request status
	statusResp, err := dialControlSocket(controlRequest{Cmd: "status"})
	if err != nil {
		t.Fatalf("dial status: %v", err)
	}
	if !statusResp.OK {
		t.Fatalf("status response: %+v", statusResp)
	}
	if statusResp.Settings == nil {
		t.Fatalf("expected settings map in status response, got nil")
	}

	nodeInfo, ok := statusResp.Settings["node_name"]
	if !ok {
		t.Fatalf("expected node_name in settings map")
	}
	if nodeInfo.Value != "nyc-1" {
		t.Errorf("node_name value = %q, want nyc-1", nodeInfo.Value)
	}
	if nodeInfo.Source != string(SourceSocket) {
		t.Errorf("node_name source = %q, want %q", nodeInfo.Source, SourceSocket)
	}
	if nodeInfo.SetAt == nil || nodeInfo.SetAt.IsZero() {
		t.Errorf("node_name set_at should be set")
	}

	authInfo, ok := statusResp.Settings["fast_auth"]
	if !ok {
		t.Fatalf("expected fast_auth in settings map")
	}
	if authInfo.Value != "on" {
		t.Errorf("fast_auth value = %q, want on", authInfo.Value)
	}
	if authInfo.Source != string(SourceSocket) {
		t.Errorf("fast_auth source = %q, want %q", authInfo.Source, SourceSocket)
	}
	if authInfo.SetAt == nil || authInfo.SetAt.IsZero() {
		t.Errorf("fast_auth set_at should be set")
	}
}

func TestStatusCommand_EmptyState(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	statusResp, err := dialControlSocket(controlRequest{Cmd: "status"})
	if err != nil {
		t.Fatalf("dial status: %v", err)
	}
	if !statusResp.OK {
		t.Fatalf("status response on empty state: %+v", statusResp)
	}
	if statusResp.Error != "" {
		t.Errorf("expected no error on empty state status, got %q", statusResp.Error)
	}
	if len(statusResp.Settings) != len(controlKeys) {
		t.Errorf("expected %d settings on empty state (all controlKeys with defaults), got %d", len(controlKeys), len(statusResp.Settings))
	}
	// All settings should have SourceDefault on empty state.
	for k, info := range statusResp.Settings {
		if info.Source != string(SourceDefault) && info.Source != string(SourceEnv) {
			t.Errorf("empty state key %q: expected source default/env, got %q", k, info.Source)
		}
	}
}

// TestControlSocket_VersionCommand_ReturnsBuildVersion verifies that the
// "version" command returns main.Version (set via -ldflags at build time).
// When the binary is built normally Version is whatever was injected;
// here we set it explicitly to prove the command reads it.
func TestControlSocket_VersionCommand_ReturnsBuildVersion(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()

	origVersion := Version
	Version = "1.2.3-test"
	t.Cleanup(func() { Version = origVersion })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	resp, err := dialControlSocket(controlRequest{Cmd: "version"})
	if err != nil {
		t.Fatalf("dial version: %v", err)
	}
	if !resp.OK {
		t.Fatalf("version response not OK: %+v", resp)
	}
	if resp.BuildVersion != "1.2.3-test" {
		t.Errorf("BuildVersion = %q, want %q", resp.BuildVersion, "1.2.3-test")
	}
}

// TestControlSocket_VersionCommand_ReturnsDevWhenEmpty verifies the fallback:
// when Version is "" (binary built without -ldflags, e.g. local `go build`),
// the version command must answer "dev" rather than an empty string that
// callers would have to guess the meaning of.
func TestControlSocket_VersionCommand_ReturnsDevWhenEmpty(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()

	origVersion := Version
	Version = ""
	t.Cleanup(func() { Version = origVersion })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	resp, err := dialControlSocket(controlRequest{Cmd: "version"})
	if err != nil {
		t.Fatalf("dial version: %v", err)
	}
	if !resp.OK {
		t.Fatalf("version response not OK: %+v", resp)
	}
	if resp.BuildVersion != "dev" {
		t.Errorf("BuildVersion = %q, want %q", resp.BuildVersion, "dev")
	}
}
