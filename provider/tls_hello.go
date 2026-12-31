package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/urnetwork/connect"
)

// tlsHelloChromeEnv reports whether new connections present the Chrome tls
// client hello when the tls_hello control key has not been set. The default is
// chrome. URNETWORK_TLS_HELLO changes it at startup: go, off, 0, false or no
// keep Go's own hello, and chrome, on, 1, true or yes (or any other value)
// leave the default. This is only the startup default for the runtime gate: the
// tls_hello control key overrides it and can be changed without a restart (see
// resolveTlsHello).
func tlsHelloChromeEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("URNETWORK_TLS_HELLO"))) {
	case "go", "off", "0", "false", "no":
		return false
	}
	return true
}

// canonicalTlsHelloValue maps the spellings of the tls_hello setting to the
// stored on|off value: chrome and on present the Chrome hello, go and off
// present Go's own hello. urnet-tools does the same before it sends a value
// (internal/urnettools/control_client.go).
func canonicalTlsHelloValue(value string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "chrome", "on":
		return "on", true
	case "go", "off":
		return "off", true
	}
	return "", false
}

// resolveTlsHello is whether new connections should present the Chrome hello:
// the tls_hello control key when it has been set, otherwise
// URNETWORK_TLS_HELLO. A persisted off beats an environment that says on, and
// clearing the key hands the decision back to the environment, which is what
// a restart would use.
func resolveTlsHello(state *controlState) bool {
	if state != nil {
		if v, ok := state.get("tls_hello"); ok {
			// every ingest path (the socket, the pending file and a persisted
			// state file) can hold any spelling, so the stored value is read
			// through the same vocabulary. An unknown value follows the
			// environment, as an unset key does.
			if canonical, ok := canonicalTlsHelloValue(v); ok {
				return canonical == "on"
			}
		}
	}
	return tlsHelloChromeEnv()
}

// resolveTlsHelloName is resolveTlsHello as the control socket's on|off value,
// so an apply always logs and reports the hello that is in force rather than
// the raw spelling it arrived with.
func resolveTlsHelloName(state *controlState) string {
	return onOff(resolveTlsHello(state))
}

// initTlsHelloForCommand sets the hello gate for a provider command that does
// not go through provide(), such as auth, claim, claim-daemon and wallet. Their
// first dials to the platform would otherwise present Go's hello, because the
// library default is Go's and only provide() replays the setting. A stored
// value from the state file wins over the environment default, and a state file
// that cannot be read follows the environment default.
func initTlsHelloForCommand() {
	state, stateErr := loadControlState()
	if stateErr != nil {
		state = newControlState()
	}
	// a host with no state folder yet has no queue: nothing to warn about
	if err := replayPendingTlsHello(state); err != nil && !errors.Is(err, fs.ErrNotExist) {
		tlog("⚠️ [control] tls_hello queued overrides could not be read: %s\n", err)
	}
	connect.SetTlsClientHelloChrome(resolveTlsHello(state))
	// These commands resolve names too, so the DNS settings hold for them.
	_ = replayPendingKey(state, "dns_servers")
	if err := applyDnsServers(dnsServersValue(state)); err != nil {
		tlog("[control] failed to apply dns_servers: %s\n", err)
	}
	_ = replayPendingKey(state, connectionRegionKey)
	if err := applyConnectionRegion(connectionRegionValue(state)); err != nil {
		tlog("[control] failed to apply connection_region: %s\n", err)
	}
	if stateErr != nil {
		tlog("⚠️ [control] connection_region could not be read. If you had set one, this command may ask for the platform names in plain DNS.\n")
	}
	queueErr := replayPendingKey(state, "dns_backup")
	if errors.Is(queueErr, fs.ErrNotExist) {
		queueErr = nil
	}
	value := dnsBackupValue(state)
	if stateErr != nil || queueErr != nil {
		cause := ""
		switch {
		case stateErr != nil && queueErr != nil:
			cause = fmt.Sprintf("provider_state.json: %v, queued overrides: %v", stateErr, queueErr)
		case stateErr != nil:
			cause = fmt.Sprintf("provider_state.json: %v", stateErr)
		default:
			cause = fmt.Sprintf("queued overrides: %v", queueErr)
		}
		tlog("⚠️ [control] dns_backup setting could not be read: %s, in force: %s\n", cause, value)
	}
	connect.SetDohBackupEnabled(dnsBackupEnabledValue(value))
}

// replayPendingTlsHello applies the tls_hello ops that urnet-tools queued while
// no provider was running (pending_overrides.json) to the in-memory state, so
// a `set tls-hello go` made on a stopped or fresh node holds for auth and claim
// too. It reads the file and leaves it in place: provide() still merges and
// removes it later.
func replayPendingTlsHello(state *controlState) error {
	return replayPendingKey(state, "tls_hello")
}

// replayPendingKey is replayPendingTlsHello for any key. A read error in the
// middle of the plan is returned so a caller can warn that the setting fell
// back to its default.
func replayPendingKey(state *controlState, key string) error {
	if state == nil {
		return nil
	}
	path, err := pendingOverridesPath()
	if err != nil {
		return err
	}
	snap := state.snapshotValues()
	plan := planControlOverlay(filepath.Dir(path), snap.claims)
	overlay := controlOverlayValues(snap.values, plan, snap.superseded, snap.supersededKeys)
	if value, ok := overlay[key]; ok {
		if stored, exists := snap.values[key]; !exists || stored != value {
			_ = state.setWithValue(key, value, SourcePending)
		}
		return plan.StopErr
	}
	if _, exists := snap.values[key]; exists {
		state.clear(key)
	}
	return plan.StopErr
}
