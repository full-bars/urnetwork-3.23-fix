package extender

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// A peer extender's attestor over a fresh identity key, signing as an
// extender does, and the key.
func newTestPeerAttestor(t *testing.T) (*connect.ExtenderProbeAttestor, ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return connect.NewExtenderProbeExtenderAttestor(publicKey, connect.NewExtenderPeerProbeSigner(privateKey)), publicKey, privateKey
}

// An open extender with an identity, and the identity's key pair.
func newTestProbeFixture(
	t *testing.T,
	configure func(settings *ExtenderSettings),
) (*extenderFixture, ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	seed, err := connect.NewExtenderKeySeed()
	if err != nil {
		t.Fatal(err)
	}
	privateKey, err := connect.ExtenderPrivateKeyFromSeed(seed)
	if err != nil {
		t.Fatal(err)
	}
	fixture := newExtenderFixtureWithSecrets(t, "127.0.0.1", nil, func(settings *ExtenderSettings) {
		settings.IdentityKeySeed = seed
		if configure != nil {
			configure(settings)
		}
	})
	return fixture, privateKey.Public().(ed25519.PublicKey), privateKey
}

// The next fixture error whose stage matches, within a bound.
func waitForFixtureError(t *testing.T, fixture *extenderFixture, stage string) error {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case err := <-fixture.errors:
			if strings.HasPrefix(err.Error(), stage+":") {
				return err
			}
		case <-deadline:
			t.Fatalf("no %q error was reported", stage)
			return nil
		}
	}
}

// Probes the fixture once over the carrier with the attestor, failing the test
// on an error.
func probeTestFixture(
	t *testing.T,
	fixture *extenderFixture,
	carrier string,
	publicKey []byte,
	attestor *connect.ExtenderProbeAttestor,
) *connect.ExtenderLatencyProbe {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	probe, err := connect.ProbeExtenderLatency(ctx, fixture.connectSettings(), testProbeConfig(fixture, carrier, publicKey), attestor)
	if err != nil {
		t.Fatalf("%s: %v", carrier, err)
	}
	if probe.Rtt <= 0 {
		t.Fatalf("%s: rtt = %s", carrier, probe.Rtt)
	}
	return probe
}
