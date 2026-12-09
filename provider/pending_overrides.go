package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// pendingOverridesPath returns ~/.urnetwork/pending_overrides.json — a
// one-shot queue urnet-tools writes when it can't reach the running
// provider's control socket (provider not started yet, or down). The
// provider applies every entry on its next startup, in order, then deletes
// the file. This is the ONLY file two processes ever both touch: urnet-tools
// writes it only when the socket is unreachable, the provider reads and
// deletes it only at its own startup, so the two never race.
func pendingOverridesPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".urnetwork", "pending_overrides.json"), nil
}

// pendingOp is one queued change: Op is "set" or "clear".
type pendingOp struct {
	Op    string `json:"op"`
	Key   string `json:"key"`
	Value string `json:"value,omitempty"`
}

// mergedPendingOverride is one queued op the merge applied to the state. The
// caller uses it to run the op's live part, because a queued op must reach a
// running process the same way a socket set/clear does, not wait for the next
// restart. The merge itself cannot run it: the live side effects and a carrier
// restart must not hold txMu.
type mergedPendingOverride struct {
	Op    string
	Key   string
	Value string
	// RestartCarrier is true when this op changes whether the extender
	// carriers should be running, the same decision the socket's set/clear
	// makes (carrierChangeOnSet, carrierChangeOnClear).
	RestartCarrier bool
}

// mergePendingOverrides applies every queued change from
// pending_overrides.json (in order) to state, persists the result, and
// deletes the queue file. A missing queue file is the common case and not
// an error. A malformed file, or an invalid entry within it, is logged and
// skipped rather than blocking startup — the provider must always be able
// to come up even if the queue is bad.
//
// The whole read-apply-persist-delete runs under the same cross-process
// lock urnet-tools' queuePendingOverride holds when it appends to this file
// (pending_overrides_lock_unix.go/_windows.go), so a queued op written after
// we read but before we delete can never be dropped: urnet-tools blocks on
// the flock until after we've renamed the file away, then writes a fresh
// queue that the next startup consumes.
//
// The queue file is never applied in place. It is claimed by a rename to
// pending_overrides.claimed.<seq>.<id> first (claimControlQueue), and that
// claimed file is the record of the batch until its receipt is persisted: a
// crash between the rename and the persist leaves a file the next start
// applies, and a crash after the persist leaves a file the next start deletes
// without applying it again. Claimed files are applied in sequence order, and
// no new batch is claimed while an older claimed file is still on disk.
//
// pendingOverridesAfterReadHook is nil in production. Tests set it to queue an
// op between the merge's read and its delete, the window the lock closes.
var pendingOverridesAfterReadHook func()

// controlClaimStageHook is nil in production. Tests set it to observe or to
// fault-inject the durable steps of a claimed batch: the merge calls it with
// "after-claim" and the batch commit with "after-apply", "after-archive",
// "after-persist" and "before-delete". A non-nil error stops the commit at that
// point with nothing undone, the way a process crash does, so the test can
// restart and prove the next start neither loses nor replays the batch.
var controlClaimStageHook func(stage string, claim *controlClaimFile) error

// controlClaimStages names the injection points in the order they run.
const (
	controlClaimAfterClaim   = "after-claim"
	controlClaimAfterApply   = "after-apply"
	controlClaimAfterArchive = "after-archive"
	controlClaimAfterPersist = "after-persist"
	// controlClaimBeforeDelete stops the commit after the receipt is durable
	// and before the claimed file is removed: the state a failed delete leaves
	// behind.
	controlClaimBeforeDelete = "before-delete"
)

func runControlClaimStageHook(stage string, claim *controlClaimFile) error {
	if controlClaimStageHook == nil {
		return nil
	}
	return controlClaimStageHook(stage, claim)
}

