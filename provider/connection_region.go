package main

import (
	"bytes"
	"errors"
	"math"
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

// A malformed claim cannot be applied, but it may still contain a
// selection or withdrawal. Leave unrelated damaged batches alone. The newest
// file that speaks for key decides, so a later valid op replaces an older
// unreadable file and an older op does not hide a newer one.
func queuedValueUnknown(snap controlValuesSnapshot, plan controlOverlayPlan, dir, key string) error {
	var unknown error
	var unknownSeq uint64
	mark := func(err error, seq uint64) {
		if unknown == nil || seq >= unknownSeq {
			unknown = err
			unknownSeq = seq
		}
	}
	check := func(name string) {
		data, err := readRegularControlFile(filepath.Join(dir, name))
		if err != nil || bytes.Contains(data, []byte(key)) || bytes.Contains(data, []byte(`\u`)) {
			// a name with no sequence has no order in the queue
			seq, ok := claimedNameSeq(name)
			if !ok {
				seq = math.MaxUint64
			}
			mark(errors.New("cannot read claimed "+key), seq)
		}
	}
	for _, skipped := range plan.Skipped {
		check(filepath.Base(skipped.Path))
	}
	for _, name := range plan.Invalid {
		check(name)
	}
	for _, batch := range plan.Batches {
		if batch.Landed {
			continue
		}
		seq := uint64(math.MaxUint64)
		if batch.Claim != nil {
			seq = batch.Claim.Seq
		}
		for i, op := range batch.Ops {
			if op.Key != key || batch.Claim != nil && (controlSupersededSeen(snap.superseded, *batch.Claim, i) ||
				controlKeySupersededSeen(snap.supersededKeys, *batch.Claim, op.Key)) {
				continue
			}
			if unknown != nil && seq < unknownSeq {
				continue
			}
			unknown = nil
			if validateQueuedControlOp(op) != nil || op.Op == "set" && strings.TrimSpace(op.Value) == "" {
				mark(errors.New("a queued "+key+" value is not valid"), seq)
			}
		}
	}
	if plan.StopErr != nil && !(plan.StopPath == dir && errors.Is(plan.StopErr, os.ErrNotExist)) {
		unknown = plan.StopErr
	}
	return unknown
}

// claimedNameSeq is the sequence a claimed-file name carries. A name that does
// not parse has no place in the queue order.
func claimedNameSeq(name string) (uint64, bool) {
	rest, ok := strings.CutPrefix(name, controlClaimPrefix)
	if !ok {
		return 0, false
	}
	parts := strings.Split(rest, ".")
	if len(parts) == 0 {
		return 0, false
	}
	return leadingClaimSeq(parts[0])
}

// storedConnectionRegion is the region that the files in dir ask for. It
// changes nothing. It is what a process follows that does not own the setting.
func storedConnectionRegion(dir string) string {
	return readStoredRegion(dir, loadControlStateFrom)
}

// Writers rename the queue to a claim, replace the state and then remove
// the claim. Retry if either endpoint moved across the read. Taking the
// queue lock here would deadlock live effects that already hold it.
func readStoredRegion(dir string, load func(string) (*controlState, error)) string {
	if dir == "" {
		return unknownRegion
	}
	path := filepath.Join(dir, "provider_state.json")
	queue := filepath.Join(dir, controlQueueFile)
	for range 2 {
		before, stateErr := os.Stat(path)
		pending, queueErr := os.Stat(queue)
		state, err := load(path)
		if err != nil {
			state = newControlState()
			state.setWithValue(connectionRegionKey, unknownRegion, SourceDefault)
		}
		snap := state.snapshotValues()
		plan := planControlOverlay(dir, snap.claims)
		unknown := queuedValueUnknown(snap, plan, dir, connectionRegionKey)
		overlay := controlOverlayValues(snap.values, plan, snap.superseded, snap.supersededKeys)
		value, found := overlay[connectionRegionKey]
		code := regionCode(value)
		if code != "" {
			return code
		}
		if unknown != nil || found && strings.TrimSpace(value) == "" {
			continue
		}
		unchanged := func(name string, old os.FileInfo, err error) bool {
			now, statErr := os.Stat(name)
			return errors.Is(err, os.ErrNotExist) && errors.Is(statErr, os.ErrNotExist) ||
				err == nil && statErr == nil && os.SameFile(old, now)
		}
		if unchanged(queue, pending, queueErr) && unchanged(path, before, stateErr) {
			return ""
		}
	}
	return unknownRegion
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
	snap := state.snapshotValues()
	plan := planControlOverlay(dir, snap.claims)
	doubt := connectionDoubt{
		region:   queuedValueUnknown(snap, plan, dir, connectionRegionKey),
		recovery: queuedValueUnknown(snap, plan, dir, connectionRecoveryKey),
	}
	// A valid change can also fail to land (for example a failed
	// queue rename). Check its restrictive effects after the drain.
	overlay := controlOverlayValues(snap.values, plan, snap.superseded, snap.supersededKeys)
	if regionCode(overlay[connectionRegionKey]) != "" {
		doubt.region = errors.New("region did not land")
	}
	if connectionRecoveryValue(state) == "on" && !strings.EqualFold(strings.TrimSpace(overlay[connectionRecoveryKey]), "on") {
		doubt.recovery = errors.New("withdrawal did not land")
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
// unreadable queued withdrawal from leaving the permission on.
func (d connectionDoubt) settle(state *controlState) {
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
	if changed {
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
// persist a stale snapshot, even if it only changes an unrelated key.
func (s *controlState) setHandoff(retiring bool) {
	release := s.holdMutations()
	defer release()
	s.handoff = retiring
	applyConnectionPolicy(s, retiring)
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
