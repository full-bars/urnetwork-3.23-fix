package main

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/docopt/docopt-go"
	"github.com/urnetwork/connect"
)

func setTestConnectionRegion(t *testing.T, value string) {
	t.Helper()
	previous := connect.IngressCountryCode()
	if err := connect.SetIngressCountryCode(value); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { connect.SetIngressCountryCode(previous) })
}

func TestConnectionRegionControlKey(t *testing.T) {
	setTestConnectionRegion(t, "")
	for _, value := range []string{"cn", "IR", "kz", "ru", "off"} {
		if err := validateControlValue(connectionRegionKey, value); err != nil {
			t.Errorf("%s: %v", value, err)
		}
	}
	if err := validateControlValue(connectionRegionKey, "de"); err == nil {
		t.Error("de was accepted")
	}
	if needsRestart(connectionRegionKey) {
		t.Error("the setting needs a restart")
	}
	if err := applyLiveSideEffect(connectionRegionKey, "ir"); err != nil || connect.IngressCountryCode() != "ir" {
		t.Fatalf("apply: %v, region %q", err, connect.IngressCountryCode())
	}
	if err := applyLiveSideEffect(connectionRegionKey, "off"); err != nil || connect.IngressCountryCode() != "" {
		t.Fatalf("off: %v, region %q", err, connect.IngressCountryCode())
	}
	state := newControlState()
	if value := connectionRegionValue(state); value != "off" {
		t.Errorf("unset value %q", value)
	}
	// the log goes into diag bundles
	if got := controlLogValue(connectionRegionKey, "ir"); got != "(set)" {
		t.Errorf("logged %q", got)
	}
}

// The activation post never takes an extender, and a proxied slot's settings
// are left as they were. The permission is off until the key is set.
func TestPlatformApiSettingsKeepActivationAndProxyPaths(t *testing.T) {
	activation := extenderActivationStrategySettings()
	if activation.ExtenderDirectory != nil || activation.ExtenderFallback != nil {
		t.Fatal("the activation strategy can use an extender")
	}

	direct := providerPlatformApiSettings("https://api.example.com")
	if direct.ExtenderDirectory != nil || direct.ExtenderFallback != globalConnectionRecovery {
		t.Fatal("the direct api strategy does not follow connection_recovery")
	}
	if globalConnectionRecovery.Enabled() {
		t.Fatal("connection_recovery is on by default")
	}
	// the strategy of the platform transports
	slot := providerClientStrategySettings("https://api.example.com")
	if slot.ExtenderDirectory != nil || slot.ExtenderFallback != nil {
		t.Fatal("a slot's transport settings can use an extender")
	}
	slot.ProxySettings = &connect.ProxySettings{Address: "127.0.0.1:1", Network: "tcp"}
	slot.SetExtenderFallback(globalConnectionRecovery)
	if slot.ExtenderFallback != nil {
		t.Fatal("a proxied slot can use an extender")
	}
}

func TestConnectionRecoveryControlKey(t *testing.T) {
	t.Cleanup(func() { globalConnectionRecovery.SetEnabled(false) })
	for value, ok := range map[string]bool{"on": true, "off": true, "yes": false, "": false} {
		if err := validateControlValue(connectionRecoveryKey, value); (err == nil) != ok {
			t.Errorf("%q: %v", value, err)
		}
	}
	if needsRestart(connectionRecoveryKey) {
		t.Error("the setting needs a restart")
	}
	state := newControlState()
	if value := connectionRecoveryValue(state); value != "off" {
		t.Fatalf("default %q", value)
	}
	for _, value := range []string{"on", "off"} {
		if err := applyLiveSideEffect(connectionRecoveryKey, value); err != nil {
			t.Fatal(err)
		}
		if globalConnectionRecovery.Enabled() != (value == "on") {
			t.Fatalf("%s was not applied", value)
		}
	}
	// a region does not give the permission
	setTestConnectionRegion(t, "cn")
	if err := applyLiveSideEffect(connectionRegionKey, "ir"); err != nil || globalConnectionRecovery.Enabled() {
		t.Fatalf("a region turned recovery on: %v", err)
	}
}

func TestConnectUrlDomainIsProtected(t *testing.T) {
	withTempHome(t)
	opts := docopt.Opts{"--connect_url": "wss://connect.split.example", "--api_url": "https://api.example.com"}
	if connectUrl, err := resolveConnectUrl(opts); err != nil || connectUrl != "wss://connect.split.example" {
		t.Fatalf("%q %v", connectUrl, err)
	}
	setTestConnectionRegion(t, "kz")
	refused := errors.New("the name reached the dialer")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// the lookup ends at once with this context, and the dialer is never called
	_, err := connect.PlatformDialContext(func(context.Context, string, string) (net.Conn, error) {
		return nil, refused
	})(ctx, "tcp", "connect.split.example:443")
	if err == nil || errors.Is(err, refused) {
		t.Fatalf("dial: %v", err)
	}
}
