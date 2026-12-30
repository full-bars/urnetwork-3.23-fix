package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSettingsReadIsQuietOnAHostWithNoStateFolder(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	out := captureTlog(t, initTlsHelloForCommand)
	if strings.Contains(out, "could not be read") {
		t.Fatalf("a fresh host must not warn:\n%s", out)
	}
}
