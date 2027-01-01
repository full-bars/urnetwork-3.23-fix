package urnettools

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/urnetwork/connect"
)

// The commands here that send the network token follow platform_auth on, so
// the token is not sent to a server that does not prove itself
// (PLATFORM-AUTH.md). In default mode they check nothing: only the running
// provider counts and warns.

// storedPlatformAuth is the setting in force for the provider of stateDir: the
// stored or queued platform_auth key, otherwise URNETWORK_PLATFORM_AUTH of
// this command's own environment. A value set only in the provider service's
// environment is not seen.
func storedPlatformAuth(stateDir string) string {
	value := readPersistedControlKey(filepath.Join(stateDir, providerStateFile), "platform_auth")
	if data, err := readStateFileNoFollow(stateDir, pendingOverridesFile); err == nil {
		var ops []pendingOp
		if json.Unmarshal(data, &ops) == nil {
			for _, op := range ops {
				if op.Key != "platform_auth" {
					continue
				}
				switch op.Op {
				case "set":
					value = op.Value
				case "clear":
					value = ""
				}
			}
		}
	}
	if value == "" {
		value = os.Getenv("URNETWORK_PLATFORM_AUTH")
	}
	return strings.ToLower(strings.TrimSpace(value))
}

// usePlatformAuth makes the strategies built from settings refuse an unproven
// platform server when the provider's platform_auth is on. Otherwise settings
// is left as it is.
func usePlatformAuth(settings *connect.ClientStrategySettings, apiUrl string, stateDir string) {
	if storedPlatformAuth(stateDir) != "on" {
		return
	}
	parsedUrl, err := url.Parse(apiUrl)
	if err != nil || !connect.PlatformAuthPinnedHost(parsedUrl.Hostname()) {
		return
	}
	roots, err := connect.DefaultPlatformAuthRoots()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: platform_auth is on, but the pinned roots did not parse, so nothing is checked: %s\n", err)
		return
	}
	policy := connect.NewPlatformAuthPolicy(roots, []string{parsedUrl.Hostname()}, nil, ToolVersion, connect.DefaultPlatformAuthSettings())
	policy.SetMode(connect.PlatformAuthModeEnforce)
	policy.SetPostQuantum(true)
	settings.PlatformAuthPolicy = policy
}
