package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A strategy whose egress is a proxy gets no alt dialers: both are udp from
// this host, and resolve the alt host outside the proxy.
func TestAltDialersAreLeftOutOfAProxiedStrategy(t *testing.T) {
	settings := DefaultClientStrategySettings()
	settings.AltUrl = "https://alt.space.example"
	settings.ProxySettings = &ProxySettings{Network: "tcp", Address: "192.0.2.1:1080"}
	for name, clientStrategy := range map[string]*ClientStrategy{
		"proxied":        NewClientStrategy(t.Context(), settings),
		"proxied family": NewProxiedFamilyClientStrategy(t.Context(), settings, 4),
	} {
		defer clientStrategy.Close()
		for _, dialer := range testAllDialers(clientStrategy) {
			if strings.HasPrefix(dialer.description, "alt ") {
				t.Fatalf("%s strategy built %q", name, dialer.description)
			}
		}
	}
}

// alt carries no platform-auth check, so a refusing client does not dial it.
func TestPlatformAuthRefusingClientSkipsTheAltRoute(t *testing.T) {
	policy := newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), nil)
	policy.SetMode(PlatformAuthModeEnforce)
	policy.hostServices = map[string]string{platformAuthTestApiHost: "api"}
	settings := DefaultClientStrategySettings()
	settings.PlatformAuthPolicy = policy
	for _, whodis := range []bool{false, true} {
		client := newAltHttpClient(&ClientStrategy{ctx: t.Context(), settings: settings}, settings, whodis)
		defer client.CloseIdleConnections()
		_, err := client.Transport.(*altQuicBoundedTransport).transport.Dial(
			context.Background(), "", &tls.Config{ServerName: platformAuthTestApiHost}, nil)
		if !errors.Is(err, ErrPlatformAuthRefused) {
			t.Fatalf("whodis %t: err = %v, want a refusal", whodis, err)
		}
	}
}

// The smart dialer's probe clones an http.Transport, so it leaves the alt
// dialers alone instead of counting a failure against them.
func TestSmartDialerProbeSkipsAltDialers(t *testing.T) {
	previous := SetSmartDialer(true)
	defer SetSmartDialer(previous)
	settings := DefaultClientStrategySettings()
	settings.EnableNormal = false
	settings.EnableResilient = false
	settings.AltUrl = "https://alt.space.example"
	clientStrategy := NewClientStrategy(t.Context(), settings)
	defer clientStrategy.Close()
	probed := clientStrategy.probeDialers(t.Context(), func(context.Context, *clientDialer) (bool, time.Duration, error) {
		t.Fatal("an alt dialer was probed")
		return false, 0, nil
	})
	if probed != 0 {
		t.Fatalf("probed %d dialers", probed)
	}
}

// With platform_auth refusing, the alt dialers are left out of the race for a
// checked host, so a request that has one attempt spends it on a route that
// can answer.
func TestPlatformAuthRefusingStrategySpendsNoAttemptOnAlt(t *testing.T) {
	policy := newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), nil)
	policy.SetMode(PlatformAuthModeEnforce)
	policy.hostServices = map[string]string{platformAuthTestApiHost: "api"}
	altSent := 0
	alt := testRoundTripDialer("alt h3", 10, testRoundTripper(func(*http.Request) (*http.Response, error) {
		altSent += 1
		return nil, errors.New("synthetic alt failure")
	}))
	alt.altRoute = true
	settings := DefaultClientStrategySettings()
	settings.PlatformAuthPolicy = policy
	clientStrategy := testStrategyWithDialers(t, settings, alt,
		testRoundTripDialer("normal", 25, testRoundTripper(testEcho)),
	)
	url := "https://" + platformAuthTestApiHost + "/x"
	for name, send := range map[string]func(*http.Request) (*httpResult, error){
		"single attempt": func(request *http.Request) (*httpResult, error) {
			return clientStrategy.HttpSerial(request.WithContext(WithSinglePostAttempt(request.Context())), nil)
		},
		"parallel": clientStrategy.HttpParallel,
	} {
		result, err := send(testPostTo(t, t.Context(), url, "token"))
		if err != nil || string(result.bodyBytes) != "token" {
			t.Fatalf("%s: %v %+v", name, err, result)
		}
	}
	if altSent != 0 || alt.errorCount != 0 {
		t.Fatalf("alt was tried %d times, errors %d", altSent, alt.errorCount)
	}
	// a host that is not checked still has the route: its one attempt goes to
	// alt, the better dialer here
	request := testPostTo(t, WithSinglePostAttempt(t.Context()), "https://api.space.example/x", "token")
	if _, err := clientStrategy.HttpSerial(request, nil); err == nil {
		t.Fatal("the unchecked host skipped alt")
	}
	if altSent != 1 {
		t.Fatalf("alt tries = %d", altSent)
	}
}

// A switch to refusing can fall between the choice of dialers and the dial.
// The refusal is then no failure of the route.
func TestPlatformAuthRefusalOfTheAltRouteIsNotARouteError(t *testing.T) {
	alt := testRoundTripDialer("alt h3", 10, nil)
	alt.altRoute = true
	refusal := fmt.Errorf("get: %w: not checked", ErrPlatformAuthRefused)
	if alt.Update(t.Context(), refusal, time.Second) || alt.errorCount != 0 {
		t.Fatalf("the refusal counted against the dialer: %d", alt.errorCount)
	}
	stats := &apiRouteStats{}
	stats.record(t.Context(), alt, false, refusal, time.Second, 1, 0)
	if rows := stats.snapshot(); len(rows) != 0 {
		t.Fatalf("the refusal counted against the route: %+v", rows)
	}
	// any other dialer's refusal is its check failing, and counts
	direct := testRoundTripDialer("normal", 25, nil)
	if !direct.Update(t.Context(), refusal, time.Second) || direct.errorCount != 1 {
		t.Fatal("a failed check did not count")
	}
}

// An alt client follows a redirect under the api's rule.
func TestAltHttpClientKeepsTheRedirectPolicy(t *testing.T) {
	settings := DefaultClientStrategySettings()
	client := newAltHttpClient(&ClientStrategy{ctx: t.Context(), settings: settings}, settings, false)
	defer client.CloseIdleConnections()
	if client.CheckRedirect == nil {
		t.Fatal("no redirect policy")
	}
}
