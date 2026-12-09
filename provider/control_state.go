package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Source identifies where a control setting value originated.
type Source string

const (
	SourceSocket  Source = "socket"
	SourceEnv     Source = "env"
	SourcePending Source = "pending"
	SourceLegacy  Source = "legacy"
	SourceDefault Source = "default"
)

// configMeta records the provenance of a single control setting.
type configMeta struct {
	Source Source    `json:"source"`
	SetAt  time.Time `json:"set_at,omitempty"`
}

// controlClaimReceipt identifies a claimed queue file whose effects have been
// persisted. Sequence numbers establish ordering; IDs prevent a different
// file with the same sequence from being mistaken for an applied claim.
type controlClaimReceipt struct {
	Seq uint64 `json:"seq"`
	ID  string `json:"id"`
}

type controlAppliedClaims struct {
	HighWater uint64                `json:"high_water"`
	Receipts  []controlClaimReceipt `json:"receipts,omitempty"`
}

// supersededControlOp records that a socket mutation persisted a value after op
// Index of the claimed batch (Seq, ID) was read but not committed, and wrote the
// same key. The op must never be applied later: its batch may still be on disk
// and would otherwise replay the older value over the acknowledged one. The
// pair (seq, index) is the op's identity, so the record survives restarts, retries
// and a refused archive without needing the queue lock.
type supersededControlOp struct {
	Seq   uint64 `json:"seq"`
	ID    string `json:"id"`
	Index int    `json:"index"`
	Key   string `json:"key"`
}

// controlStateEnvelope is the v2 on-disk format for provider_state.json.
// It wraps the values map with a version tag and per-key metadata.
type controlStateEnvelope struct {
	Version       int                   `json:"version"`
	Values        map[string]string     `json:"values"`
	Meta          map[string]configMeta `json:"meta,omitempty"`
	AppliedClaims *controlAppliedClaims `json:"applied_claims,omitempty"`
	// Superseded keeps the queued ops a later socket write overrode, so a
	// claimed batch that lands after that write cannot replay them.
	Superseded []supersededControlOp `json:"superseded_claims,omitempty"`
}

// controlState is the provider's own in-memory record of every runtime
// setting an operator can change via the control socket (control_socket.go).
// It is the ONLY thing that writes controlStatePath() — unlike the legacy
// per-file overrides (still read as a fallback below, one function per
// setting), there is exactly one writer here, so none of the read-modify-
// write or stale-cache problems that came with a shared, externally-written
// file apply. All access goes through this type's methods, which hold mu for
// their whole body.
type controlState struct {
	mu            sync.RWMutex
	values        map[string]string
	meta          map[string]configMeta
	appliedClaims *controlAppliedClaims
	// superseded holds the queued ops a socket mutation wrote over. They are
	// persisted with the values, so a claimed batch that survives a failed
	// commit cannot replay them at the next start.
	superseded []supersededControlOp
	// passthrough preserves unrecognized keys from v2 envelopes across
	// load -> persist round-trips so a rollback doesn't drop them.
	passthroughValues map[string]string
	passthroughMeta   map[string]configMeta
	// txMu serializes the read-modify-write-persist-rollback sequence that
	// makes up one logical `set`/`clear` operation. Each control-socket
	// connection is served on its own goroutine (handleControlConn), and the
	// individual s.mu lock in set/clear/get/persist does NOT span that whole
	// sequence — without txMu, two concurrent sets on the same key could
	// interleave (G1 reads old, G2 reads old, G1 writes A, G2 writes B, G1
	// persists, G2's persist-failure rolls back to its own stale view or
	// clears B). txMu makes the get-old → set/clear → persist → rollback unit
	// atomic for this state.
	txMu sync.Mutex
	// serveGate holds socket mutations back until the listen-time queue merge
	// and the live effects it starts have finished. A set or clear served
	// between the listener binding and that merge used to be acknowledged and
	// persisted and then overwritten by the older queued op, and the queued
	// op's live effects could run after the newer change. Socket mutations
	// take it for reading; the merge holds it for writing. txMu alone cannot
	// order these, because the socket transaction can finish before the merge
	// reads the queue.
	serveGate sync.RWMutex
	// queueStuckMu guards queueStuck. It is separate from mu because the
	// recovery retry writes files and must not hold the value lock while it
	// does.
	queueStuckMu sync.Mutex
	// queueStuck is set when the merge can neither archive the ops it refused
	// nor rewrite the queue down to just them. The queue then still holds ops
	// the merge applied, so the next start would replay them over any newer
	// acknowledged write. Socket mutations retry the rewrite once and are
	// refused until it works; reads are never blocked.
	queueStuck *stuckControlQueue
	// shutdownFn, when non-nil, triggers the same graceful shutdown path
	// as SIGTERM: cancel the main context so all goroutines drain, then
	// the deferred flushRetentionEvents / cleanupControlSocket run. Set by
	// main() before opening the control socket so the "shutdown" command
	// can invoke it.
	shutdownFn func()
	// lifetimeCtx is the provider run's context, set by startControlSocket.
	// Commands that start background work derive from it so that work ends
	// with the provider instead of outliving a clean shutdown.
	lifetimeCtx context.Context
}

