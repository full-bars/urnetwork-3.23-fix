package main

import (
	"testing"

	"github.com/urnetwork/connect"
)

func TestProviderAltUrlEnabledParsesTheEnvironment(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", true}, {"on", true}, {"1", true}, {"garbage", true},
		{"off", false}, {"OFF", false}, {" 0 ", false}, {"false", false}, {"No", false},
	} {
		t.Setenv("URNETWORK_ALT", tc.value)
		if got := providerAltUrlEnabled(); got != tc.want {
			t.Fatalf("URNETWORK_ALT=%q: enabled=%v, want %v", tc.value, got, tc.want)
		}
	}
}

func TestApplyProviderAltUrlDerivesTheAltOfTheConnectUrl(t *testing.T) {
	t.Setenv("URNETWORK_ALT", "")
	for _, tc := range []struct {
		connectUrl string
		want       string
	}{
		{"wss://connect.bringyour.com", "wss://alt.bringyour.com"},
		{"wss://connect.bringyour.com:443", "wss://alt.bringyour.com"},
		{"wss://connect-v4.bringyour.com", "wss://alt-v4.bringyour.com"},
		{"wss://g2-connect.example.net:8443", "wss://g2-alt.example.net:8443"},
		// no service label, or no host name to derive from
		{"wss://127.0.0.1:8080", ""},
		{"wss://localhost", ""},
		{"", ""},
	} {
		settings := connect.DefaultPlatformTransportSettings()
		applyProviderAltUrl(settings, tc.connectUrl)
		if settings.AltUrl != tc.want {
			t.Fatalf("connect url %q: alt url %q, want %q", tc.connectUrl, settings.AltUrl, tc.want)
		}
	}
}

func TestApplyProviderAltUrlLeavesTheSettingsAloneWhenOff(t *testing.T) {
	t.Setenv("URNETWORK_ALT", "off")
	settings := connect.DefaultPlatformTransportSettings()
	applyProviderAltUrl(settings, "wss://connect.bringyour.com")
	if settings.AltUrl != "" {
		t.Fatalf("URNETWORK_ALT=off still set the alt url to %q", settings.AltUrl)
	}
	if settings.DnsPumpHost != connect.DefaultDnsPumpHost {
		t.Fatalf("URNETWORK_ALT=off changed the pump host to %q", settings.DnsPumpHost)
	}
	// a nil settings value is not an error
	applyProviderAltUrl(nil, "wss://connect.bringyour.com")
}

// The settings the provider builds for an identity carry the alt url of the
// platform's space, and every identity gets the same one: whether a carrier
// uses it is the h3 mode's decision (platformTransportSettingsFor).
func TestProviderPlatformTransportSettingsCarryTheAltUrl(t *testing.T) {
	t.Setenv("URNETWORK_ALT", "")
	proxied := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:1080"}
	for name, settings := range map[string]*connect.PlatformTransportSettings{
		"direct":  providerPlatformTransportSettings(nil, true, "wss://connect.bringyour.com", nil),
		"proxied": providerPlatformTransportSettings(proxied, false, "wss://connect.bringyour.com", nil),
	} {
		if settings.AltUrl != "wss://alt.bringyour.com" {
			t.Fatalf("%s identity: alt url %q", name, settings.AltUrl)
		}
	}
	// the h3 mode policy is unchanged by the alt url
	if providerPlatformTransportSettings(proxied, false, "wss://connect.bringyour.com", nil).EnableH3 {
		t.Fatal("a proxied identity was eligible for H3")
	}
	t.Setenv("URNETWORK_ALT", "off")
	if got := providerPlatformTransportSettings(nil, true, "wss://connect.bringyour.com", nil).AltUrl; got != "" {
		t.Fatalf("URNETWORK_ALT=off: alt url %q", got)
	}
}

// The dns pump carrier follows the alt url only when the pump host is empty. The
// default pump host is a name of its own, so applying the alt url clears it, and
// a connect url that derives no alt url keeps it (an empty pump host with no alt
// url would leave the carrier with no destination).
func TestApplyProviderAltUrlClearsThePumpHostOnlyWithAnAltUrl(t *testing.T) {
	t.Setenv("URNETWORK_ALT", "")
	settings := connect.DefaultPlatformTransportSettings()
	if settings.DnsPumpHost == "" {
		t.Fatal("the default pump host is empty, so the premise of this test is gone")
	}
	applyProviderAltUrl(settings, "wss://connect.bringyour.com")
	if settings.DnsPumpHost != "" {
		t.Fatalf("pump host %q kept beside alt url %q", settings.DnsPumpHost, settings.AltUrl)
	}
	settings = connect.DefaultPlatformTransportSettings()
	applyProviderAltUrl(settings, "wss://127.0.0.1:8080")
	if settings.AltUrl != "" || settings.DnsPumpHost != connect.DefaultDnsPumpHost {
		t.Fatalf("a connect url with no alt url changed the settings: alt %q pump %q", settings.AltUrl, settings.DnsPumpHost)
	}
}

// Every api strategy the provider builds reaches the alt service of its space,
// and URNETWORK_ALT turns that off with the platform carriers.
func TestProviderApiStrategiesCarryTheAltUrl(t *testing.T) {
	apiUrl := "https://api.bringyour.com"
	build := map[string]func() *connect.ClientStrategySettings{
		"provider":   func() *connect.ClientStrategySettings { return providerClientStrategySettings(apiUrl) },
		"platform":   func() *connect.ClientStrategySettings { return providerPlatformApiSettings(apiUrl) },
		"claim read": func() *connect.ClientStrategySettings { return claimReadStrategySettings(apiUrl) },
		"activation": func() *connect.ClientStrategySettings {
			return extenderActivationSettingsFor(apiUrl)
		},
	}
	for _, env := range []struct{ value, want string }{
		{"", "https://alt.bringyour.com"},
		{"off", ""},
	} {
		t.Setenv("URNETWORK_ALT", env.value)
		for name, settings := range build {
			if got := settings().AltUrl; got != env.want {
				t.Fatalf("URNETWORK_ALT=%q: %s strategy alt url %q, want %q", env.value, name, got, env.want)
			}
		}
	}
}
