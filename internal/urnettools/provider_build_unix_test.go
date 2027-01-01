//go:build unix

package urnettools

import (
	"runtime/debug"
	"testing"
)

// The tools share the module of the provider. Root keeps its own urnet-tools,
// and an account can start that file under the provider's name.
func TestToolsAreNotProviderBuilds(t *testing.T) {
	for _, tc := range []struct {
		main, pkg string
		want      bool
	}{
		{"github.com/urnetwork/connect", "github.com/urnetwork/connect/provider", true},
		{"github.com/urnetwork/connect", "github.com/urnetwork/connect/cmd/urnet-tools", false},
		{"github.com/urnetwork/connect", "github.com/urnetwork/connect/cmd/urnet-docker", false},
		{"github.com/other/tool", "github.com/other/tool", false},
	} {
		info := &debug.BuildInfo{Path: tc.pkg, Main: debug.Module{Path: tc.main}}
		if got := providerBuildInfo(info); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.pkg, got, tc.want)
		}
	}
}
