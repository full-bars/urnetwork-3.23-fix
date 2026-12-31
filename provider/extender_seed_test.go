package main

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
)

func TestParseExtenderSeedMirrors(t *testing.T) {
	mirrors, err := parseExtenderSeedMirrors(" https://a.example/v1/seed.bin , https://b.example/s@192.0.2.1,https://c.example/s@[2001:db8::1]:8443 ")
	if err != nil {
		t.Fatal(err)
	}
	want := []connect.ExtenderSeedMirror{
		{Url: "https://a.example/v1/seed.bin"},
		{Url: "https://b.example/s", Address: "192.0.2.1"},
		{Url: "https://c.example/s", Address: "[2001:db8::1]:8443"},
	}
	if len(mirrors) != len(want) {
		t.Fatalf("mirrors = %d, want %d", len(mirrors), len(want))
	}
	for i := range want {
		if *mirrors[i] != want[i] {
			t.Errorf("mirror %d = %+v, want %+v", i, *mirrors[i], want[i])
		}
	}
	for _, empty := range []string{"", "off"} {
		if mirrors, err := parseExtenderSeedMirrors(empty); err != nil || len(mirrors) != 0 {
			t.Errorf("%q: mirrors=%v err=%v", empty, mirrors, err)
		}
	}
	for _, bad := range []string{
		"http://a.example/s",
		"https://user:pw@a.example/s",
		"https://a.example/s@host.example",
		"https://a.example/s@192.0.2.1:0",
		"a.example",
		strings.Repeat("https://a.example/s,", connect.ExtenderSeedMaxMirrorCount+1),
	} {
		if _, err := parseExtenderSeedMirrors(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// The bundled anchor is the platform operator's own and no other space's.
func TestBundledExtenderRootKeys(t *testing.T) {
	for _, host := range []string{"bringyour.com", "ur.network", "UR.Network."} {
		if keys := bundledExtenderRootKeys([]string{host}); keys.Len() != 1 {
			t.Errorf("%s: %d keys, want 1", host, keys.Len())
		}
	}
	if keys := bundledExtenderRootKeys([]string{"example.com"}); keys.Len() != 0 {
		t.Errorf("another space has %d bundled keys", keys.Len())
	}
}

type testSeedSpace struct {
	recovery  *extenderSeedRecovery
	directory *connect.ExtenderDirectory
	mirrors   string
	probes    atomic.Int32
	probeErr  error
	fetches   atomic.Int32
	woken     atomic.Int32
	mirrorUrl string
}

const testSeedNetworkHost = "seed.example"

// A directory with nothing in it, a control route that does not answer, and a
// loopback tls mirror serving a bundle signed by the space's root key.
func newTestSeedSpace(t *testing.T, serveBundle bool) *testSeedSpace {
	t.Helper()
	withTempHome(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	rootKey := ed25519.NewKeyFromSeed([]byte(strings.Repeat("r", ed25519.SeedSize)))
	rootPublicKey := rootKey.Public().(ed25519.PublicKey)
	extenderKey := ed25519.NewKeyFromSeed([]byte(strings.Repeat("e", ed25519.SeedSize))).Public().(ed25519.PublicKey)
	now := time.Now()
	record, err := connect.SignExtenderRecord(rootKey, &protocol.ExtenderRecordBody{
		PublicKey:    extenderKey,
		Addresses:    []*protocol.ExtenderAddress{{Ip: "192.0.2.10", IpVersion: 4, Carriers: []string{connect.ExtenderCarrierTcp}}},
		TcpPort:      443,
		IssueTimeMs:  uint64(now.Add(-time.Hour).UnixMilli()),
		ExpireTimeMs: uint64(now.Add(48 * time.Hour).UnixMilli()),
		NetworkHost:  testSeedNetworkHost,
	})
	if err != nil {
		t.Fatal(err)
	}
	body, err := connect.NewExtenderSeedBody(testSeedNetworkHost, 1, now.Add(-time.Minute), now.Add(24*time.Hour),
		[]*protocol.ExtenderRecord{record}, nil)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := connect.SignExtenderSeed(rootKey, body)
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := connect.MarshalExtenderSeedEnvelope(envelope)
	if err != nil {
		t.Fatal(err)
	}

	space := &testSeedSpace{probeErr: errors.New("blocked")}
	mirror := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		space.fetches.Add(1)
		if !serveBundle {
			http.Error(w, "no", http.StatusServiceUnavailable)
			return
		}
		w.Write(artifact)
	}))
	t.Cleanup(mirror.Close)
	// the name is never resolved: the mirror is dialed at its address
	space.mirrorUrl = "https://example.com/v1/seed.bin@" + mirror.Listener.Addr().String()
	space.mirrors = space.mirrorUrl

	settings := connect.DefaultExtenderDirectorySettings()
	settings.NetworkHosts = []string{testSeedNetworkHost}
	space.directory = connect.NewExtenderDirectory(ctx, settings)
	t.Cleanup(space.directory.Close)

	recovery := newExtenderSeedRecovery("https://api." + testSeedNetworkHost)
	recovery.directory = func() *connect.ExtenderDirectory { return space.directory }
	recovery.mirrorValue = func() string { return space.mirrors }
	recovery.controlProbe = func(context.Context, *connect.ExtenderDirectory) error {
		space.probes.Add(1)
		return space.probeErr
	}
	recovery.bundledRootKeys = func([]string) *connect.ExtenderRootKeySet {
		keys, err := connect.NewExtenderRootKeySetFromHex(hex.EncodeToString(rootPublicKey))
		if err != nil {
			t.Error(err)
		}
		return keys
	}
	pool := x509.NewCertPool()
	pool.AddCert(mirror.Certificate())
	recovery.rootCAs = pool
	recovery.initialAttemptPending = func() bool { return false }
	recovery.wake = func() { space.woken.Add(1) }
	// one attempt per pass, so a failing mirror does not retry on connect's clock
	recovery.configureBootstrap = func(s *connect.ExtenderSeedBootstrapSettings) { s.MaxAttemptCount = 1 }
	space.recovery = recovery
	return space
}

// With the control route blocked and nothing usable, the mirror's bundle makes
// an extender usable and wakes the network client.
func TestExtenderSeedRecoveryFetchesFromTheMirror(t *testing.T) {
	space := newTestSeedSpace(t, true)
	ctx := context.Background()

	wait := space.recovery.step(ctx)
	if space.directory.UsableCount(0) == 0 {
		t.Fatal("the mirror's record is not usable")
	}
	if space.probes.Load() != 1 || space.fetches.Load() != 1 || space.woken.Load() != 1 {
		t.Fatalf("probes=%d fetches=%d woken=%d, want 1 each", space.probes.Load(), space.fetches.Load(), space.woken.Load())
	}
	if wait != extenderSeedRecheckTimeout {
		t.Fatalf("wait = %s, want %s", wait, extenderSeedRecheckTimeout)
	}
	// with something usable it asks nothing and fetches nothing
	space.recovery.step(ctx)
	if space.probes.Load() != 1 || space.fetches.Load() != 1 {
		t.Fatalf("a usable directory was probed again: probes=%d fetches=%d", space.probes.Load(), space.fetches.Load())
	}
}

// With no mirror configured, which is the default, nothing is asked and no
// trust anchor is installed.
func TestExtenderSeedRecoveryWithoutMirrorsDoesNothing(t *testing.T) {
	space := newTestSeedSpace(t, true)
	space.mirrors = ""
	space.recovery.step(context.Background())
	if space.probes.Load() != 0 || space.fetches.Load() != 0 || space.directory.RootKeys().Len() != 0 {
		t.Fatalf("probes=%d fetches=%d keys=%d", space.probes.Load(), space.fetches.Load(), space.directory.RootKeys().Len())
	}
}

// With connection_recovery on and no mirror, only the bundle already accepted is
// applied. A bad or missing one leaves nothing usable and contacts no one.
func TestExtenderSeedRecoveryUsesTheStoredBundleWithoutMirrors(t *testing.T) {
	space := newTestSeedSpace(t, true)
	ctx := context.Background()
	space.recovery.recoveryOn = func() bool { return true }

	// cold start: no root key, an empty directory and no stored bundle
	space.mirrors = ""
	space.recovery.step(ctx)
	if space.fetches.Load() != 0 || space.directory.UsableCount(0) != 0 || space.directory.RootKeys().Len() != 1 {
		t.Fatalf("fetches=%d usable=%d keys=%d", space.fetches.Load(), space.directory.UsableCount(0), space.directory.RootKeys().Len())
	}

	// a mirror stores one, and a fresh directory takes it with no mirror set
	space.mirrors = space.mirrorUrl
	space.recovery.step(ctx)
	if space.fetches.Load() != 1 || space.directory.UsableCount(0) == 0 {
		t.Fatal("the mirror's bundle was not taken")
	}
	settings := connect.DefaultExtenderDirectorySettings()
	settings.NetworkHosts = []string{testSeedNetworkHost}
	space.directory = connect.NewExtenderDirectory(t.Context(), settings)
	t.Cleanup(space.directory.Close)
	space.mirrors = ""
	space.recovery.step(ctx)
	if space.fetches.Load() != 1 || space.directory.UsableCount(0) == 0 {
		t.Fatalf("fetches=%d usable=%d", space.fetches.Load(), space.directory.UsableCount(0))
	}
}

// Extenders that are listed as usable but fail every request do not keep a
// configured mirror from being asked. The passes back off, and one request that
// works ends them.
func TestExtenderSeedRecoveryPassesStaleExtenders(t *testing.T) {
	space := newTestSeedSpace(t, true)
	ctx := context.Background()
	now := time.Now()
	space.recovery.now = func() time.Time { return now }
	space.recovery.jitter = func(backoff time.Duration) time.Duration { return backoff }
	on, attempts, successes := true, uint64(0), uint64(0)
	space.recovery.recoveryOn = func() bool { return on }
	space.recovery.relayCounts = func() (uint64, uint64) { return attempts, successes }
	space.recovery.step(ctx)
	if space.fetches.Load() != 1 || space.directory.UsableCount(0) == 0 {
		t.Fatal("no usable extender to start with")
	}

	attempts = extenderSeedFailedRelayRequests
	space.recovery.step(ctx)
	if space.fetches.Load() != 2 {
		t.Fatalf("fetches=%d, the mirror was not asked", space.fetches.Load())
	}
	attempts += 10
	space.recovery.step(ctx)
	if space.fetches.Load() != 2 {
		t.Fatal("asked again inside the backoff")
	}
	now = now.Add(extenderSeedMinBackoff)
	space.recovery.step(ctx)
	if space.fetches.Load() != 3 {
		t.Fatal("not asked after the backoff")
	}
	successes += 1
	now = now.Add(time.Hour)
	space.recovery.step(ctx)
	if space.fetches.Load() != 3 {
		t.Fatal("asked although a request worked")
	}
	attempts += 10
	on = false
	space.recovery.step(ctx)
	if space.fetches.Load() != 3 {
		t.Fatal("asked without the permission")
	}
}

func TestExtenderSeedRecoveryLeavesAReachablePlatformAlone(t *testing.T) {
	space := newTestSeedSpace(t, true)
	space.probeErr = nil
	if wait := space.recovery.step(context.Background()); wait != extenderSeedRecheckTimeout {
		t.Fatalf("wait = %s", wait)
	}
	space.recovery.step(context.Background())
	if space.fetches.Load() != 0 || space.probes.Load() != 1 {
		t.Fatalf("probes=%d fetches=%d, want one probe and no fetch for %s", space.probes.Load(), space.fetches.Load(), extenderSeedControlRecheckTimeout)
	}
}

// A pass that makes nothing usable backs off from a minute, doubling. A change
// of the mirrors starts over.
func TestExtenderSeedRecoveryBacksOff(t *testing.T) {
	space := newTestSeedSpace(t, false)
	now := time.Now()
	space.recovery.now = func() time.Time { return now }
	// the exact schedule; TestExtenderSeedJitter covers the spread
	space.recovery.jitter = func(backoff time.Duration) time.Duration { return backoff }
	ctx := context.Background()

	space.recovery.step(ctx)
	first := space.fetches.Load()
	if first == 0 {
		t.Fatal("the mirror was not asked")
	}
	now = now.Add(extenderSeedMinBackoff - time.Second)
	space.recovery.step(ctx)
	if space.fetches.Load() != first {
		t.Fatal("fetched again inside the first backoff")
	}
	now = now.Add(time.Second)
	space.recovery.step(ctx)
	second := space.fetches.Load()
	if second == first {
		t.Fatal("not fetched after the first backoff")
	}
	now = now.Add(2*extenderSeedMinBackoff - time.Second)
	space.recovery.step(ctx)
	if space.fetches.Load() != second {
		t.Fatal("the backoff did not double")
	}
	space.mirrors = space.mirrorUrl + "," + space.mirrorUrl
	space.recovery.step(ctx)
	if space.fetches.Load() == second {
		t.Fatal("a changed mirror setting did not start over")
	}
}

func TestExtenderSeedMirrorsSetting(t *testing.T) {
	if err := validateControlValue("extender_seed_mirrors", "https://a.example/s@192.0.2.1"); err != nil {
		t.Fatal(err)
	}
	if err := validateControlValue("extender_seed_mirrors", "http://a.example/s"); err == nil {
		t.Fatal("a plain http mirror was accepted")
	}
	if !controlKeys["extender_seed_mirrors"] || needsRestart("extender_seed_mirrors") {
		t.Fatal("extender_seed_mirrors is not a live control key")
	}
}

func TestExtenderSeedJitter(t *testing.T) {
	seen := map[time.Duration]bool{}
	for range 100 {
		wait := extenderSeedJitter(time.Hour)
		if wait < 45*time.Minute || 75*time.Minute < wait {
			t.Fatalf("wait %s is outside +-25 %%", wait)
		}
		seen[wait] = true
	}
	if len(seen) < 2 {
		t.Fatal("the retries are not spread")
	}
}
