package urnettools

import (
	"testing"

	"github.com/urnetwork/connect"
)

func TestUseAltApiRouteFollowsTheEnvironment(t *testing.T) {
	for _, env := range []struct{ value, want string }{
		{"", "https://alt.bringyour.com"},
		{"off", ""},
		{" No ", ""},
	} {
		t.Setenv("URNETWORK_ALT", env.value)
		settings := connect.DefaultClientStrategySettings()
		useAltApiRoute(settings, "https://api.bringyour.com")
		if settings.AltUrl != env.want {
			t.Fatalf("URNETWORK_ALT=%q: alt url %q, want %q", env.value, settings.AltUrl, env.want)
		}
	}
}
