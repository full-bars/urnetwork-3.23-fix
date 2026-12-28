package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect"
)

func TestDnsControlKeys(t *testing.T) {
	for _, key := range []string{"dns_servers", "dns_backup"} {
		if !liveEffectKeys[key] {
			t.Errorf("%s: needs a restart, want live", key)
		}
	}
	for _, value := range []string{"off", "https://dns.example/dns-query,192.0.2.53"} {
		if err := validateControlValue("dns_servers", value); err != nil {
			t.Errorf("dns_servers %q: %v", value, err)
		}
	}
	if err := validateControlValue("dns_servers", "dns.example"); err == nil {
		t.Error("dns_servers accepted a bare host name")
	}
	if err := validateControlValue("dns_backup", "maybe"); err == nil {
		t.Error("dns_backup accepted a value that is not on or off")
	}
}

// The startup replay follows the persisted values in both directions.
func TestDnsSettingsStartupReplay(t *testing.T) {
	oldState := globalControlState
	t.Cleanup(func() {
		globalControlState = oldState
		connect.SetUserDnsServers(connect.DnsServers{})
		connect.SetDohBackupEnabled(true)
	})
	state := newControlState()
	globalControlState = state

	if err := state.set("dns_servers", "192.0.2.53"); err != nil {
		t.Fatal(err)
	}
	if err := state.set("dns_backup", "off"); err != nil {
		t.Fatal(err)
	}
	applyPersistedRuntimeTuning(state)
	if got := connect.UserDnsServers().PlainIpv4; len(got) != 1 || got[0] != "192.0.2.53" {
		t.Errorf("servers: %v", got)
	}
	if connect.DohBackupEnabled() {
		t.Error("backups on, want the persisted off")
	}

	// set accepts either case, so either case must turn the backups off
	connect.SetDohBackupEnabled(true)
	if err := state.set("dns_backup", "OFF"); err != nil {
		t.Fatal(err)
	}
	applyPersistedRuntimeTuning(state)
	if connect.DohBackupEnabled() {
		t.Error("backups on, want the persisted OFF")
	}

	state.clear("dns_servers")
	state.clear("dns_backup")
	applyPersistedRuntimeTuning(state)
	if !connect.UserDnsServers().Empty() || !connect.DohBackupEnabled() {
		t.Error("cleared keys did not return to the defaults")
	}
}

func TestDohPlainFallbackMetric(t *testing.T) {
	if text := providerExtraMetrics(); !strings.Contains(text, "\nurnet_doh_plain_dns_fallback_total ") {
		t.Fatal("no urnet_doh_plain_dns_fallback_total")
	}
}

// A DoH url can carry an account id in its path. The log keeps the host only.
func TestControlLogValueHidesDohPaths(t *testing.T) {
	got := controlLogValue("dns_servers", "https://dns.example/abc123, 192.0.2.53,https://192.0.2.1/dns-query")
	if want := "https://dns.example/...,192.0.2.53,https://192.0.2.1/..."; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, value := range []string{"off", ""} {
		if got := controlLogValue("dns_servers", value); got != value {
			t.Errorf("%q became %q", value, got)
		}
	}
	// a value that is no url still must not show a path
	if got := controlLogValue("dns_servers", "https://dns.example/%zz/abc123,dns.example/abc123"); strings.Contains(got, "abc123") {
		t.Errorf("an entry that does not parse shows its path: %q", got)
	}
	if got := controlLogValue("node_name", "a/b"); got != "a/b" {
		t.Errorf("another key changed: %q", got)
	}
}