// setLifetimeContext records the run context a control command's background
// work must follow. It is set once when the socket opens.
func (s *controlState) setLifetimeContext(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lifetimeCtx = ctx
}

// holdMutations blocks socket mutations until the returned function is
// called. The listen-time merge holds it across the bind, the merge and the
// live effects, so no set or clear can land in the middle of the backlog.
func (s *controlState) holdMutations() func() {
	s.serveGate.Lock()
	return s.serveGate.Unlock
}

// beginMutation marks one socket mutation (set, clear, audit switch) as in
// progress, waiting out a listen-time merge and its live effects.
func (s *controlState) beginMutation() { s.serveGate.RLock() }

// endMutation releases the mutation mark.
func (s *controlState) endMutation() { s.serveGate.RUnlock() }

// stuckControlQueue is a batch the merge could not finalize: the file a
// refusal names, the refused ops the retry writes back into it, and the head of
// the file the merge read (how many ops, and their hash) so the retry can tell
// those apart from a command a client appended after the read. The ops this
// merge already applied stay in the queue until that write lands.
type stuckControlQueue struct {
	queuePath string
	// claim is the claimed queue file a failed batch left behind, with the ops
	// it holds. The retry finalizes exactly that batch: the archive, the
	// receipt and the persist are one transaction, so a command must not be
	// acknowledged while an older batch is uncommitted.
	claim    *controlClaimFile
	ops      []pendingOp
	rejected []rejectedPendingOverride
	// consumed is how many ops at the head of the queue the merge read, and
	// consumedHash is those ops. The retry drops exactly them, so a command
	// appended after the merge read survives the recovery write.
	consumed     int
	consumedHash [sha256.Size]byte
}

// markClaimStuck records a claimed batch the merge could not finalize. Every
// socket mutation from then on retries the batch before it changes anything,
// because the batch holds the operator's queued values and a newer
// acknowledged write would be replayed over by it on the next start.
func (s *controlState) markClaimStuck(claim *controlClaimFile, ops []pendingOp, rejected []rejectedPendingOverride) {
	s.queueStuckMu.Lock()
	defer s.queueStuckMu.Unlock()
	s.queueStuck = &stuckControlQueue{
		queuePath: claim.Path,
		claim:     claim,
		ops:       ops,
		rejected:  rejected,
	}
}

// markQueueStuck records a queue the merge could not finalize. Every socket
// mutation from then on retries the recovery rewrite before it changes
// anything, because the queue still holds ops the merge applied and the next
// start would replay them over the newer write. consumed is the whole queue
// the merge read.
func (s *controlState) markQueueStuck(queuePath string, rejected []rejectedPendingOverride, consumed []pendingOp) {
	if len(rejected) == 0 {
		return
	}
	s.queueStuckMu.Lock()
	defer s.queueStuckMu.Unlock()
	s.queueStuck = &stuckControlQueue{
		queuePath:    queuePath,
		rejected:     rejected,
		consumed:     len(consumed),
		consumedHash: pendingOpsHash(consumed),
	}
}

// clearQueueStuck drops the mark once the queue no longer holds applied ops.
func (s *controlState) clearQueueStuck() {
	s.queueStuckMu.Lock()
	defer s.queueStuckMu.Unlock()
	s.queueStuck = nil
}

