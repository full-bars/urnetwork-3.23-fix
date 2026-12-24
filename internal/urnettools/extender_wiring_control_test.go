package urnettools

import (
	"strings"
	"testing"
)

func TestExtenderCamouflageAndSeedMirrorControl(t *testing.T) {
	for alias, canonical := range map[string]string{
		"extender-camouflage":   "extender_camouflage",
		"extender_camouflage":   "extender_camouflage",
		"extender-seed-mirrors": "extender_seed_mirrors",
		"extender_seed_mirrors": "extender_seed_mirrors",
	} {
		if got, ok := canonicalControlKey(alias); !ok || got != canonical {
			t.Fatalf("canonicalControlKey(%q) = %q, %v", alias, got, ok)
		}
		found := false
		for _, line := range setKeyHelps {
			found = found || strings.Contains(line, strings.ReplaceAll(canonical, "_", "-"))
		}
		if !found {
			t.Fatalf("missing help for %s", canonical)
		}
	}
	if err := validateControlValue("extender_camouflage", "maybe"); err == nil {
		t.Fatal("accepted an invalid camouflage value")
	}
	// the camouflage default is on, so off is a value the provider keeps
	if treatsOffAsClear("extender_camouflage") {
		t.Fatal("extender-camouflage off would clear back to on")
	}
	// the mirrors default to none, so off clears them
	if !treatsOffAsClear("extender_seed_mirrors") {
		t.Fatal("extender-seed-mirrors off does not clear")
	}
	if err := validateControlValue("extender_seed_mirrors", "http://a.example/s"); err == nil {
		t.Fatal("accepted a plain http mirror")
	}
	if err := validateControlValue("extender_seed_mirrors", "https://a.example/s@192.0.2.1"); err != nil {
		t.Fatal(err)
	}
}