// The diag bundle's settings follow the same rule as the log.
func TestDiagSettingsTextHidesDohPaths(t *testing.T) {
	oldState := globalControlState
	t.Cleanup(func() { globalControlState = oldState })
	state := newControlState()
	globalControlState = state
	if err := state.set("dns_servers", "https://dns.example/acct7f3k2/box,192.0.2.53"); err != nil {
		t.Fatal(err)
	}
	got := diagSettingsText()
	if strings.Contains(got, "acct7f3k2") {
		t.Errorf("settings text shows the DoH path:\n%s", got)
	}
	if !strings.Contains(got, "dns_servers = https://dns.example/...,192.0.2.53") {
		t.Errorf("settings text lost the DNS servers:\n%s", got)
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()
	defer func() {
		os.Stdout = orig
		_ = r.Close()
	}()
	fn()
	_ = w.Close()
	os.Stdout = orig
	<-done
	return buf.String()
}

// Live set and clear over the control socket flip the backup DoH switch at once
// and persist the value.
func TestDnsBackupControlSetClearLive(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()
	t.Cleanup(func() { connect.SetDohBackupEnabled(true) })
	connect.SetDohBackupEnabled(true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startControlSocket(ctx, globalControlState)
	if err != nil {
		t.Fatalf("startControlSocket: %v", err)
	}
	defer cleanup()

	resp, err := dialControlSocket(controlRequest{Cmd: "set", Key: "dns_backup", Value: "off"})
	if err != nil || !resp.OK {
		t.Fatalf("set dns_backup off: resp=%+v err=%v", resp, err)
	}
	if connect.DohBackupEnabled() {
		t.Fatal("backups stayed on after live set dns_backup off")
	}

	getResp, err := dialControlSocket(controlRequest{Cmd: "get", Key: "dns_backup"})
	if err != nil || !getResp.OK || !getResp.Found || getResp.Value != "off" {
		t.Fatalf("get dns_backup: resp=%+v err=%v", getResp, err)
	}

	clearResp, err := dialControlSocket(controlRequest{Cmd: "clear", Key: "dns_backup"})
	if err != nil || !clearResp.OK {
		t.Fatalf("clear dns_backup: resp=%+v err=%v", clearResp, err)
	}
	if !connect.DohBackupEnabled() {
		t.Fatal("backups stayed off after live clear dns_backup")
	}
}

// A dns_backup off queued while stopped merges at startup and survives a reload.
func TestDnsBackupOffQueuedWhileStoppedSurvivesRestart(t *testing.T) {
	home := withTempHome(t)
	resetGlobalControlStateForTest()
	t.Cleanup(func() { connect.SetDohBackupEnabled(true) })
	connect.SetDohBackupEnabled(true)

	stateDir := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "pending_overrides.json"),
		[]byte(`[{"op":"set","key":"dns_backup","value":"off"}]`), 0o600); err != nil {
		t.Fatal(err)
	}

	state, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	mergePendingOverridesAtStartup(state)
	applyPersistedRuntimeTuning(state)
	if connect.DohBackupEnabled() {
		t.Fatal("queued dns_backup=off did not turn backups off at startup")
	}

	connect.SetDohBackupEnabled(true)
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("reload control state: %v", err)
	}
	applyPersistedRuntimeTuning(reloaded)
	if connect.DohBackupEnabled() {
		t.Fatal("persisted dns_backup=off did not survive restart")
	}
}