// resolveStuckQueue is the mutation class's gate on a queue the merge could
// not finalize. It retries the recovery rewrite once, under the same
// cross-process lock the merge and urnet-tools take, and clears the condition
// when that works: the queue then holds the refused ops plus anything queued
// after the merge read it, and none of the ops this process applied, so a
// later write cannot be replayed over. A non-nil error names the queue file and
// the state directory, and the caller must refuse its command without applying
// or persisting anything. Reads never call this, so get, status and diag keep
// answering while the queue is stuck.
func (s *controlState) resolveStuckQueue() error {
	s.queueStuckMu.Lock()
	stuck := s.queueStuck
	s.queueStuckMu.Unlock()
	if stuck == nil {
		return nil
	}
	if stuck.claim != nil {
		applied, ok := s.finalizeControlClaim(stuck.claim, stuck.ops)
		if !ok {
			tlog("❌ [control] the claimed queue file %s in %s still cannot be saved, refusing the change\n",
				stuck.queuePath, filepath.Dir(stuck.queuePath))
			return fmt.Errorf("the control queue file %s in state directory %s holds overrides this process already applied and cannot be saved (%d refused); the change was refused and not applied. Fix the state directory and repeat the command",
				stuck.queuePath, filepath.Dir(stuck.queuePath), len(stuck.rejected))
		}
		s.clearQueueStuck()
		tlog("⚙️ [control] saved the queued overrides in %s and cleared the stuck queue\n", stuck.queuePath)
		applyMergedOverrideEffects(s, applied)
		return nil
	}
	err := rewriteStuckPendingOverrides(stuck)
	if err != nil {
		tlog("❌ [control] the queue %s in %s still cannot be saved, refusing the change: %s\n",
			stuck.queuePath, filepath.Dir(stuck.queuePath), err)
		return fmt.Errorf("the control queue %s in state directory %s holds overrides this process already applied and cannot be rewritten (%v); the change was refused and not applied. Fix the state directory and repeat the command",
			stuck.queuePath, filepath.Dir(stuck.queuePath), err)
	}
	s.clearQueueStuck()
	tlog("⚙️ [control] saved the refused overrides in %s and cleared the stuck queue\n", stuck.queuePath)
	return nil
}

// rewriteStuckPendingOverrides performs the recovery write. It takes the
// queue's cross-process lock and re-reads the file first, because a client
// whose socket command got ENOENT can append to the queue after the merge read
// it and writing the refused ops alone would drop that command. The write keeps
// the refused ops and every op after the head the merge consumed, and drops
// only that head, which the merge already applied. It is a var so a test can
// prove the gate retries exactly once per mutation.
var rewriteStuckPendingOverrides = func(stuck *stuckControlQueue) error {
	release, err := acquirePendingOverridesLock(stuck.queuePath)
	if err != nil {
		return err
	}
	defer release()
	kept, err := keptStuckQueueOps(stuck)
	if err != nil {
		return err
	}
	if appended := len(kept) - len(stuck.rejected); appended > 0 {
		tlog("[control] kept %d override(s) queued in %s after the merge read it\n", appended, stuck.queuePath)
	}
	return writePendingOverridesFile(stuck.queuePath, kept)
}

// lifetimeContext returns the run context for control commands. Callers that
// have no socket (tests, direct entry points) get nil and fall back to their
// own context.
func (s *controlState) lifetimeContext() context.Context {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lifetimeCtx
}

