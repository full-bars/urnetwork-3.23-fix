package main

import (
	"strings"

	"github.com/urnetwork/connect"
)

// The connection_recovery key is the operator's permission to reach the
// platform's api through an extender when the direct connection fails
// (`urnet-tools set connection-recovery on`). It is off by default, with or
// without a connection region, because a relay learns this host's address and
// that it contacts the platform. Turning it off ends the requests in flight.
//
// It covers api requests only. The connection that carries traffic, the
// extender activation and the proxy slots never use it.
const connectionRecoveryKey = "connection_recovery"

var globalConnectionRecovery = connect.NewExtenderFallback(func() *connect.ExtenderDirectory {
	return globalExtenderManager.platformDirectory()
})

func connectionRecoveryValue(state *controlState) string {
	if v, ok := state.get(connectionRecoveryKey); ok && strings.EqualFold(strings.TrimSpace(v), "on") {
		return "on"
	}
	return "off"
}

func applyConnectionRecovery(value string) {
	enabled := strings.EqualFold(strings.TrimSpace(value), "on")
	if previous := globalConnectionRecovery.SetEnabled(enabled); previous == enabled {
		return
	}
	if enabled {
		tlog("⚙️ [control] applied connection_recovery: on. When the direct connection fails, sign-in and API requests may go through a relay. The relay sees this machine's public address and that it contacts the platform.\n")
	} else {
		tlog("⚙️ [control] applied connection_recovery: off. API requests use the direct connection only.\n")
	}
}
