package main

import (
	"fmt"
	"io"
	"path/filepath"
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
	// While two processes share the settings, a withdrawal may not reach this
	// one, so nothing turns it on. The owner of the socket applies it.
	enabled := strings.EqualFold(strings.TrimSpace(value), "on") && !followStoredRegion.Load()
	if previous := globalConnectionRecovery.SetEnabled(enabled); previous == enabled {
		return
	}
	if enabled {
		tlog("⚙️ [control] applied connection_recovery: on. When the direct connection fails, sign-in and API requests may go through a relay. The relay sees this machine's public address and that it contacts the platform.\n")
		if relays, ok := knownRelays(); ok && relays == 0 {
			tlog("⚠️ [control] connection_recovery: no relay is known yet, so it cannot help now. The provider learns relays while it is online, or from a list you trust: urnet-tools set extender-seed-mirrors <url>. The list service sees your public address and the request.\n")
		}
	} else {
		tlog("⚙️ [control] applied connection_recovery: off. API requests use the direct connection only.\n")
	}
}

// knownRelays counts the relays a request could use now. ok is false when that
// is not known: recovery is off, or the provider is still starting.
func knownRelays() (relays int, ok bool) {
	if !globalConnectionRecovery.Enabled() {
		return 0, false
	}
	directory := globalExtenderManager.platformDirectory()
	if directory == nil {
		return 0, false
	}
	return directory.UsableCount(0), true
}

// warnOperatorChildRecovery tells the operator of --all-operators that the
// permission on the base install does not reach the operators' providers. Each
// operator is another platform, so each needs its own yes. A region does reach
// them, because it only restricts what they send.
func warnOperatorChildRecovery(base string, out io.Writer) {
	state, err := loadControlStateFrom(filepath.Join(base, "provider_state.json"))
	if err != nil {
		return
	}
	replayPendingKeyFrom(state, connectionRecoveryKey, base)
	if connectionRecoveryValue(state) == "on" {
		fmt.Fprintf(out, "provide --all-operators: connection-recovery is on here, but it does not reach the operators' providers. To allow a relay for one operator: urnet-tools set connection-recovery on --state-dir %s\n",
			filepath.Join(operatorDirectory(base, "<domain>"), operatorStateSubdirectory))
	}
}