// One-shot commands honor saved, queued, claimed and cleared dns_backup values.
func TestDnsBackupCommandInitHonoursSetting(t *testing.T) {
	t.Cleanup(func() {
		connect.ResetTlsClientHelloGate()
		connect.SetUserDnsServers(connect.DnsServers{})
		connect.SetDohBackupEnabled(true)
	})

	t.Run("saved off", func(t *testing.T) {
		home := withTempHome(t)
		stateDir := filepath.Join(home, ".urnetwork")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "provider_state.json"),
			[]byte(`{"version":2,"values":{"dns_backup":"off"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		connect.SetDohBackupEnabled(true)
		initTlsHelloForCommand()
		if connect.DohBackupEnabled() {
			t.Fatal("saved dns_backup=off left backups on")
		}
	})

	t.Run("queued off", func(t *testing.T) {
		home := withTempHome(t)
		stateDir := filepath.Join(home, ".urnetwork")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "pending_overrides.json"),
			[]byte(`[{"op":"set","key":"dns_backup","value":"off"}]`), 0o600); err != nil {
			t.Fatal(err)
		}
		connect.SetDohBackupEnabled(true)
		initTlsHelloForCommand()
		if connect.DohBackupEnabled() {
			t.Fatal("queued dns_backup=off left backups on")
		}
	})

	t.Run("claimed off", func(t *testing.T) {
		home := withTempHome(t)
		stateDir := filepath.Join(home, ".urnetwork")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		claimPath := controlClaimPath(stateDir, 1, "00112233445566778899aabbccddeeff")
		if err := os.WriteFile(claimPath,
			[]byte(`[{"op":"set","key":"dns_backup","value":"off"}]`), 0o600); err != nil {
			t.Fatal(err)
		}
		connect.SetDohBackupEnabled(true)
		initTlsHelloForCommand()
		if connect.DohBackupEnabled() {
			t.Fatal("claimed dns_backup=off left backups on")
		}
	})

	t.Run("queued clear restores on", func(t *testing.T) {
		home := withTempHome(t)
		stateDir := filepath.Join(home, ".urnetwork")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "provider_state.json"),
			[]byte(`{"version":2,"values":{"dns_backup":"off"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "pending_overrides.json"),
			[]byte(`[{"op":"clear","key":"dns_backup"}]`), 0o600); err != nil {
			t.Fatal(err)
		}
		connect.SetDohBackupEnabled(false)
		initTlsHelloForCommand()
		if !connect.DohBackupEnabled() {
			t.Fatal("queued clear dns_backup did not restore backups on")
		}
	})
}

// A broken state file or queue warns instead of silently falling back, and a
// valid queued off still applies when only provider_state.json is unreadable.
func TestDnsBackupCommandInitWarnsWhenSettingUnreadable(t *testing.T) {
	t.Cleanup(func() {
		connect.ResetTlsClientHelloGate()
		connect.SetUserDnsServers(connect.DnsServers{})
		connect.SetDohBackupEnabled(true)
	})

	t.Run("broken state file warns and keeps default on", func(t *testing.T) {
		home := withTempHome(t)
		stateDir := filepath.Join(home, ".urnetwork")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "provider_state.json"), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		connect.SetDohBackupEnabled(false)
		out := captureStdout(t, initTlsHelloForCommand)
		if !strings.Contains(out, "dns_backup setting could not be read") {
			t.Fatalf("missing warning for unreadable provider_state.json: %q", out)
		}
		if !connect.DohBackupEnabled() {
			t.Fatal("unreadable state file with no queue must leave backups on")
		}
	})

	t.Run("broken state file still applies queued off and warns", func(t *testing.T) {
		home := withTempHome(t)
		stateDir := filepath.Join(home, ".urnetwork")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "provider_state.json"), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "pending_overrides.json"),
			[]byte(`[{"op":"set","key":"dns_backup","value":"off"}]`), 0o600); err != nil {
			t.Fatal(err)
		}
		connect.SetDohBackupEnabled(true)
		out := captureStdout(t, initTlsHelloForCommand)
		if !strings.Contains(out, "dns_backup setting could not be read") {
			t.Fatalf("missing warning for unreadable provider_state.json: %q", out)
		}
		if connect.DohBackupEnabled() {
			t.Fatal("queued dns_backup=off was ignored when provider_state.json was unreadable")
		}
	})

	t.Run("broken pending queue warns", func(t *testing.T) {
		home := withTempHome(t)
		stateDir := filepath.Join(home, ".urnetwork")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "pending_overrides.json"), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		connect.SetDohBackupEnabled(true)
		out := captureStdout(t, initTlsHelloForCommand)
		if !strings.Contains(out, "dns_backup setting could not be read") {
			t.Fatalf("missing warning for unreadable pending_overrides.json: %q", out)
		}
	})
}

