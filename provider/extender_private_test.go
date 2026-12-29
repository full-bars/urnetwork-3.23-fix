package main

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
)

const testPrivateExtenderSecret = "private-ext-s3cr3t-do-not-log"

func TestParsePrivateExtenderEntry(t *testing.T) {
	addr, secret, err := parsePrivateExtenderEntry("203.0.113.5 " + testPrivateExtenderSecret)
	if err != nil || addr != netip.MustParseAddr("203.0.113.5") || secret != testPrivateExtenderSecret {
		t.Fatalf("space form = %v %q %v", addr, secret, err)
	}
	addr, secret, err = parsePrivateExtenderEntry("203.0.113.6=" + testPrivateExtenderSecret)
	if err != nil || addr != netip.MustParseAddr("203.0.113.6") || secret != testPrivateExtenderSecret {
		t.Fatalf("equals form = %v %q %v", addr, secret, err)
	}
	addr, secret, err = parsePrivateExtenderEntry("[2001:db8::1] " + testPrivateExtenderSecret)
	if err != nil || addr != netip.MustParseAddr("2001:db8::1") || secret != testPrivateExtenderSecret {
		t.Fatalf("bracketed v6 form = %v %q %v", addr, secret, err)
	}

	for _, bad := range []string{
		"",
		"203.0.113.5",
		"not-an-ip " + testPrivateExtenderSecret,
		"203.0.113.5 ",
		"0.0.0.0 " + testPrivateExtenderSecret,
		":: " + testPrivateExtenderSecret,
	} {
		_, _, err := parsePrivateExtenderEntry(bad)
		if err == nil {
			t.Errorf("accepted %q", bad)
			continue
		}
		if strings.Contains(err.Error(), testPrivateExtenderSecret) {
			t.Errorf("error for %q leaks the secret: %v", bad, err)
		}
	}
}

