package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// launchReasonTestNow is a fixed instant so the stored RFC3339 stamp can be
// asserted exactly: no wall clock, no sleeps.
var launchReasonTestNow = time.Date(2026, 12, 6, 18, 30, 0, 0, time.UTC)

func launchReasonTestState(keys ...string) *ProxyState {
	state := &ProxyState{Proxies: map[string]ProxyEntry{}}
	for i, key := range keys {
		state.Proxies[key] = ProxyEntry{ID: i + 1, Health: "up"}
	}
	return state
}

// A launch that succeeds must clear the stored reason: "why is it not running"
// has no answer once it is running. The timestamp still moves.
func TestProxyLaunchReasons_SuccessClearsTheStoredFailure(t *testing.T) {
	resetProxyLaunchReasons()
	t.Cleanup(resetProxyLaunchReasons)
	state := launchReasonTestState("1.2.3.4:1080")

	recordProxyLaunchFailure("1.2.3.4:1080", "launch error: proxy unreachable", launchReasonTestNow)
	applyProxyLaunchReasons(state)
	if got := state.Proxies["1.2.3.4:1080"].LastLaunchError; got != "launch error: proxy unreachable" {
		t.Fatalf("LastLaunchError = %q, want the recorded failure", got)
	}
	if got := state.Proxies["1.2.3.4:1080"].LastLaunchAt; got != launchReasonTestNow.Format(time.RFC3339) {
		t.Fatalf("LastLaunchAt = %q, want %q", got, launchReasonTestNow.Format(time.RFC3339))
	}

	later := launchReasonTestNow.Add(90 * time.Second)
	recordProxyLaunchSuccess("1.2.3.4:1080", later)
	applyProxyLaunchReasons(state)
	if got := state.Proxies["1.2.3.4:1080"].LastLaunchError; got != "" {
		t.Fatalf("LastLaunchError = %q after a successful launch, want empty", got)
	}
	if got := state.Proxies["1.2.3.4:1080"].LastLaunchAt; got != later.Format(time.RFC3339) {
		t.Fatalf("LastLaunchAt = %q, want %q", got, later.Format(time.RFC3339))
	}
	// The fields the entry already carried are untouched.
	if got := state.Proxies["1.2.3.4:1080"].Health; got != "up" {
		t.Fatalf("Health = %q, want the entry's existing health", got)
	}
}

// The stored reason must never carry a credential, whatever the dial error says.
func TestProxyLaunchFailureReason_DoesNotLeakCredentials(t *testing.T) {
	resetProxyLaunchReasons()
	t.Cleanup(resetProxyLaunchReasons)
	const password = "s3cr3t-pw-9182"
	const user = "alice"
	key := "10.0.0.9:1080\x1f" + user
	state := launchReasonTestState(key)

	dialErr := fmt.Errorf("proxy dial failed: socks5://%s:%s@10.0.0.9:1080: connect: connection refused", user, password)
	reason := proxyLaunchFailureReason(dialErr)
	recordProxyLaunchFailure(key, reason, launchReasonTestNow)
	applyProxyLaunchReasons(state)

	got := state.Proxies[key].LastLaunchError
	if got == "" {
		t.Fatal("LastLaunchError is empty after a failed dial")
	}
	if strings.Contains(got, password) || strings.Contains(got, user) {
		t.Fatalf("LastLaunchError leaks a credential: %q", got)
	}
	if !strings.HasPrefix(got, "launch error: ") {
		t.Fatalf("LastLaunchError = %q, want the launch error sentence", got)
	}
}

