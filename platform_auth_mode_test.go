package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// Enforce refuses a failed check with no release gate and whatever the app's
// version is. Log never refuses, even past a release that the gate names.
func TestPlatformAuthModeDecidesRefusal(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	for _, c := range []struct {
		name   string
		mode   PlatformAuthMode
		gate   string
		refuse bool
	}{
		{name: "release mode, no gate", mode: PlatformAuthModeRelease, gate: "", refuse: false},
		{name: "release mode, gate passed", mode: PlatformAuthModeRelease, gate: "2026.12.9", refuse: true},
		{name: "log mode, gate passed", mode: PlatformAuthModeLog, gate: "2026.12.9", refuse: false},
		{name: "enforce mode, no gate", mode: PlatformAuthModeEnforce, gate: "", refuse: true},
	} {
		settings := DefaultPlatformAuthSettings()
		settings.RefuseFromRelease = c.gate
		policy := newPlatformAuthTestPolicy(t, root, settings)
		policy.SetMode(c.mode)
		err := policy.note(platformAuthTestConnectHost, protocol.PlatformAuthReasonProofSignature)
		if errors.Is(err, ErrPlatformAuthRefused) != c.refuse {
			t.Errorf("%s: err = %v, want refused = %t", c.name, err, c.refuse)
		}
		if got := policy.Refuses(platformAuthTestConnectHost); got != c.refuse {
			t.Errorf("%s: Refuses = %t", c.name, got)
		}
		if policy.Refuses("api.other.invalid") {
			t.Errorf("%s: refuses a host the policy does not name", c.name)
		}
	}
}

func TestPlatformAuthOutcomeObserverSeesEveryOutcome(t *testing.T) {
	policy := newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), nil)
	seen := []string{}
	policy.SetOutcomeObserver(func(serverName string, outcome string) {
		seen = append(seen, serverName+" "+outcome)
	})
	policy.note(platformAuthTestApiHost, PlatformAuthOutcomeVerified)
	policy.note(platformAuthTestConnectHost, PlatformAuthOutcomeUnavailable)
	if len(seen) != 2 || seen[0] != platformAuthTestApiHost+" verified" || seen[1] != platformAuthTestConnectHost+" unavailable" {
		t.Fatalf("seen = %v", seen)
	}
}

// The process default reaches every settings value made after it, so no
// strategy of the process is left without the check.
func TestPlatformAuthDefaultPolicyReachesDefaultSettings(t *testing.T) {
	policy := newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), nil)
	t.Cleanup(func() { SetDefaultPlatformAuthPolicy(nil) })
	SetDefaultPlatformAuthPolicy(policy)
	if DefaultConnectSettings().PlatformAuthPolicy != policy {
		t.Fatal("DefaultConnectSettings does not carry the default policy")
	}
	if DefaultClientStrategySettings().PlatformAuthPolicy != policy {
		t.Fatal("DefaultClientStrategySettings does not carry the default policy")
	}
	SetDefaultPlatformAuthPolicy(nil)
	if DefaultConnectSettings().PlatformAuthPolicy != nil {
		t.Fatal("a nil default still sets a policy")
	}
}

// A plain http client of the platform is checked before it sends a credential
// while the policy refuses, and is left alone otherwise.
func TestPlatformAuthGuardsAPlainHttpTransport(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	for _, relay := range []bool{false, true} {
		front := newPlatformAuthTestFront(t, root, platformAuthTestNow.Add(-1*time.Hour), platformAuthTestNow.Add(71*time.Hour))
		if relay {
			front.otherExporter = make([]byte, protocol.PlatformAuthExporterSize)
		}
		policy := newPlatformAuthTestPolicy(t, root, nil)
		address, pool, lines := newPlatformAuthTestPreRequestServer(t, front)
		_, port, _ := net.SplitHostPort(address)
		endpoint := "https://" + net.JoinHostPort(platformAuthTestConnectHost, port)
		newTransport := func() *http.Transport {
			return &http.Transport{
				DialContext:     redirectDial(address),
				TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13},
			}
		}

		transport := newTransport()
		policy.GuardHttpTransport(endpoint, transport)
		if transport.DialTLSContext != nil {
			t.Fatal("a transport was changed while the policy does not refuse")
		}

		policy.SetMode(PlatformAuthModeEnforce)
		transport = newTransport()
		policy.GuardHttpTransport(endpoint, transport)
		request, _ := http.NewRequest(http.MethodGet, endpoint+"/", nil)
		request.Header.Set("Authorization", "Bearer synthetic-test")
		response, err := (&http.Client{Transport: transport, Timeout: 30 * time.Second}).Do(request)
		if relay {
			if !errors.Is(err, ErrPlatformAuthRefused) {
				t.Fatalf("a relayed proof: err = %v", err)
			}
			if got := lines(); len(got) != 1 || got[0] != "GET "+PlatformAuthPath+" " {
				t.Fatalf("a refused connection carried %v", got)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, response.Body)
		response.Body.Close()
		if got := lines(); len(got) != 2 || got[1] != "GET / Bearer synthetic-test" {
			t.Fatalf("requests = %v, want the check before the credential", got)
		}
	}
}

// Every dial of the returned function goes to address.
func redirectDial(address string) DialContextFunction {
	return func(ctx context.Context, network string, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
}
