package main

import "github.com/urnetwork/connect"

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
	return settings
}
