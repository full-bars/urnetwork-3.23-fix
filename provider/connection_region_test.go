package main

import (
	"fmt"
	"testing"
	"time"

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
// are left as they were.
func TestPlatformApiSettingsKeepActivationAndProxyPaths(t *testing.T) {
	activation := extenderActivationStrategySettings()
	if activation.ExtenderDirectory != nil || activation.ExtenderDirectoryFallback {
		t.Fatal("the activation strategy can use an extender")
	}

	directory := connect.NewExtenderDirectory(t.Context(), connect.DefaultExtenderDirectorySettings())
	defer directory.Close()
	direct := providerPlatformApiSettings("https://api.example.com", directory)
	if direct.ExtenderDirectory != directory || !direct.ExtenderDirectoryFallback {
		t.Fatal("the direct strategy has no extender fallback")
	}
	// the strategy of the platform transports
	slot := providerClientStrategySettings("https://api.example.com")
	if slot.ExtenderDirectory != nil || slot.ExtenderDirectoryFallback {
		t.Fatal("a slot's transport settings can use an extender")
	}
	slot.ProxySettings = &connect.ProxySettings{Address: "127.0.0.1:1", Network: "tcp"}
	slot.SetExtenderDirectoryFallback(directory)
	if slot.ExtenderDirectory != nil {
		t.Fatal("a proxied slot can use an extender")
	}
}

func TestConnectionRegionSuggestion(t *testing.T) {
	setTestConnectionRegion(t, "")
	now := time.Unix(1_800_000_000, 0)
	lines := []string{}
	suggestion := &connectionRegionSuggestion{
		now: func() time.Time { return now },
		log: func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) },
	}

	suggestion.observe(false)
	now = now.Add(connectionRegionSuggestAfter - time.Second)
	suggestion.observe(false)
	if len(lines) != 0 {
		t.Fatalf("logged early: %v", lines)
	}
	// a connection starts the count again
	suggestion.observe(true)
	suggestion.observe(false)
	now = now.Add(connectionRegionSuggestAfter)
	suggestion.observe(false)
	suggestion.observe(false)
	if len(lines) != 1 {
		t.Fatalf("lines %v", lines)
	}
	now = now.Add(connectionRegionSuggestEvery)
	suggestion.observe(false)
	if len(lines) != 2 {
		t.Fatalf("not repeated: %v", lines)
	}

	setTestConnectionRegion(t, "cn")
	now = now.Add(connectionRegionSuggestEvery)
	suggestion.suggest()
	if len(lines) != 2 {
		t.Fatalf("suggested with a region set: %v", lines)
	}
}