func mergePendingOverrides(state *controlState) []mergedPendingOverride {
	path, err := pendingOverridesPath()
	if err != nil {
		return nil
	}
	dir := filepath.Dir(path)

	// Ensure the state dir exists so the lock file can be created — mirrors
	// queuePendingOverride, which does os.MkdirAll before locking. On a fresh
	// box with no ~/.urnetwork yet, this makes the whole merge a clean no-op
	// instead of failing the lock acquire on a missing parent dir.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		tlog("[control] failed to create %s dir, skipping merge: %s\n", dir, err)
		return nil
	}

	release, err := acquirePendingOverridesLock(path)
	if err != nil {
		tlog("[control] failed to acquire pending_overrides.json lock, skipping merge: %s\n", err)
		return nil
	}
	defer release()

	// Forget the receipts of claimed files that are already gone, so the
	// envelope stays bounded by the live claims rather than growing with every
	// batch this state directory has ever applied. The prune does not persist;
	// the next persist writes the shortened list.
	state.pruneClaimReceipts(dir)

	var appliedAll []mergedPendingOverride
	claims, err := listControlClaims(dir)
	if err != nil {
		tlog("[control] cannot read the claimed queue files in %s, leaving the queue in place: %s\n", dir, err)
		return nil
	}
	for _, claim := range claims {
		done, err := state.claimLanded(claim)
		if err != nil {
			// Fail safe: a file without a matching receipt is never applied a
			// second time on the strength of its sequence alone.
			tlog("[control] %s\n", err)
			return appliedAll
		}
		if done {
			if err := state.dropClaimedFile(claim); err != nil {
				tlog("[control] could not remove the claimed queue file %s whose receipt is already persisted: %s\n", claim.Path, err)
				continue
			}
			tlog("[control] removed the claimed queue file %s, already applied\n", claim.Path)
			continue
		}
		ops, err := readControlClaimOps(claim.Path)
		if err != nil {
			tlog("[control] claimed queue file %s is malformed, leaving it in place for inspection: %s\n", claim.Path, err)
			return appliedAll
		}
		applied, ok := state.finalizeControlClaim(&claim, ops)
		appliedAll = append(appliedAll, applied...)
		if !ok {
			return appliedAll
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			tlog("[control] failed to read pending_overrides.json, leaving it in place: %s\n", err)
			return appliedAll
		}
		// Nothing is left to replay: every claimed batch is committed or
		// receipted, and there is no fresh queue. A mark from an earlier
		// failed batch no longer describes this state directory.
		state.clearQueueStuck()
		return appliedAll
	}
	var ops []pendingOp
	if err := json.Unmarshal(data, &ops); err != nil {
		tlog("[control] pending_overrides.json is malformed, leaving it in place for inspection: %s\n", err)
		return appliedAll
	}
	if pendingOverridesAfterReadHook != nil {
		pendingOverridesAfterReadHook()
	}
	claim, err := claimControlQueue(path, state.claimReceipts())
	if err != nil {
		tlog("[control] failed to claim pending_overrides.json, leaving it in place to retry next start: %s\n", err)
		return appliedAll
	}
	tlog("[control] claimed %s as %s\n", filepath.Base(path), filepath.Base(claim.Path))
	if err := runControlClaimStageHook(controlClaimAfterClaim, claim); err != nil {
		tlog("[control] left the claimed queue file %s in place: %s\n", claim.Path, err)
		return appliedAll
	}
	applied, ok := state.finalizeControlClaim(claim, ops)
	if ok {
		// Nothing is left to replay from this queue.
		state.clearQueueStuck()
	}
	return append(appliedAll, applied...)
}

