package connect

import (
	"context"
	"crypto/tls"
	"errors"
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
