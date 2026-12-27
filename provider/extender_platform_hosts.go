package main

import (
	"context"

	"github.com/urnetwork/connect"
)

// The platform's own api hosts, whose authenticated Date corrects the clock a
// camouflaged extender hello is sealed with (EXTENDER-UPDATE2 §3.2), as
// upstream's sdk and connectctl name them. A host with a clock outside the
// server's window could otherwise not be authenticated before it has read any
// extender's time.
func setPlatformApiHosts(settings *connect.ClientStrategySettings, apiUrl string) {
	settings.PlatformApiHosts = connect.PlatformApiHostNames(
		apiUrl,
		familyServiceUrl(apiUrl, 4),
		familyServiceUrl(apiUrl, 6),
	)
}

// The default strategy settings of a provider strategy that reaches apiUrl.
func providerClientStrategySettings(apiUrl string) *connect.ClientStrategySettings {
	settings := connect.DefaultClientStrategySettings()
	setPlatformApiHosts(settings, apiUrl)
	settings.SetPlatformNames(apiUrl)
	return settings
}

// newProviderPlatformStrategy is the strategy of the provider's own requests to
// the platform from this host, without a proxy. With a connection region it
// looks the platform names up over DoH. In the running provider it also reaches
// the platform through an extender when a direct connection fails.
//
// It is for API requests only. The platform transports keep their direct path,
// so the platform always sees the address this provider's traffic leaves from.
func newProviderPlatformStrategy(ctx context.Context, apiUrl string) *connect.ClientStrategy {
	return connect.NewClientStrategy(ctx, providerPlatformApiSettings(apiUrl, globalExtenderManager.platformDirectory()))
}

// newProviderDirectPlatformStrategy is newProviderPlatformStrategy with the
// operator's private extender override attached, for the direct slot and the
// token refresh. An invalid override is an error, so the caller fails closed.
func newProviderDirectPlatformStrategy(ctx context.Context, apiUrl string) (*connect.ClientStrategy, error) {
	return newProviderClientStrategy(ctx, providerPlatformApiSettings(apiUrl, globalExtenderManager.platformDirectory()))
}

func providerPlatformApiSettings(apiUrl string, directory *connect.ExtenderDirectory) *connect.ClientStrategySettings {
	settings := providerClientStrategySettings(apiUrl)
	settings.SetExtenderDirectoryFallback(directory)
	return settings
}