// finalizeControlClaim commits one claimed batch: it applies the ops under
// txMu, archives the refusals, records the batch's receipt and persists values
// and receipt together, then removes the claimed file. It reports the live
// effects for the caller to run after txMu is released, never inside it.
//
// ok=false means the batch is not committed: its claimed file stays on disk
// and the caller must not claim a newer batch. The batch's ops are recalled so a
// later mutation in this process retries them before it acknowledges anything
// (markClaimStuck).
func (s *controlState) finalizeControlClaim(claim *controlClaimFile, ops []pendingOp) ([]mergedPendingOverride, bool) {
	s.txMu.Lock()
	defer s.txMu.Unlock()
	before := s.snapshotValues()
	// Name each key that lands, not just the count: an operator who ran
	// `urnet-tools set` while the provider was stopped needs to see THEIR
	// setting registered on the next start.
	appliedOps, appliedDesc, rejected := applyPendingControlOps(s, ops, claim.ID)
	if err := runControlClaimStageHook(controlClaimAfterApply, claim); err != nil {
		tlog("[control] stopped after applying the claimed queue file %s; nothing was persisted: %s\n", claim.Path, err)
		s.markClaimStuck(claim, ops, rejected)
		return nil, false
	}
	// A refused op exists nowhere else once the claimed file is removed, so
	// the archive has to land before the receipt does. Recorded against the
	// claim's id and position, so a retry of this same batch cannot duplicate
	// an entry it already wrote.
	if len(rejected) > 0 {
		if err := recordRejectedPendingOverrides(claim.Path, rejected); err != nil {
			tlog("[control] could not archive the refused overrides in %s, leaving the claimed queue file in place to retry next start: %s\n", claim.Path, err)
			s.markClaimStuck(claim, ops, rejected)
			return appliedOps, false
		}
	}
	if err := runControlClaimStageHook(controlClaimAfterArchive, claim); err != nil {
		tlog("[control] stopped after archiving the refusals of %s; the batch is not committed and its values are left in memory: %s\n", claim.Path, err)
		s.markClaimStuck(claim, ops, rejected)
		return nil, false
	}
	s.recordClaimReceipt(claim.Seq, claim.ID)
	if err := s.persist(); err != nil {
		// Never leave values or a receipt in memory that a later persist
		// could write without the other half of the pair.
		s.restoreValues(before)
		tlog("[control] applied %d queued override(s) in memory but failed to persist, rolled the values back and left the claimed queue file %s in place to retry next start: %s\n", len(appliedOps), claim.Path, err)
		s.markClaimStuck(claim, ops, rejected)
		return nil, false
	}
	if err := runControlClaimStageHook(controlClaimAfterPersist, claim); err != nil {
		tlog("[control] stopped after persisting the claimed queue file %s; the receipt is durable and the next merge removes the file without replaying it: %s\n", claim.Path, err)
		return nil, false
	}
	if len(appliedOps) > 0 {
		tlog("⚙️ [control] applied %d queued override(s) from %s: %s\n",
			len(appliedOps), filepath.Base(claim.Path), strings.Join(appliedDesc, ", "))
	}
	// The receipt is durable now, so the file is only cleanup: a failed
	// delete leaves a receipted file the next merge removes without replaying
	// it.
	if err := runControlClaimStageHook(controlClaimBeforeDelete, claim); err != nil {
		tlog("[control] applied queued overrides but left the claimed queue file %s in place; its receipt stops a replay and the next merge removes it: %s\n", claim.Path, err)
		return appliedOps, true
	}
	if err := s.dropClaimedFile(*claim); err != nil {
		tlog("[control] applied queued overrides but could not remove the claimed queue file %s; its receipt stops a replay and the next merge removes it: %s\n", claim.Path, err)
	}
	return appliedOps, true
}

// applyPendingControlOps applies a batch in order while the caller holds txMu.
// It reports live effects for the caller to run after releasing txMu. claimID is
// the claimed file this batch came from ("" for a batch read straight from the
// queue): it is stamped on every refusal with the op's index, so the archive can
// tell a retry of the same batch from a new one.
func applyPendingControlOps(state *controlState, ops []pendingOp, claimID string) ([]mergedPendingOverride, []string, []rejectedPendingOverride) {
	var appliedOps []mergedPendingOverride
	var appliedDesc []string
	var rejected []rejectedPendingOverride
	for i, op := range ops {
		// The old value decides whether the op flips the extender carriers,
		// exactly as the socket's set/clear computes it, so read it before
		// the op lands.
		oldValue, _, hadOld := state.getWithMeta(op.Key)
		restartCarrier := false
		var applyErr error
		switch op.Op {
		case "set":
			applyErr = state.setWithValue(op.Key, op.Value, SourcePending)
			if applyErr == nil {
				restartCarrier = carrierChangeOnSet(op.Key, op.Value, oldValue, hadOld)
			}
		case "clear":
			applyErr = state.clear(op.Key)
			if applyErr == nil {
				restartCarrier = carrierChangeOnClear(op.Key, oldValue, hadOld)
			}
		default:
			applyErr = fmt.Errorf("unknown op %q", op.Op)
		}
		if applyErr != nil {
			tlog("[control] rejected queued override (key=%q op=%q): %s. Kept in %s\n", op.Key, op.Op, applyErr, pendingOverridesRejectedFile)
			rejected = append(rejected, rejectedPendingOverride{
				Op:      op.Op,
				Key:     op.Key,
				Value:   op.Value,
				Reason:  applyErr.Error(),
				At:      time.Now().UTC().Format(time.RFC3339),
				ClaimID: claimID,
				Index:   i,
			})
			continue
		}
		appliedOps = append(appliedOps, mergedPendingOverride{
			Op:             op.Op,
			Key:            op.Key,
			Value:          op.Value,
			RestartCarrier: restartCarrier,
		})
		if op.Op == "clear" {
			appliedDesc = append(appliedDesc, "cleared "+op.Key)
		} else {
			appliedDesc = append(appliedDesc, op.Key+"="+op.Value)
		}
	}
	return appliedOps, appliedDesc, rejected
}

