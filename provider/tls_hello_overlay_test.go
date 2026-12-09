package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/urnetwork/connect"
)

// helloAfterStoredAndQueue stores tls_hello=stored (when not empty), writes the
// queue, and returns whether initTlsHelloForCommand selects the Chrome hello.
func helloAfterStoredAndQueue(t *testing.T, env, stored, queue string, prep func(dir string, state *controlState)) bool {
	t.Helper()
	home := withTempHome(t)
	t.Setenv("URNETWORK_TLS_HELLO", env)
	t.Cleanup(connect.ResetTlsClientHelloGate)
	dir := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	state := newControlState()
	if stored != "" {
		if err := state.set("tls_hello", stored); err != nil {
			t.Fatal(err)
		}
	}
	if prep != nil {
		prep(dir, state)
	}
	if err := state.persist(); err != nil {
		t.Fatal(err)
	}
	if queue != "" {
		if err := os.WriteFile(filepath.Join(dir, "pending_overrides.json"), []byte(queue), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	connect.SetTlsClientHelloChrome(false)
	initTlsHelloForCommand()
	return connect.TlsClientHelloChrome()
}

// G96: a queued value the merge refuses must not hide a valid stored override.
func TestTlsHelloReplayKeepsStoredValueOverARefusedQueuedValue(t *testing.T) {
	if chrome := helloAfterStoredAndQueue(t, "chrome", "off", `[{"op":"set","key":"tls_hello","value":"bogus"}]`, nil); chrome {
		t.Fatal("stored off, queued bogus, environment chrome: want Go's hello (the merge refuses bogus and keeps off)")
	}
}

// L52 and G97: a queued clear hands the decision back to the environment.
func TestTlsHelloReplayAppliesAQueuedClear(t *testing.T) {
	if chrome := helloAfterStoredAndQueue(t, "go", "on", `[{"op":"clear","key":"tls_hello"}]`, nil); chrome {
		t.Fatal("stored on, queued clear, environment go: want Go's hello")
	}
}

// L51 and G95: a claimed batch a later socket write superseded by key must not
// reach the hello decision.
func TestTlsHelloReplayHonoursKeySupersession(t *testing.T) {
	id := "00112233445566778899aabbccddeeff"
	prep := func(dir string, state *controlState) {
		claim := controlClaimPath(dir, 1, id)
		if err := os.WriteFile(claim, []byte(`[{"op":"set","key":"tls_hello","value":"on"}]`), 0o600); err != nil {
			t.Fatal(err)
		}
		state.supersededKeys = []supersededKeyOp{{Key: "tls_hello", Seq: 1}}
	}
	if chrome := helloAfterStoredAndQueue(t, "chrome", "off", "", prep); chrome {
		t.Fatal("stored off, claimed on superseded by a later socket write: want Go's hello")
	}
}

// A claimed batch without a receipt has not landed yet, so a one-shot command
// must replay its tls_hello value before choosing the client hello.
func TestTlsHelloReplayAppliesAnUncommittedClaim(t *testing.T) {
	prep := func(dir string, _ *controlState) {
		claim := controlClaimPath(dir, 1, "00112233445566778899aabbccddeeff")
		if err := os.WriteFile(claim, []byte(`[{"op":"set","key":"tls_hello","value":"off"}]`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if chrome := helloAfterStoredAndQueue(t, "chrome", "", "", prep); chrome {
		t.Fatal("an uncommitted claimed tls_hello=off must beat the Chrome environment default")
	}
}

// A queued set that is valid and not superseded still wins.
func TestTlsHelloReplayStillAppliesAValidQueuedSet(t *testing.T) {
	if chrome := helloAfterStoredAndQueue(t, "go", "off", `[{"op":"set","key":"tls_hello","value":"chrome"}]`, nil); !chrome {
		t.Fatal("stored off, queued chrome: want the Chrome hello")
	}
}
