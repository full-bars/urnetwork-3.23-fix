package urnettools

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/urnetwork/connect"
)

// The commands that send the network token check the platform first when the
// provider's stored platform_auth is on.
func TestPlatformAuthOnHoldsForTokenCommands(t *testing.T) {
	const apiUrl = "https://api.bringyour.com"
	stored := func(value string) string {
		return `{"version":2,"values":{"platform_auth":"` + value + `"}}`
	}
	for _, c := range []struct {
		name   string
		env    string
		state  string
		queued string
		url    string
		on     bool
	}{
		{name: "nothing set"},
		{name: "stored on", state: stored("on"), on: true},
		{name: "stored default over env on", env: "on", state: stored("default")},
		{name: "stored off", state: stored("off")},
		{name: "env on", env: "on", on: true},
		{name: "queued on", queued: `[{"op":"set","key":"platform_auth","value":"on"}]`, on: true},
		{name: "queued clear", state: stored("on"), queued: `[{"op":"clear","key":"platform_auth"}]`},
		{name: "custom platform", state: stored("on"), url: "https://api.operator.example"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("URNETWORK_PLATFORM_AUTH", c.env)
			dir := t.TempDir()
			for name, data := range map[string]string{"provider_state.json": c.state, pendingOverridesFile: c.queued} {
				if data != "" {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			url := c.url
			if url == "" {
				url = apiUrl
			}
			host := "api.bringyour.com"
			if c.url != "" {
				host = "api.operator.example"
			}
			strategies := map[string]*connect.ClientStrategy{
				"sn status":    newSnStatusStrategy(url, dir),
				"proxy doctor": proxyDoctorPlatformNewStrategy(context.Background(), url, dir),
			}
			for command, strategy := range strategies {
				if got := strategy.PlatformAuthPolicy().Refuses(host); got != c.on {
					t.Errorf("%s refuses = %t, want %t", command, got, c.on)
				}
				strategy.Close()
			}
		})
	}
}