func TestParsePrivateExtendersEnv(t *testing.T) {
	got, err := parsePrivateExtendersEnv("203.0.113.5=s1, [2001:db8::2] s2\n203.0.113.5=s3")
	if err != nil {
		t.Fatal(err)
	}
	want := map[netip.Addr]string{
		netip.MustParseAddr("203.0.113.5"): "s3",
		netip.MustParseAddr("2001:db8::2"): "s2",
	}
	if len(got) != len(want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
	for addr, secret := range want {
		if got[addr] != secret {
			t.Errorf("%s = %q, want %q", addr, got[addr], secret)
		}
	}
	if _, err := parsePrivateExtendersEnv("bad-entry"); err == nil {
		t.Fatal("invalid env entry accepted")
	}
}

func TestLoadPrivateExtendersPrecedence(t *testing.T) {
	dir := t.TempDir()
	statePath := secretStatePath(dir)
	envFile := filepath.Join(dir, "private.txt")
	if err := os.WriteFile(envFile, []byte("198.51.100.10 from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Default: no override.
	if entries, source, err := loadPrivateExtenders(func(string) string { return "" }, statePath); err != nil || len(entries) != 0 || source != "" {
		t.Fatalf("default = %v %q %v", entries, source, err)
	}

	// Address+secret env pair.
	envPair := func(key string) string {
		switch key {
		case privateExtenderAddressEnv:
			return "203.0.113.7"
		case privateExtenderSecretEnv:
			return "pair-secret"
		}
		return ""
	}
	entries, source, err := loadPrivateExtenders(envPair, statePath)
	if err != nil || source != privateExtenderAddressEnv || entries[netip.MustParseAddr("203.0.113.7")] != "pair-secret" {
		t.Fatalf("pair env = %v %q %v", entries, source, err)
	}

	// A half pair is an error, never a silent fallback.
	if _, _, err := loadPrivateExtenders(func(key string) string {
		if key == privateExtenderAddressEnv {
			return "203.0.113.7"
		}
		return ""
	}, statePath); err == nil {
		t.Fatal("address without secret accepted")
	}
	if _, _, err := loadPrivateExtenders(func(key string) string {
		if key == privateExtenderSecretEnv {
			return "pair-secret"
		}
		return ""
	}, statePath); err == nil {
		t.Fatal("secret without address accepted")
	}

	// File env beats the list env.
	envList := func(key string) string {
		switch key {
		case privateExtendersEnv:
			return "203.0.113.8=list-secret"
		case privateExtenderFileEnv:
			return envFile
		}
		return ""
	}
	entries, source, err = loadPrivateExtenders(envList, statePath)
	if err != nil || source != privateExtenderFileEnv || entries[netip.MustParseAddr("198.51.100.10")] != "from-file" {
		t.Fatalf("file env = %v %q %v", entries, source, err)
	}

	// State file beats every env form.
	stateFile := filepath.Join(dir, privateExtenderFileName)
	if err := os.WriteFile(stateFile, []byte("198.51.100.20 from-state\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, source, err = loadPrivateExtenders(envList, statePath)
	if err != nil || !strings.Contains(source, "urnet-tools") || entries[netip.MustParseAddr("198.51.100.20")] != "from-state" {
		t.Fatalf("state file = %v %q %v", entries, source, err)
	}
	if len(entries) != 1 {
		t.Fatalf("state file entries = %v, want only the state file entry", entries)
	}

	// Errors never echo a secret.
	badDir := t.TempDir()
	badFile := filepath.Join(badDir, "bad.txt")
	if err := os.WriteFile(badFile, []byte("not-an-ip "+testPrivateExtenderSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = loadPrivateExtenders(func(key string) string {
		if key == privateExtenderFileEnv {
			return badFile
		}
		return ""
	}, secretStatePath(badDir))
	if err == nil || strings.Contains(err.Error(), testPrivateExtenderSecret) {
		t.Fatalf("invalid file err = %v", err)
	}
}

func TestPrivateExtenderManagerAttachReloadClear(t *testing.T) {
	dir := t.TempDir()
	statePath := secretStatePath(dir)
	stateFile := filepath.Join(dir, privateExtenderFileName)
	if err := os.WriteFile(stateFile, []byte("203.0.113.5 "+testPrivateExtenderSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	m := newPrivateExtenderManager(func(string) string { return "" }, statePath)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategy := connect.NewClientStrategy(ctx, connect.DefaultClientStrategySettings())
	if err := m.Attach(ctx, strategy); err != nil {
		t.Fatal(err)
	}

	want := map[netip.Addr]string{netip.MustParseAddr("203.0.113.5"): testPrivateExtenderSecret}
	got := strategy.CustomExtenders()
	if got[netip.MustParseAddr("203.0.113.5")] != want[netip.MustParseAddr("203.0.113.5")] {
		t.Fatalf("attached extenders = %v, want %v", got, want)
	}

	addrs, source := m.Summary()
	if !slices.Equal(addrs, []string{"203.0.113.5"}) || !strings.Contains(source, "urnet-tools") {
		t.Fatalf("summary = %v %q", addrs, source)
	}

	// Reload picks up a new address and secret.
	if err := os.WriteFile(stateFile, []byte("198.51.100.9 rotated-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Reload(); err != nil {
		t.Fatal(err)
	}
	got = strategy.CustomExtenders()
	if _, old := got[netip.MustParseAddr("203.0.113.5")]; old {
		t.Fatalf("reload kept the old address: %v", got)
	}
	if got[netip.MustParseAddr("198.51.100.9")] != "rotated-secret" {
		t.Fatalf("reload extenders = %v", got)
	}

	// Clearing the file resumes normal discovery.
	if err := os.Remove(stateFile); err != nil {
		t.Fatal(err)
	}
	if err := m.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := strategy.CustomExtenders(); len(got) != 0 {
		t.Fatalf("cleared override still carries %v", got)
	}
	addrs, _ = m.Summary()
	if len(addrs) != 0 {
		t.Fatalf("summary after clear = %v", addrs)
	}
}

// An invalid reload keeps the previous working override instead of dropping
// the operator's only way out.
func TestPrivateExtenderManagerInvalidReloadKeepsPrevious(t *testing.T) {
	dir := t.TempDir()
	statePath := secretStatePath(dir)
	stateFile := filepath.Join(dir, privateExtenderFileName)
	if err := os.WriteFile(stateFile, []byte("203.0.113.5 keep-me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newPrivateExtenderManager(func(string) string { return "" }, statePath)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategy := connect.NewClientStrategy(ctx, connect.DefaultClientStrategySettings())
	if err := m.Attach(ctx, strategy); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(stateFile, []byte("bad-entry\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Reload(); err == nil {
		t.Fatal("invalid reload returned nil")
	}
	if strategy.CustomExtenders()[netip.MustParseAddr("203.0.113.5")] != "keep-me" {
		t.Fatalf("invalid reload dropped the working override: %v", strategy.CustomExtenders())
	}
	if m.LastError() == "" {
		t.Fatal("an invalid reload did not record its error")
	}
}

// An invalid configuration at start fails closed: no strategy accepts it, and
// the error names the problem without the secret.
func TestPrivateExtenderManagerInvalidConfigFailsClosed(t *testing.T) {
	dir := t.TempDir()
	statePath := secretStatePath(dir)
	if err := os.WriteFile(filepath.Join(dir, privateExtenderFileName), []byte("not-an-ip "+testPrivateExtenderSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newPrivateExtenderManager(func(string) string { return "" }, statePath)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategy := connect.NewClientStrategy(ctx, connect.DefaultClientStrategySettings())
	if err := m.Attach(ctx, strategy); err == nil {
		t.Fatal("an invalid private extender file was accepted at start")
	}
	if len(strategy.CustomExtenders()) != 0 {
		t.Fatalf("an invalid override was applied: %v", strategy.CustomExtenders())
	}
	if m.Active() {
		t.Fatal("an invalid override reports active")
	}
	errText := m.LastError()
	if errText == "" {
		t.Fatal("the invalid override has no status error")
	}
	if strings.Contains(errText, testPrivateExtenderSecret) {
		t.Fatalf("the status error leaks the secret: %s", errText)
	}
}

// A valid override forces the direct slot off the family group at launch and
// keeps ip_version from overriding that while it lasts.
func TestPrivateExtenderUsesLegacyTransportAtLaunch(t *testing.T) {
	withTempHome(t)
	prev := globalPrivateExtenders
	t.Cleanup(func() { globalPrivateExtenders = prev })
	dir := t.TempDir()
	path := filepath.Join(dir, privateExtenderFileName)
	globalPrivateExtenders = newPrivateExtenderManager(func(string) string { return "" }, secretStatePath(dir))
	if privateExtenderUsesLegacyTransport() {
		t.Fatal("no override forced the legacy transport")
	}
	if err := os.WriteFile(path, []byte("203.0.113.5 "+testPrivateExtenderSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	globalPrivateExtenders = newPrivateExtenderManager(func(string) string { return "" }, secretStatePath(dir))
	if !privateExtenderUsesLegacyTransport() {
		t.Fatal("a private extender override did not force the legacy transport")
	}
	if strategy, err := newProviderClientStrategy(context.Background(), connect.DefaultClientStrategySettings()); err != nil {
		t.Fatalf("direct slot strategy refused a valid override: %v", err)
	} else {
		strategy.Close()
	}
	if err := os.WriteFile(path, []byte("not-an-ip "+testPrivateExtenderSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	globalPrivateExtenders = newPrivateExtenderManager(func(string) string { return "" }, secretStatePath(dir))
	if strategy, err := newProviderClientStrategy(context.Background(), connect.DefaultClientStrategySettings()); err == nil {
		strategy.Close()
		t.Fatal("direct slot strategy accepted an invalid override")
	}
}

// The JWT refresh strategy takes the private extender override, and an invalid
// override stops it instead of dialing the api directly.
func TestProviderClientStrategyWithDefaultsUsesPrivateExtender(t *testing.T) {
	withTempHome(t)
	prev := globalPrivateExtenders
	t.Cleanup(func() { globalPrivateExtenders = prev })
	dir := t.TempDir()
	path := filepath.Join(dir, privateExtenderFileName)
	if err := os.WriteFile(path, []byte("203.0.113.5 "+testPrivateExtenderSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	globalPrivateExtenders = newPrivateExtenderManager(func(string) string { return "" }, secretStatePath(dir))
	strategy, err := newProviderClientStrategyWithDefaults(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer strategy.Close()
	if got := strategy.CustomExtenders()[netip.MustParseAddr("203.0.113.5")]; got != testPrivateExtenderSecret {
		t.Fatalf("refresh strategy extenders = %v", strategy.CustomExtenders())
	}

	if err := os.WriteFile(path, []byte("not-an-ip "+testPrivateExtenderSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	globalPrivateExtenders = newPrivateExtenderManager(func(string) string { return "" }, secretStatePath(dir))
	if _, err := newProviderClientStrategyWithDefaults(context.Background()); err == nil {
		t.Fatal("an invalid override did not stop the refresh strategy")
	}
}

// The status reading carries an invalid private extender configuration error
// without the secret value.
func TestExtenderReadingReportsPrivateExtenderConfigError(t *testing.T) {
	withTempHome(t)
	prev := globalPrivateExtenders
	t.Cleanup(func() { globalPrivateExtenders = prev })
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, privateExtenderFileName), []byte("not-an-ip "+testPrivateExtenderSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	globalPrivateExtenders = newPrivateExtenderManager(func(string) string { return "" }, secretStatePath(dir))
	m := newExtenderManager()
	m.environ = func(string) string { return "" }
	reading := m.Reading()
	if !strings.Contains(reading.PrivateExtendersError, "invalid private extender") {
		t.Fatalf("reading private extender error = %q", reading.PrivateExtendersError)
	}
	if strings.Contains(reading.PrivateExtendersError, testPrivateExtenderSecret) {
		t.Fatalf("reading error leaks the secret: %s", reading.PrivateExtendersError)
	}
}
