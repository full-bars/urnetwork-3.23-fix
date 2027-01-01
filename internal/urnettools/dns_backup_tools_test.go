package urnettools

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
)

// sn-status builds its own connect strategy outside a provider, so it has to
// apply the provider's dns_backup setting before that strategy asks a backup
// DoH server anything.
func TestFetchSnStatusHonorsDnsBackupOff(t *testing.T) {
	dir := coldkeyStatusDir(t)
	if err := os.WriteFile(filepath.Join(dir, "provider_state.json"),
		[]byte(`{"version":2,"values":{"dns_backup":"off"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	origAPI := newSnStatusAPI
	t.Cleanup(func() {
		newSnStatusAPI = origAPI
		connect.SetDohBackupEnabled(true)
	})
	seen := false
	newSnStatusAPI = func(context.Context, string, string, string) snStatusAPI {
		seen = true
		if connect.DohBackupEnabled() {
			t.Error("sn-status built its strategy with backups on while dns_backup is off")
		}
		return coldkeyStatusMock()
	}
	connect.SetDohBackupEnabled(true)
	info, err := FetchSnStatus(Provider{Unit: "test.service", StateDir: dir})
	if err != nil {
		t.Fatalf("FetchSnStatus: %v", err)
	}
	if info == nil {
		t.Fatal("FetchSnStatus returned no info")
	}
	if !seen {
		t.Fatal("sn-status test never reached the API seam; the setting was not applied before strategy build")
	}
}

// Proxy doctor builds its own connect strategy outside a provider, so it has
// to apply the provider's dns_backup setting before that strategy asks a
// backup DoH server anything.
func TestProxyDoctorPlatformHonorsDnsBackupOff(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	if err := os.WriteFile(filepath.Join(f.stateDir, "provider_state.json"),
		[]byte(`{"version":2,"values":{"dns_backup":"off"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	writePlatformState(t, f.stateDir, "", map[string]map[string]any{
		"198.51.100.10:1080": platformProxyEntry(1, "up", "file"),
	})
	writePlatformTraffic(t, f.stateDir, f.clock.Now(), []platformTrafficRow{{1, "198.51.100.10:1080", "0 B / 0 B"}})
	const clientID = "10000000-0000-0000-0000-000000000001"
	writePlatformClientStore(t, f.stateDir, map[string]map[string]any{
		"198.51.100.10:1080": platformStoreEntry(clientID, testPlatformNetworkID),
	})
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(1, false, 1, 0, 0),
		func(client string, _ int, w http.ResponseWriter, _ *http.Request) {
			writePlatformJSON(w, http.StatusOK, platformStatusBody(client, "none", platformAdmissionPass(), platformAppearances(0)))
		})
	f.useServer(srv)

	origNewStrategy := proxyDoctorPlatformNewStrategy
	t.Cleanup(func() {
		proxyDoctorPlatformNewStrategy = origNewStrategy
		connect.SetDohBackupEnabled(true)
	})
	seen := false
	proxyDoctorPlatformNewStrategy = func(ctx context.Context, apiURL string, stateDir string) *connect.ClientStrategy {
		seen = true
		if connect.DohBackupEnabled() {
			t.Error("proxy doctor built its strategy with backups on while dns_backup is off")
		}
		return origNewStrategy(ctx, apiURL, stateDir)
	}
	connect.SetDohBackupEnabled(true)
	out, err := f.run()
	if err != nil {
		t.Fatalf("proxy doctor failed: %v", err)
	}
	if !seen {
		t.Fatalf("proxy doctor never built a strategy; test did not reach the fix:\n%s", out)
	}
}

// Queuing dns-backup off on a stopped provider writes a set op, never a clear.
func TestDnsBackupQueuedSetOffWritesSetOp(t *testing.T) {
	dir := t.TempDir()
	_, _, err := applyControlOverride(Provider{StateDir: dir}, "set", "dns_backup", "off", false)
	if err != nil {
		t.Fatalf("applyControlOverride: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "pending_overrides.json"))
	if err != nil {
		t.Fatalf("read pending_overrides.json: %v", err)
	}
	var ops []pendingOp
	if err := json.Unmarshal(data, &ops); err != nil {
		t.Fatalf("parse pending_overrides.json: %v", err)
	}
	if len(ops) != 1 || ops[0].Op != "set" || ops[0].Key != "dns_backup" || ops[0].Value != "off" {
		t.Fatalf("queued ops = %+v, want one set dns_backup=off", ops)
	}
}

// When the saved setting cannot be read, sn-status keeps the default on and
// warns in info.Error instead of silently ignoring the error.
func TestFetchSnStatusWarnsWhenDnsBackupSettingUnreadable(t *testing.T) {
	dir := coldkeyStatusDir(t)
	if err := os.WriteFile(filepath.Join(dir, "provider_state.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	origAPI := newSnStatusAPI
	t.Cleanup(func() {
		newSnStatusAPI = origAPI
		connect.SetDohBackupEnabled(true)
	})
	newSnStatusAPI = func(context.Context, string, string, string) snStatusAPI {
		if !connect.DohBackupEnabled() {
			t.Error("sn-status turned backups off while dns_backup could not be read")
		}
		return coldkeyStatusMock()
	}
	connect.SetDohBackupEnabled(true)
	info, err := FetchSnStatus(Provider{Unit: "test.service", StateDir: dir})
	if err != nil {
		t.Fatalf("FetchSnStatus: %v", err)
	}
	if info == nil {
		t.Fatal("FetchSnStatus returned no info")
	}
	if !strings.Contains(info.Error, "dns_backup setting could not be read") {
		t.Fatalf("warning missing from info.Error: %q", info.Error)
	}
}

// When the saved setting cannot be read, proxy doctor keeps the default on and
// reports a warning instead of silently ignoring the error.
func TestProxyDoctorPlatformWarnsWhenDnsBackupSettingUnreadable(t *testing.T) {
	f := newDoctorPlatformFixture(t, true)
	if err := os.WriteFile(filepath.Join(f.stateDir, "provider_state.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	writePlatformState(t, f.stateDir, "", map[string]map[string]any{
		"198.51.100.10:1080": platformProxyEntry(1, "up", "file"),
	})
	writePlatformTraffic(t, f.stateDir, f.clock.Now(), []platformTrafficRow{{1, "198.51.100.10:1080", "0 B / 0 B"}})
	const clientID = "10000000-0000-0000-0000-000000000001"
	writePlatformClientStore(t, f.stateDir, map[string]map[string]any{
		"198.51.100.10:1080": platformStoreEntry(clientID, testPlatformNetworkID),
	})
	srv := newPlatformTestServer(t, f.token, platformServeGeneral(1, false, 1, 0, 0),
		func(client string, _ int, w http.ResponseWriter, _ *http.Request) {
			writePlatformJSON(w, http.StatusOK, platformStatusBody(client, "none", platformAdmissionPass(), platformAppearances(0)))
		})
	f.useServer(srv)

	origNewStrategy := proxyDoctorPlatformNewStrategy
	t.Cleanup(func() {
		proxyDoctorPlatformNewStrategy = origNewStrategy
		connect.SetDohBackupEnabled(true)
	})
	seen := false
	proxyDoctorPlatformNewStrategy = func(ctx context.Context, apiURL string, stateDir string) *connect.ClientStrategy {
		seen = true
		if !connect.DohBackupEnabled() {
			t.Error("proxy doctor turned backups off while dns_backup could not be read")
		}
		return origNewStrategy(ctx, apiURL, stateDir)
	}
	connect.SetDohBackupEnabled(true)
	out, err := f.run()
	doctorWantExit(t, err, 2)
	if !seen {
		t.Fatalf("proxy doctor never built a strategy; test did not reach the warning:\n%s", out)
	}
	if !strings.Contains(out, "warning: dns_backup setting could not be read") {
		t.Fatalf("warning missing from proxy doctor output:\n%s", out)
	}
}