// rewritePendingOverrides replaces the queue with the ops the merge refused, so
// a start that could not record them in pending_overrides.rejected.json still
// retries exactly those. Only the merge calls this, and it holds the lock for
// its whole body, so no command can have been appended since its read; the
// mutation gate uses keptStuckQueueOps instead. The write is
// temp-file-and-rename.
func rewritePendingOverrides(queuePath string, rejected []rejectedPendingOverride) error {
	ops := make([]pendingOp, 0, len(rejected))
	for _, r := range rejected {
		ops = append(ops, pendingOp{Op: r.Op, Key: r.Key, Value: r.Value})
	}
	return writePendingOverridesFile(queuePath, ops)
}

// pendingOpsHash is the identity of a run of queued ops: the merge records it
// for the head of the queue it consumed, and the recovery retry checks it
// before dropping that head, so an op appended after the merge read is never
// mistaken for one the merge already applied. The ops are hashed after parsing,
// so a re-encoded file with the same ops still matches.
func pendingOpsHash(ops []pendingOp) [sha256.Size]byte {
	encoded, err := json.Marshal(ops)
	if err != nil {
		// Every field is a string, so Marshal cannot fail; a zero hash then
		// matches the empty head and the retry keeps the whole file.
		return [sha256.Size]byte{}
	}
	return sha256.Sum256(encoded)
}

// keptStuckQueueOps re-reads the queue for the recovery write and returns every
// op it must keep: the refused ops, then anything a client appended after the
// merge read the file. It drops the head the merge consumed, and only when that
// head still holds exactly the ops the merge read. If the file changed
// underneath (a hand edit, or a second process), nothing is dropped: an error
// says so and the caller leaves the queue alone, because the applied ops can no
// longer be told apart from new ones. The caller holds the queue lock.
func keptStuckQueueOps(stuck *stuckControlQueue) ([]pendingOp, error) {
	kept := make([]pendingOp, 0, len(stuck.rejected))
	for _, r := range stuck.rejected {
		kept = append(kept, pendingOp{Op: r.Op, Key: r.Key, Value: r.Value})
	}
	data, err := os.ReadFile(stuck.queuePath)
	if err != nil {
		if os.IsNotExist(err) {
			// The queue was removed after the merge failed to finalize it, so
			// the refused ops are all that is left to save.
			return kept, nil
		}
		return nil, err
	}
	var ops []pendingOp
	if err := json.Unmarshal(data, &ops); err != nil {
		return nil, fmt.Errorf("%s is not readable as a list of overrides (%w); left untouched", stuck.queuePath, err)
	}
	if len(ops) < stuck.consumed || pendingOpsHash(ops[:stuck.consumed]) != stuck.consumedHash {
		return nil, fmt.Errorf("%s changed since the merge read it: it does not start with the %d override(s) this process consumed, so the ones it applied cannot be told apart from newer ones; left untouched", stuck.queuePath, stuck.consumed)
	}
	return append(kept, ops[stuck.consumed:]...), nil
}

