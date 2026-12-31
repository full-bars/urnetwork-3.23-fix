package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/urnetwork/connect"
)

// The connection_region key is the country the operator says this machine
// connects from (`urnet-tools set connection-region <code>`). It is stored only
// on this machine and is never sent. With a region, the platform's names are
// looked up over DNS over HTTPS only, the region's servers first. There is no
// plain DNS fallback. It does not hide
// the provider: the local network still sees the platform's address, and the
// name in the TLS handshake unless ECH is used.
const connectionRegionKey = "connection_region"

// unknownRegion stands for a stored setting that cannot be read. The operator
// may have picked a region, so platform names use encrypted DNS only, with the
// default servers, until the operator sets the key again. It is kept in the
// state like a value, so a later write of another key does not lose it.
const unknownRegion = "unknown"

func connectionRegionValue(state *controlState) string {
	if v, ok := state.get(connectionRegionKey); ok {
		if strings.TrimSpace(v) == "" {
			return unknownRegion
		}
		return v
	}
	return "off"
}

// regionCode is the country of a setting value, "" for off. A value this build
// does not know, such as one a newer build stored, is unknownRegion.
func regionCode(value string) string {
	code, err := connect.ParseIngressCountryCode(value)
	if err != nil {
		return unknownRegion
	}
	return code
}

// queuedValueUnknown reports whether the queue in dir may hold a value of key
// that cannot be read. A file the merge plans past holds no value.
func queuedValueUnknown(state *controlState, dir string, key string) error {
	snap := state.snapshotValues()
	plan := planControlOverlay(dir, snap.claims)
	var unknown error
	for _, batch := range plan.Batches {
		if batch.Landed {
			continue
		}
		for i, op := range batch.Ops {
			if op.Key != key || batch.Claim != nil && (controlSupersededSeen(snap.superseded, *batch.Claim, i) ||
				controlKeySupersededSeen(snap.supersededKeys, *batch.Claim, op.Key)) {
				continue
			}
			unknown = nil
			if validateQueuedControlOp(op) != nil || op.Op == "set" && strings.TrimSpace(op.Value) == "" {
				unknown = errors.New("a queued " + key + " value is not valid")
			}
		}
	}
	if plan.StopErr != nil && !errors.Is(plan.StopErr, os.ErrNotExist) {
		unknown = plan.StopErr
	}
	return unknown
}

// storedConnectionRegion is the region that the files in dir ask for. It
// changes nothing. It is what a process follows that does not own the setting.
func storedConnectionRegion(dir string) string {
	code := unknownRegion
	if dir == "" {
		return code
	}
	for range 2 {
		state, err := loadControlStateFrom(filepath.Join(dir, "provider_state.json"))
		if err != nil {
			state = newControlState()
			state.setWithValue(connectionRegionKey, unknownRegion, SourceDefault)
		}
		unknown := queuedValueUnknown(state, dir, connectionRegionKey)
		replayPendingKeyFrom(state, connectionRegionKey, dir)
		code = regionCode(connectionRegionValue(state))
		if code == "" && unknown != nil {
			code = unknownRegion
		}
		if code != unknownRegion {
			break
		}
		// the owner of the files may be merging its queue, so read once more
	}
	return code
}

// connectionDoubt is what a start could not read. It is taken before the merge
// consumes the queue and settled after it.
type connectionDoubt struct {
	region, recovery error
}

// readConnectionDoubt is called with the error of loading the state file. A
// damaged file makes the region unknown before the merge, so a queued value,
// which is newer, still replaces it.
func readConnectionDoubt(state *controlState, loadErr error) connectionDoubt {
	dir := mustStateDir()
	doubt := connectionDoubt{
		region:   queuedValueUnknown(state, dir, connectionRegionKey),
		recovery: queuedValueUnknown(state, dir, connectionRecoveryKey),
	}
	if loadErr != nil {
		if regionCode(connectionRegionValue(state)) == "" {
			state.setWithValue(connectionRegionKey, unknownRegion, SourceDefault)
		}
		// a permission that cannot be read again is not a permission
		state.clear(connectionRecoveryKey)
	}
	return doubt
}

// settle keeps an unreadable queued value from turning into off, and an
// unreadable queued withdrawal from leaving the permission on. owner is false in
// a hot swap candidate before the takeover: the parent still writes the file.
func (d connectionDoubt) settle(state *controlState, owner bool) {
	changed := false
	if d.region != nil && regionCode(connectionRegionValue(state)) == "" {
		state.setWithValue(connectionRegionKey, unknownRegion, SourceDefault)
		changed = true
	}
	if d.recovery != nil && connectionRecoveryValue(state) == "on" {
		state.setWithValue(connectionRecoveryKey, "off", SourceDefault)
		tlog("⚠️ [control] connection_recovery: a queued change could not be read (%v), so it is off now.\n", d.recovery)
		changed = true
	}
	if changed && owner {
		// the merge moved the queued value away, so the next start needs this
		if err := state.persist(); err != nil {
			tlog("[control] failed to persist the connection settings: %s\n", err)
		}
	}
}