// controlKeys are the only settings the socket accepts.
//
// The first 7 mirror the existing ~/.urnetwork/* override files
// (node_name, fast_auth, proxy_self_heal,
// proxy_url_max, proxy_url_refresh, proxy_dead_cleanup_scope,
// proxy_dead_cleanup_interval).
//
// The remaining 5 mirror settings previously managed only via systemd
// override.conf (see scripts/Provider_Install_Linux.sh's
// override_set_env/override_rm_env), which required a full restart to
// take effect and were edited by sed-ing a hand-written drop-in file.
// Fully wired here (apply immediately, no restart) via
// handleSetSideEffects in control_socket.go: hot_restart, gomemlimit,
// gogc. profile and ramlogs are read via os.Getenv("URNETWORK_PROFILE"/
// "URNETWORK_RAMLOGS") in main()/initGlog()/RunStartupAudit(), all of
// which run before provide() (and therefore before loadControlState) even
// executes — initGlog in particular runs from this package's init(),
// before main() even starts, making its one-shot decision about
// redirecting stdout/stderr to a ramlog. loadControlState()/
// mergePendingOverrides() inside provide() can't reach back in time to
// affect that. See startup_env_seed.go: init() seeds those two env vars
// from provider_state.json + pending_overrides.json before initGlog()
// runs, so `set profile`/`set ramlogs` over the socket still requires a
// restart (inherent to what they configure — buffer/worker sizing baked
// into objects allocated once at startup, and a live stdout/stderr
// redirect respectively) but is correctly picked up on that restart,
// including the very first one after a fresh-install `urnet-tools set`
// queued while the provider wasn't running yet.
var controlKeys = map[string]bool{
	"node_name":                   true,
	"fast_auth":                   true,
	"baseline":                    true,
	"proxy_self_heal":             true,
	"proxy_url_max":               true,
	"proxy_url_refresh":           true,
	"proxy_dead_cleanup_scope":    true,
	"proxy_dead_cleanup_interval": true,
	"hot_restart":                 true,
	"gomemlimit":                  true,
	"gogc":                        true,
	"profile":                     true,
	"ramlogs":                     true,
	"metrics":                     true,
	"metrics_listen":              true,
	"extender":                    true,
	"extender_discovery":          true,
	"extender_udp443":             true,
	"extender_udp4053":            true,
	"extender_udp53":              true,
	"proxy_audit":                 true,
	"udp_probe":                   true,
	"proxy_udp_ipv6":              true,
	"proxy_dualstack":             true,
	"pprof":                       true,
	"smart_dialer":                true,
	"h3":                          true,
	"p2p_source_binding":          true,
	"p2p_forged_source_drop":      true,
	"h3_datagram":                 true,
	"h3_datagram_send":            true,
	"ip_version":                  true,
	"h1_plus":                     true,
	"tls_hello":                   true,
	"oom_cap":                     true,
	"proxy_target_family":         true,
	"proxy_ipv6_probe":            true,
}

// globalControlState is the single provider-wide instance. Set by
// loadControlState (or newControlState if the persisted file is absent)
// during provider startup, before the control socket or any resolve*
// function can be reached.
var globalControlState = newControlState()

func newControlState() *controlState {
	return &controlState{
		values:            map[string]string{},
		meta:              map[string]configMeta{},
		passthroughValues: map[string]string{},
		passthroughMeta:   map[string]configMeta{},
	}
}

// get returns a setting's raw string value and whether it has been set via
// the control socket. found=false means "the socket has no opinion on this
// key" — the caller should fall back to its legacy file / startup default,
// exactly as if the socket didn't exist.
func (s *controlState) get(key string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.values[key]
	return v, ok
}

// getWithMeta returns a setting's value, its config metadata, and whether
// it was found in the state. Unlike get(), callers always get the meta
// (zero-valued configMeta if not set via the socket).
func (s *controlState) getWithMeta(key string) (string, configMeta, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.values[key]
	return v, s.meta[key], ok
}

// set validates key against controlKeys and stores value with SourceSocket.
// It does not persist to disk — callers that want durability call
// persist() after a successful set (see control_socket.go's command handler).
func (s *controlState) set(key, value string) error {
	return s.setWithValue(key, value, SourceSocket)
}