// writePendingOverridesFile replaces the queue file with ops. The caller holds the
// queue's cross-process lock; the write is temp-file-and-rename so a reader
// never sees a half-written queue.
func writePendingOverridesFile(queuePath string, ops []pendingOp) error {
	if ops == nil {
		ops = []pendingOp{}
	}
	encoded, err := json.MarshalIndent(ops, "", "  ")
	if err != nil {
		return err
	}
	tmp := queuePath + ".retry.tmp"
	if err := os.WriteFile(tmp, append(encoded, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, queuePath); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// applyQueueOnceControlSocketListens reads the queue again after the control
// socket has bound. A command sent after the startup merge consumed the queue
// but before the listener existed finds no socket, so urnet-tools queues it and
// reports success; without this it would wait for the next restart. The same
// lock, validation and logging as the startup merge apply, and the hotswap
// successor calls it too, where the gap can be the whole parent drain budget.
// mergedAt is the time of the startup merge, for the log line; a zero value
// skips the line.
//
// The ops this second read applies are the only ones with no replay after
// them: startup's merge is followed by applyPersistedRuntimeTuning, which
// replays every live key, and this re-read is not, so it applies each op's
// live part itself, exactly as the socket's own set/clear would.
func applyQueueOnceControlSocketListens(state *controlState, mergedAt time.Time) {
	applyMergedOverrideEffects(state, mergePendingOverrides(state))
	if !mergedAt.IsZero() {
		tlog("[control] control socket listening %s after the queue merge\n", time.Since(mergedAt).Round(time.Millisecond))
	}
}

// controlSocketBoundHook is nil in production. Tests set it to act in the gap
// between the control socket accepting and the listen-time queue merge, which
// is where a socket mutation used to overtake the queued backlog.
var controlSocketBoundHook func(path string)

// startControlSocketAndMergeQueue binds the control socket and then merges the
// override queue again. Both the startup path and the hotswap takeover use it
// so the ordering is one code path: socket mutations are held back from before
// the bind until that merge and its live effects have finished, because a set
// or clear acknowledged in between would be overwritten by the older queued op.
func startControlSocketAndMergeQueue(ctx context.Context, state *controlState, mergedAt time.Time) (func(), error) {
	releaseMutations := state.holdMutations()
	cleanup, err := startControlSocket(ctx, state)
	if err != nil {
		releaseMutations()
		return nil, err
	}
	if controlSocketBoundHook != nil {
		if path, perr := controlSocketPath(); perr == nil {
			controlSocketBoundHook(path)
		}
	}
	applyQueueOnceControlSocketListens(state, mergedAt)
	releaseMutations()
	return cleanup, nil
}

// applyMergedOverrideEffects gives each op the merge just applied the same
// live part the socket's set or clear runs after it persists: the live side
// effect for a live key, the runtime default for a cleared one, and the
// extender carrier restart a carrier-key change asks for. Anything without a
// live effect is left to the running readers that re-read the state on their
// next call, exactly as a socket set leaves it. The merge holds txMu for its
// whole body, so this runs after it returns: a carrier restart drains roles
// and must not happen under that lock.
func applyMergedOverrideEffects(state *controlState, ops []mergedPendingOverride) {
	restartCarrier := false
	for _, op := range ops {
		if liveEffectKeys[op.Key] {
			var err error
			if op.Op == "clear" {
				err = applyLiveDefault(op.Key, state)
			} else {
				err = applyLiveSideEffect(op.Key, op.Value)
			}
			if err != nil {
				// Persisted and in memory, so the next restart still applies
				// it; say so rather than failing a command nobody is waiting on.
				tlog("⚠️ [control] queued %s %s: live apply failed, takes effect on restart: %s\n", op.Op, op.Key, err)
			}
		}
		if op.RestartCarrier {
			restartCarrier = true
		}
	}
	if !restartCarrier {
		return
	}
	if err := restartExtenderCarriers(); err != nil {
		tlog("⚠️ [control] carrier live apply failed: %s\n", err)
	}
}

// restartExtenderCarriers replaces the running extender role after a queued
// op changed a carrier key. A var so the listen-time apply can be proven to
// ask for it, and only when the key's on/off actually moved.
var restartExtenderCarriers = func() error {
	return globalExtenderManager.RestartCarriers()
}

// archivedClaimOpSeen reports whether the archive already holds the refusal for
// this op of this claimed batch. The pair (claim id, index) is the identity: the
// id is unique to one claimed file and the index pins the op inside it, so a
// retried batch cannot archive the same refusal twice.
func archivedClaimOpSeen(archive []rejectedPendingOverride, claimID string, index int) bool {
	for _, entry := range archive {
		if entry.ClaimID == claimID && entry.Index == index {
			return true
		}
	}
	return false
}

// pendingOverridesRejectedFile holds the queued ops the merge refused. It sits
// beside pending_overrides.json in the state dir, and is a plain JSON array a
// person can read and edit: op, key, value, the reason the provider refused it,
// and when.
const pendingOverridesRejectedFile = "pending_overrides.rejected.json"

// maxRejectedPendingOverrides bounds the file. A queue retried by a script
// could otherwise grow it without limit, and the newest entries are the ones an
// operator needs.
const maxRejectedPendingOverrides = 50

// maxRejectedPendingReasonBytes keeps one long validation error (a value echo)
// from dominating a hand-read file.
const maxRejectedPendingReasonBytes = 200

// truncatePendingReasonBytes shortens s to at most max bytes without splitting
// a UTF-8 rune. The reason is the provider's own validation message, which can
// echo the value an operator wrote; a cut inside a multi-byte rune leaves
// invalid UTF-8, which a hand reader sees as mojibake and strict consumers
// reject. A cut between a rune's lead byte and its continuation bytes would do
// that wherever the pretty-printed line breaks, so back up to the rune start.
func truncatePendingReasonBytes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	// s[max] is inside the string (max < len(s)), so it is a valid index; a
	// continuation byte there means the rune that starts before it would be
	// split, so move back to that rune's first byte.
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

// rejectedPendingOverride is one queued op the merge refused, with the reason
// and the time it was seen. ClaimID and Index identify the op inside the claimed
// file it came from, so a retried batch can be archived idempotently: replaying
// the same claim must not append its refusals twice.
type rejectedPendingOverride struct {
	Op      string `json:"op"`
	Key     string `json:"key"`
	Value   string `json:"value,omitempty"`
	Reason  string `json:"reason"`
	At      string `json:"at"`
	ClaimID string `json:"claim_id,omitempty"`
	Index   int    `json:"index,omitempty"`
}

// recordRejectedPendingOverrides appends the ops this merge refused to
// pending_overrides.rejected.json, keeping the newest
// maxRejectedPendingOverrides entries. The caller already holds the queue lock,
// so no second lock is needed; the write is temp-file-and-rename so a reader
// never sees a half-written file.
//
// A failure is returned, not only logged: the caller still holds the queue and
// has to keep the refused ops there, or the refusal exists nowhere. An archive
// that cannot be read counts as a failure too — overwriting it would lose the
// earlier rejections, so only a missing file is empty history.
func recordRejectedPendingOverrides(queuePath string, rejected []rejectedPendingOverride) error {
	if len(rejected) == 0 {
		return nil
	}
	path := filepath.Join(filepath.Dir(queuePath), pendingOverridesRejectedFile)
	var existing []rejectedPendingOverride
	data, err := os.ReadFile(path)
	switch {
	case err == nil && len(data) > 0:
		if uerr := json.Unmarshal(data, &existing); uerr != nil {
			// Never overwrite a file we cannot read: it may hold entries an
			// operator still needs. Say so and leave it alone.
			tlog("[control] not appending to %s: it is not readable as a list of rejected overrides: %s\n", pendingOverridesRejectedFile, uerr)
			return fmt.Errorf("%s is not readable as a list of rejected overrides: %w", pendingOverridesRejectedFile, uerr)
		}
	case err != nil && !os.IsNotExist(err):
		tlog("[control] not appending to %s: the archive cannot be read: %s\n", pendingOverridesRejectedFile, err)
		return fmt.Errorf("read %s: %w", pendingOverridesRejectedFile, err)
	}
	for _, r := range rejected {
		if r.ClaimID != "" && archivedClaimOpSeen(existing, r.ClaimID, r.Index) {
			// A retry of the same claimed batch (the archive landed, the
			// persist did not) must not append its refusals a second time.
			continue
		}
		if len(r.Reason) > maxRejectedPendingReasonBytes {
			r.Reason = truncatePendingReasonBytes(r.Reason, maxRejectedPendingReasonBytes) + "..."
		}
		existing = append(existing, r)
	}
	if len(existing) > maxRejectedPendingOverrides {
		existing = existing[len(existing)-maxRejectedPendingOverrides:]
	}
	encoded, err := json.MarshalIndent(existing, "", "  ")
	if err != nil {
		tlog("[control] failed to encode %s: %s\n", pendingOverridesRejectedFile, err)
		return fmt.Errorf("encode %s: %w", pendingOverridesRejectedFile, err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(encoded, '\n'), 0o600); err != nil {
		tlog("[control] failed to write %s: %s\n", pendingOverridesRejectedFile, err)
		return fmt.Errorf("write %s: %w", pendingOverridesRejectedFile, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		tlog("[control] failed to replace %s: %s\n", pendingOverridesRejectedFile, err)
		return fmt.Errorf("replace %s: %w", pendingOverridesRejectedFile, err)
	}
	return nil
}
