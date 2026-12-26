package urnettools

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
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
	newSnStatusAPI = func(context.Context, string, string) snStatusAPI {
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
	proxyDoctorPlatformNewStrategy = func(ctx context.Context) *connect.ClientStrategy {
		seen = true
		if connect.DohBackupEnabled() {
			t.Error("proxy doctor built its strategy with backups on while dns_backup is off")
		}
		return origNewStrategy(ctx)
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
