package main

import (
	"os"
	"strings"

	"github.com/urnetwork/connect"
)

// providerAltUrlEnabled reports whether the provider uses the alt service: the
// platform transports send their fallback carriers to it, and the api requests
// have two more routes through it. It is on unless URNETWORK_ALT is off, 0,
// false or no. The variable is an escape hatch: a carrier has one destination,
// so with alt set a carrier does not fall back to the platform host if alt is
// unreachable. An api request tries alt beside its other routes.
func providerAltUrlEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("URNETWORK_ALT"))) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// applyProviderAltUrl points the H3, H3 over dns and dns pump carriers of a
// platform transport at the alt service of the platform's space (EXTENDER.md
// L3, L4). Alt serves H3 on udp 443 and the dns carrier on udp 53 and 4053,
// and presents the platform's own names, so the sni and the authentication
// stay the platform's. H1 always keeps the platform url.
//
// The setting only matters to a carrier that runs. The h3 mode decides which
// identities run carriers (platformTransportSettingsFor), so an identity with
// the h3 mode off, or a proxied identity that is not admitted, never reads it.
// A connect url with no `connect` service label, such as a test host or an ip
// literal, derives no alt url and leaves the carriers on the platform host.
func applyProviderAltUrl(settings *connect.PlatformTransportSettings, connectUrl string) {
	if settings == nil || !providerAltUrlEnabled() {
		return
	}
	settings.AltUrl = connect.AltUrlFromPlatformUrl(connectUrl)
	if settings.AltUrl != "" {
		// the default pump host is a name of its own, which keeps the dns pump
		// carrier off alt. An empty one derives the pump host from the alt url
		// (L3), as the upstream client does where it sets the alt url.
		settings.DnsPumpHost = ""
	}
}

// applyProviderApiAltUrl gives a strategy's api requests the alt service of the
// api url's space: alt H3 on udp 443, and alt whodis on udp 53 and 4053. Each
// request keeps its own host name as the sni. A strategy whose egress is a
// proxy builds no alt dialer whatever this sets, and a url with no `api` or
// `connect` service label derives none. URNETWORK_ALT turns it off.
func applyProviderApiAltUrl(settings *connect.ClientStrategySettings, apiUrl string) {
	if settings == nil || !providerAltUrlEnabled() {
		return
	}
	if altUrl := connect.AltUrlFromPlatformUrl(apiUrl); altUrl != "" {
		settings.AltUrl = altUrl
	}
}

// providerPlatformTransportSettings is the platform transport settings of an
// identity as the provider runs it: the h3 mode policy of
// platformTransportSettingsFor, and the alt url of applyProviderAltUrl.
func providerPlatformTransportSettings(proxySettings *connect.ProxySettings, isNative bool, connectUrl string, slotUdp *proxySlotUdp) *connect.PlatformTransportSettings {
	settings := platformTransportSettingsFor(proxySettings, isNative, slotUdp)
	applyProviderAltUrl(settings, connectUrl)
	return settings
}