// The region this process uses. appliedRegion is the last applied value.
// followStoredRegion is set while the files are the truth: in a standalone
// daemon, in the operator supervisor, and on both sides of a takeover until
// one process owns the control socket.
var (
	appliedRegion      atomic.Pointer[string]
	followStoredRegion atomic.Bool
)

func currentConnectionRegion() string {
	code := ""
	if followStoredRegion.Load() {
		code = storedConnectionRegion(mustStateDir())
	} else if applied := appliedRegion.Load(); applied != nil {
		code = *applied
	}
	if code == "" {
		// An operator child has its own settings. The region set on the base
		// install protects it too.
		if base, ok := providerOperatorParentStateDir(mustStateDir()); ok {
			code = storedConnectionRegion(base)
		}
	}
	return code
}

// updateConnectionRegion puts the region in force.
func updateConnectionRegion() {
	_, child := providerOperatorParentStateDir(mustStateDir())
	if child || followStoredRegion.Load() {
		connect.SetIngressSource(currentConnectionRegion)
		connect.IngressCountryCode()
		return
	}
	connect.SetIngressSource(nil)
	setConnectionRegion(currentConnectionRegion())
}

func setConnectionRegion(code string) {
	if code == unknownRegion {
		connect.RequireEncryptedPlatformDNS()
		return
	}
	connect.SetIngressCountryCode(code)
}

// useStoredConnectionRegion follows the files from now on.
func useStoredConnectionRegion() {
	followStoredRegion.Store(true)
	updateConnectionRegion()
}

// setHandoff marks this process as retiring, or as the owner of the settings
// again. A retiring provider still serves its connections, and the successor
// may take a new region meanwhile, so it reads the region from the files. Its
// recovery permission ends, because a withdrawal can no longer reach it.
// Accepted changes finish first. A command that was still being read cannot
// change these two keys later.
func (s *controlState) setHandoff(retiring bool) {
	release := s.holdMutations()
	defer release()
	s.handoff = retiring
	applyConnectionPolicy(s, retiring)
}

// refusesInHandoff reports whether a change of key would be lost here. Losing
// one of these two would break a promise about what is revealed.
func (s *controlState) refusesInHandoff(key string) bool {
	return s.handoff && (key == connectionRegionKey || key == connectionRecoveryKey)
}

// applyConnectionPolicy replays both connection settings. shared is true while
// another provider process may own them.
func applyConnectionPolicy(state *controlState, shared bool) {
	if shared {
		globalConnectionRecovery.SetEnabled(false)
		useStoredConnectionRegion()
		return
	}
	followStoredRegion.Store(false)
	applyConnectionRegion(connectionRegionValue(state))
	applyConnectionRecovery(connectionRecoveryValue(state))
}

// applyConnectionRegion takes a setting value. The log does not name the
// country: the log goes into diag bundles.
func applyConnectionRegion(value string) {
	previous := connect.IngressCountryCode()
	code := regionCode(value)
	appliedRegion.Store(&code)
	updateConnectionRegion()
	current := connect.IngressCountryCode()
	if current == previous {
		return
	}
	switch current {
	case "":
		tlog("⚙️ [control] applied connection_region: off\n")
	case unknownRegion:
		tlog("⚠️ [control] connection_region cannot be read, so platform names use encrypted DNS only. Set it again: urnet-tools set connection-region <code>|off. If this message returns, check provider_state.json and pending_overrides.json.\n")
	default:
		tlog("⚙️ [control] applied connection_region: set. Platform names now use DNS over HTTPS only, with no plain DNS. This does not hide the provider.\n")
	}
	if current != "" {
		warnIgnoredDnsServers(connect.UserDnsServers())
	}
}

// warnIgnoredDnsServers says which of the operator's own servers a region does
// not use. It gives counts only, because an entry can carry an account id.
func warnIgnoredDnsServers(servers connect.DnsServers) {
	if connect.IngressCountryCode() == "" {
		return
	}
	if plain, named := connect.IgnoredRegionDnsServers(servers); 0 < plain+named {
		tlog("⚠️ [control] dns_servers: with a connection region set, %d plain DNS address(es) and %d DoH url(s) with a host name are ignored for platform names. Use a DoH url with an IP address, such as https://<ip>/dns-query\n", plain, named)
	}
}