// A quality rejection is not a dial error and gets its own sentence, so an
// operator can tell a filtered proxy from a broken one. A cancellation is not a
// failure at all and is recognised from the context as well as the error.
func TestProxyLaunchFailureReason_QualityGateAndCancel(t *testing.T) {
	if got := proxyLaunchFailureReason(fmt.Errorf("%w: 1.2.3.4:1080 (score 0.20)", errProxyURLBelowBar)); got != "rejected by the stage-1 quality gate" {
		t.Fatalf("quality rejection = %q", got)
	}
	if !launchCancelled(context.Background(), context.Canceled) {
		t.Fatal("context.Canceled was not read as a cancellation")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if !launchCancelled(cancelled, fmt.Errorf("read: broken pipe")) {
		t.Fatal("a cancelled context was not read as a cancellation")
	}
	if launchCancelled(context.Background(), fmt.Errorf("read: connection reset")) {
		t.Fatal("an ordinary failure was read as a cancellation")
	}
}

// A cancellation is the consequence of a hold, so it must not replace the
// sentence that says which cap held the proxy out.
func TestRecordProxyLaunchCancelled_KeepsTheHoldReason(t *testing.T) {
	resetProxyLaunchReasons()
	t.Cleanup(resetProxyLaunchReasons)
	initProxyIDCounter(0)
	state := &ProxyState{Proxies: map[string]ProxyEntry{}}

	recordProxyLaunchHold(state, "5.6.7.8:1080", trimCapSentence("shed", 40, trimCapOperator), launchReasonTestNow)
	recordProxyLaunchCancelled("5.6.7.8:1080", launchReasonTestNow.Add(time.Minute))
	applyProxyLaunchReasons(state)

	if got := state.Proxies["5.6.7.8:1080"].LastLaunchError; got != "shed by trim cap 40" {
		t.Fatalf("LastLaunchError = %q, want the hold reason kept", got)
	}

	// Without a hold, the cancellation is the reason.
	recordProxyLaunchCancelled("6.7.8.9:1080", launchReasonTestNow)
	state.Proxies["6.7.8.9:1080"] = ProxyEntry{ID: 99}
	applyProxyLaunchReasons(state)
	if got := state.Proxies["6.7.8.9:1080"].LastLaunchError; got != "launch cancelled (reload, trim or drain)" {
		t.Fatalf("LastLaunchError = %q, want the cancellation", got)
	}
}

// A proxy a cap has held since startup has no state entry yet; recording the
// hold must create one with a real proxy ID (0 is the direct slot), or the
// reason would never reach the operator.
func TestRecordProxyLaunchHold_CreatesTheStateEntry(t *testing.T) {
	resetProxyLaunchReasons()
	t.Cleanup(resetProxyLaunchReasons)
	initProxyIDCounter(0)
	state := &ProxyState{Proxies: map[string]ProxyEntry{}}

	recordProxyLaunchHold(state, "5.6.7.8:1080", trimCapSentence("held", 33, trimCapOperator), launchReasonTestNow)
	applyProxyLaunchReasons(state)

	entry, ok := state.Proxies["5.6.7.8:1080"]
	if !ok {
		t.Fatal("no state entry was created for the held proxy")
	}
	if entry.ID <= 0 {
		t.Fatalf("entry ID = %d, want a real proxy ID (0 is the direct slot)", entry.ID)
	}
	if got := entry.LastLaunchError; got != "held by trim cap 33" {
		t.Fatalf("LastLaunchError = %q, want %q", got, "held by trim cap 33")
	}
	// The stamp moves even though nothing launched: it records when the hold
	// was observed, so an operator can tell a fresh hold from a stale one.
	if got := entry.LastLaunchAt; got == "" {
		t.Fatal("LastLaunchAt is empty, want the time the hold was recorded")
	}
	// A held proxy must not read as dead: `proxy refresh` classifies an entry
	// with no live health as starting, which keeps remove-dead off it.
	if got := classifyHealth(entry); got != "starting" {
		t.Fatalf("classifyHealth(held entry) = %q, want starting", got)
	}
}

func TestTrimCapSentence_NamesTheCapSource(t *testing.T) {
	cases := []struct {
		verb, source string
		cap          int
		want         string
	}{
		{"held", trimCapOperator, 33, "held by trim cap 33"},
		{"held", trimCapOOM, 1200, "held by the automatic OOM cap 1200"},
		{"shed", trimCapThrash, 800, "shed by the automatic thrash cap 800"},
		{"shed", trimCapOperator, 40, "shed by trim cap 40"},
	}
	for _, c := range cases {
		if got := trimCapSentence(c.verb, c.cap, c.source); got != c.want {
			t.Errorf("trimCapSentence(%q, %d, %q) = %q, want %q", c.verb, c.cap, c.source, got, c.want)
		}
	}
}

// A record for an identity the state no longer lists has nowhere to show, so it
// is dropped instead of growing the map for the life of the process.
func TestApplyProxyLaunchReasons_DropsRecordsForUnknownIdentities(t *testing.T) {
	resetProxyLaunchReasons()
	t.Cleanup(resetProxyLaunchReasons)
	state := launchReasonTestState("1.2.3.4:1080")

	recordProxyLaunchFailure("9.9.9.9:1080", "launch error: gone", launchReasonTestNow)
	recordProxyLaunchFailure("1.2.3.4:1080", "launch error: proxy unreachable", launchReasonTestNow)
	applyProxyLaunchReasons(state)

	if _, ok := state.Proxies["9.9.9.9:1080"]; ok {
		t.Fatal("apply created an entry for an identity the state does not list")
	}
	proxyLaunchRecords.Lock()
	_, kept := proxyLaunchRecords.records["9.9.9.9:1080"]
	proxyLaunchRecords.Unlock()
	if kept {
		t.Fatal("the record for an unknown identity was kept")
	}
}

func TestSanitizeLaunchReason_OneLineAndBounded(t *testing.T) {
	got := sanitizeLaunchReason("launch error: dial\nfailed:\ttimeout")
	if got != "launch error: dial failed: timeout" {
		t.Fatalf("sanitized reason = %q", got)
	}
	long := strings.Repeat("x", proxyLaunchReasonMaxLen*2)
	got = sanitizeLaunchReason(long)
	if len(got) > proxyLaunchReasonMaxLen+len("…") {
		t.Fatalf("sanitized reason is %d bytes, want the bound applied", len(got))
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("truncated reason does not say it was cut: %q", got[:8])
	}
}

// The two new fields must survive a state file round trip, and a file written
// before they existed (no fields, version 1) must still load.
func TestProxyState_LaunchFieldsRoundTripAndLegacyLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "proxy.state")

	state := &ProxyState{
		Source:  "/etc/proxies.txt",
		Proxies: map[string]ProxyEntry{"1.2.3.4:1080": {ID: 7, Health: "dead", LastLaunchError: "held by trim cap 33", LastLaunchAt: launchReasonTestNow.Format(time.RFC3339)}},
	}
	if err := writeProxyStateTo(path, state); err != nil {
		t.Fatalf("writeProxyStateTo: %v", err)
	}
	loaded, err := readProxyStateFrom(path)
	if err != nil {
		t.Fatalf("readProxyStateFrom: %v", err)
	}
	entry := loaded.Proxies["1.2.3.4:1080"]
	if entry.LastLaunchError != "held by trim cap 33" || entry.LastLaunchAt != launchReasonTestNow.Format(time.RFC3339) {
		t.Fatalf("launch fields did not survive the round trip: %+v", entry)
	}

	// A state file from before the fields existed.
	legacy, err := json.Marshal(map[string]any{
		"version": 1,
		"source":  "/etc/proxies.txt",
		"proxies": map[string]any{"1.2.3.4:1080": map[string]any{"id": 7, "health": "up"}},
	})
	if err != nil {
		t.Fatalf("marshal legacy state: %v", err)
	}
	if err := os.WriteFile(path, legacy, 0600); err != nil {
		t.Fatalf("write legacy state: %v", err)
	}
	loaded, err = readProxyStateFrom(path)
	if err != nil {
		t.Fatalf("readProxyStateFrom(legacy): %v", err)
	}
	if got := loaded.Proxies["1.2.3.4:1080"]; got.ID != 7 || got.Health != "up" || got.LastLaunchError != "" || got.LastLaunchAt != "" {
		t.Fatalf("legacy entry loaded as %+v", got)
	}
}