// Replaying dns_backup off turns off all five backup DoH servers before the
// first lookup across Query, Forward and DohQuery on both address families.
func TestDnsBackupOffTurnsOffAllFiveBeforeFirstLookup(t *testing.T) {
	t.Cleanup(func() { connect.SetDohBackupEnabled(true) })
	state := newControlState()
	if err := state.set("dns_backup", "off"); err != nil {
		t.Fatal(err)
	}
	connect.SetDohBackupEnabled(true)
	applyPersistedRuntimeTuning(state)

	allBackups := []string{
		"223.5.5.5", "2400:3200::1",
		"1.12.12.12",
		"77.88.8.8", "2a02:6b8::feed:ff",
		"86.54.11.100", "2a13:1001::86:54:11:100",
		"94.140.14.140", "2a10:50c0::1:ff",
	}

	lookups := map[string]func(ctx context.Context, settings *connect.DohSettings, ipVersion int){
		"query": func(ctx context.Context, settings *connect.DohSettings, _ int) {
			cache := connect.NewDohCache(settings)
			defer cache.Close()
			cache.Query(ctx, "A", "own.example")
		},
		"forward": func(ctx context.Context, settings *connect.DohSettings, _ int) {
			cache := connect.NewDohCache(settings)
			defer cache.Close()
			cache.Forward(ctx, dnsmessage.TypeA, "own.example")
		},
		"one-shot": func(ctx context.Context, settings *connect.DohSettings, ipVersion int) {
			connect.DohQuery(ctx, ipVersion, "A", settings, "own.example")
		},
	}

	for name, lookup := range lookups {
		for _, ipVersion := range []int{4, 6} {
			t.Run(name+" v"+string(rune('0'+ipVersion)), func(t *testing.T) {
				var mu sync.Mutex
				var dialed []string
				settings := connect.DefaultDohSettings()
				settings.IpVersion = ipVersion
				settings.DohServerStagger = 0
				settings.DnsResolverSettings.EnableLocalDns = false
				settings.DnsResolverSettings.EnableRemoteDns = false
				settings.DialContextSettings = &connect.DialContextSettings{
					DialContext: func(_ context.Context, _ string, addr string) (net.Conn, error) {
						host, _, err := net.SplitHostPort(addr)
						if err == nil {
							if ip := net.ParseIP(host); ip != nil {
								mu.Lock()
								dialed = append(dialed, ip.String())
								mu.Unlock()
							}
						}
						return nil, net.ErrClosed
					},
				}
				lookup(context.Background(), settings, ipVersion)
				if len(dialed) == 0 {
					t.Fatal("no default DoH server was dialed")
				}
				for _, host := range dialed {
					if slices.Contains(allBackups, host) {
						t.Errorf("backup DoH server %s was dialed while dns_backup is off", host)
					}
				}
			})
		}
	}
}

// A dns_backup change persisted by the parent during hot swap pre-flight takes
// effect when the candidate reloads control state and replays runtime tuning.
func TestDnsBackupHotSwapTakeoverAppliesLive(t *testing.T) {
	withTempHome(t)
	resetGlobalControlStateForTest()
	t.Cleanup(func() { connect.SetDohBackupEnabled(true) })
	connect.SetDohBackupEnabled(true)

	parentState := newControlState()
	if err := parentState.set("dns_backup", "off"); err != nil {
		t.Fatal(err)
	}
	if err := parentState.persist(); err != nil {
		t.Fatal(err)
	}

	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	globalControlState.replaceAllWithMetaAndClaims(reloaded.values, reloaded.meta, reloaded.appliedClaims, reloaded.superseded, reloaded.supersededKeys)
	mergePendingOverridesAtStartup(globalControlState)
	applyPersistedRuntimeTuning(globalControlState)

	if connect.DohBackupEnabled() {
		t.Fatal("takeover reload did not apply parent's dns_backup=off")
	}
}