// setWithValue validates key against controlKeys and stores value + meta
// under the write lock. Does not persist — callers must persist() after.
func (s *controlState) setWithValue(key, value string, src Source) error {
	if !controlKeys[key] {
		return fmt.Errorf("unknown control key %q", key)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[key] = value
	s.meta[key] = configMeta{Source: src, SetAt: time.Now()}
	// Remove from passthrough if it was there — prevents stale passthrough
	// values from clobbering a live set at persist time.
	delete(s.passthroughValues, key)
	delete(s.passthroughMeta, key)
	return nil
}

// clear validates key against controlKeys and removes it, so a later get
// reports found=false (falls through to the legacy file / startup default)
// exactly as if it had never been set.
func (s *controlState) clear(key string) error {
	return s.clearWithValue(key)
}

// clearWithValue validates key, deletes value, meta, and passthrough entries
// under the write lock.
func (s *controlState) clearWithValue(key string) error {
	if !controlKeys[key] {
		return fmt.Errorf("unknown control key %q", key)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, key)
	delete(s.meta, key)
	delete(s.passthroughValues, key)
	delete(s.passthroughMeta, key)
	return nil
}

// replaceAll swaps the entire value set under the same mutex every get/set
// caller already uses. Used to adopt a freshly reloaded provider_state.json
// (e.g. a HotSwap candidate reloading after the parent releases its socket)
// without ever reassigning the globalControlState *controlState pointer
// itself — every resolve*/*Enabled function and proxy goroutine holds that
// pointer for the process's entire lifetime, so swapping it out from under
// them would be an unsynchronized read/write race on the pointer variable,
// not just its pointed-to map (which s.mu alone would not protect against).
func (s *controlState) replaceAll(values map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values = values
	// Clear meta for replaced values — callers using this legacy path
	// don't carry metadata.
	s.meta = make(map[string]configMeta, len(values))
	s.passthroughValues = map[string]string{}
	s.passthroughMeta = map[string]configMeta{}
}

// replaceAllWithMeta swaps values, meta and the queue claim receipts under the
// write lock. Used by the HotSwap path when a full v2 reload is available. The
// receipts have to travel with the values: a successor that adopted the values
// without them would see a receipted claimed file it cannot prove landed, and
// either replay it over a newer acknowledged value or leave it in place forever.
func (s *controlState) replaceAllWithMeta(values map[string]string, meta map[string]configMeta, claims *controlAppliedClaims) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values = values
	s.meta = meta
	s.appliedClaims = claims
	// Preserve passthrough maps — loadControlState already loaded them
	// from disk; resetting here would drop forward-compatible keys.
}

// snapshot returns a copy of every currently-set key, for backward
// compatibility with callers that only need map[string]string.
func (s *controlState) snapshot() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]string, len(s.values))
	for k, v := range s.values {
		out[k] = v
	}
	return out
}

// snapshotV2 returns the full v2 envelope with values + meta, suitable for
// serializing to the v2 on-disk format.
func (s *controlState) snapshotV2() controlStateEnvelope {
	s.mu.RLock()
	defer s.mu.RUnlock()
	vals := make(map[string]string, len(s.values)+len(s.passthroughValues))
	for k, v := range s.values {
		vals[k] = v
	}
	for k, v := range s.passthroughValues {
		vals[k] = v
	}
	meta := make(map[string]configMeta, len(s.meta)+len(s.passthroughMeta))
	for k, m := range s.meta {
		meta[k] = m
	}
	for k, m := range s.passthroughMeta {
		meta[k] = m
	}
	var claims *controlAppliedClaims
	if s.appliedClaims != nil {
		claims = &controlAppliedClaims{HighWater: s.appliedClaims.HighWater,
			Receipts: append([]controlClaimReceipt(nil), s.appliedClaims.Receipts...)}
	}
	return controlStateEnvelope{
		Version:       2,
		Values:        vals,
		Meta:          meta,
		AppliedClaims: claims,
		Superseded:    append([]supersededControlOp(nil), s.superseded...),
	}
}

// statusSnapshot returns every known setting with its value and metadata,
// intended for status / diagnostic endpoints. Keys not in s.values are
// resolved from environment or code defaults so the operator always sees
// the full picture — not just socket-overridden keys.
func (s *controlState) statusSnapshot() map[string]struct {
	Value string
	Meta  configMeta
} {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Pre-populate with env or code defaults for all known keys.
	envDefaults := map[string]string{
		"ramlogs":          os.Getenv("URNETWORK_RAMLOGS"),
		"fast_auth":        os.Getenv("URNETWORK_FAST_AUTH"),
		"metrics":          os.Getenv("URNETWORK_METRICS"),
		"profile":          os.Getenv("URNETWORK_PROFILE"),
		"proxy_ipv6_probe": os.Getenv("URNETWORK_PROXY_IPV6_PROBE"),
		"gogc":             os.Getenv("GOGC"),
		"gomemlimit":       os.Getenv("GOMEMLIMIT"),
	}

	out := make(map[string]struct {
		Value string
		Meta  configMeta
	}, len(controlKeys))
	for k := range controlKeys {
		if v, ok := s.values[k]; ok {
			out[k] = struct {
				Value string
				Meta  configMeta
			}{Value: v, Meta: s.meta[k]}
		} else if v := envDefaults[k]; v != "" {
			out[k] = struct {
				Value string
				Meta  configMeta
			}{Value: v, Meta: configMeta{Source: SourceEnv}}
		} else {
			out[k] = struct {
				Value string
				Meta  configMeta
			}{Value: "", Meta: configMeta{Source: SourceDefault}}
		}
	}
	return out
}

