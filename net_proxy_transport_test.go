package connect

import (
	"context"
	"errors"
	"net"
	"testing"
)

func TestProxiedPlatformTransportOffersNoH3(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		factory, verdict, dialOverride bool
	}{
		{name: "no slot endpoint"},
		{name: "endpoint without strict verdict", factory: true},
		{name: "verdict without endpoint", verdict: true},
		{name: "untrusted resolver dialer", factory: true, verdict: true, dialOverride: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkProxyTransportModes(t, true, tc.factory, tc.verdict, tc.dialOverride, false)
		})
	}
}

func TestPlatformTransportOffersH3WithAProxySlotOrOnTheDirectPath(t *testing.T) {
	t.Run("proxy with endpoint, verdict and proxy resolver", func(t *testing.T) {
		checkProxyTransportModes(t, true, true, true, false, true)
	})
	t.Run("direct transport", func(t *testing.T) {
		checkProxyTransportModes(t, false, false, false, false, true)
	})
}

func checkProxyTransportModes(t *testing.T, proxied, factory, verdict, dialOverride, wantH3 bool) {
	t.Helper()
	strategySettings := proxyH3TestStrategy()
	if !proxied {
		strategySettings.ProxySettings = nil
	}
	if dialOverride {
		strategySettings.ConnectSettings.DialContextSettings = &DialContextSettings{}
	}
	ctx := t.Context()
	strategy := NewClientStrategy(ctx, strategySettings)
	defer strategy.Close()
	settings := DefaultPlatformTransportSettings()
	settings.ModePreferences = DefaultTransportModePreferences()
	if factory {
		settings.H3PacketConnFactory = func(context.Context) (net.PacketConn, error) {
			t.Error("disabled transport attempted to open an endpoint")
			return nil, errors.New("unexpected packet endpoint")
		}
	}
	if verdict {
		// Construct the mode list while the slot is still waiting for a
		// verdict. The live check must be able to start H3 when it turns ok.
		settings.H3ProxyUDPAllowed = func() bool { return false }
	}
	settings.StartDisabled = true
	transport := NewPlatformTransportWithTargetMode(ctx, strategy, NewRouteManager(ctx, "proxy"), "https://localhost", &ClientAuth{ByJwt: "jwt", InstanceId: NewId(), AppVersion: "1.0.0", ProvideIntent: true}, TransportModeH3, settings)
	defer transport.Close()
	expect := TransportModeH1
	if wantH3 {
		expect = TransportModeH3
	}
	if transport.targetMode != expect {
		t.Fatalf("target mode %s, expected %s", transport.targetMode, expect)
	}
	for _, mode := range []TransportMode{TransportModeH3, TransportModeH3Dns, TransportModeH3DnsPump} {
		if offered := transport.modePreference(mode) != modePreferenceNone; offered != wantH3 {
			t.Fatalf("offers %s = %t, want %t", mode, offered, wantH3)
		}
	}
}