// startupValues returns the env-var values for restart-required keys — the
// values the running process actually started with. These are set once by
// seedEnvFromControlState and never change during the process lifetime.
// The dashboard uses this to distinguish "value was changed since startup"
// (restart needed) from "value is merely configured" (no restart needed).
func startupValues() map[string]string {
	out := map[string]string{
		"ramlogs": os.Getenv("URNETWORK_RAMLOGS"),
		"profile": os.Getenv("URNETWORK_PROFILE"),
	}
	return out
}

// controlStatePath returns ~/.urnetwork/provider_state.json — the provider's
// own private, atomically-written record of every socket-set control key.
// Unlike the legacy override files, nothing but the provider process itself
// ever reads or writes this file.
func controlStatePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".urnetwork", "provider_state.json"), nil
}

// loadControlState reads controlStatePath() into a fresh controlState. A
// missing file is not an error — it means no setting has ever been changed
// via the socket, so every resolve* function falls all the way through to
// its legacy file / startup default, same as before this feature existed.
//
// It handles both v2 envelopes ({"version":2, "values":{...}, "meta":{...}})
// and legacy flat maps ({"key":"value", ...}) for backward compatibility.
func loadControlState() (*controlState, error) {
	path, err := controlStatePath()
	if err != nil {
		return nil, err
	}
	s := newControlState()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, err
	}
	if len(data) == 0 {
		return s, nil
	}

	// Try v2 envelope first (detected by "version" field).
	var envelope controlStateEnvelope
	if err := json.Unmarshal(data, &envelope); err == nil && envelope.Version > 0 {
		s.appliedClaims = envelope.AppliedClaims
		s.superseded = envelope.Superseded
		for k, v := range envelope.Values {
			if controlKeys[k] {
				s.values[k] = v
				if m, ok := envelope.Meta[k]; ok {
					s.meta[k] = m
				}
			} else {
				// Unrecognized keys in v2 are preserved in a passthrough
				// section so a rollback doesn't drop them.
				s.passthroughValues[k] = v
				if m, ok := envelope.Meta[k]; ok {
					s.passthroughMeta[k] = m
				}
			}
		}
		for k, m := range envelope.Meta {
			if !controlKeys[k] {
				s.passthroughMeta[k] = m
			}
		}
		return s, nil
	}

	// Legacy flat map (no version field).
	var values map[string]string
	if err := json.Unmarshal(data, &values); err != nil {
		return nil, fmt.Errorf("provider_state.json: %w", err)
	}
	for k, v := range values {
		if controlKeys[k] {
			s.values[k] = v
			// Legacy-loaded values get SourceLegacy with zero time.
			s.meta[k] = configMeta{Source: SourceLegacy}
		}
		// Silently drop any key this binary no longer recognizes rather
		// than failing startup over it — the provider is the only writer,
		// so an unknown key here means a newer version wrote it and this
		// binary was rolled back, not corruption.
	}
	return s, nil
}

// persist atomically writes the current snapshot to controlStatePath() in
// v2 envelope format: temp file in the same directory, fsync, rename, then
// fsync the parent directory. No flock is needed — the provider is the only
// process that ever writes this file.
func (s *controlState) persist() error {
	path, err := controlStatePath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	envelope := s.snapshotV2()
	data, err := json.MarshalIndent(envelope, "", "  ")
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), ".provider_state.json.tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once the rename below succeeds

	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	// Best-effort directory fsync — don't fail after successful rename.
	// This breaks on Windows and can cause split-brain if it fails.
	if parent, err := os.Open(filepath.Dir(path)); err == nil {
		parent.Sync()
		parent.Close()
	}
	return nil
}
