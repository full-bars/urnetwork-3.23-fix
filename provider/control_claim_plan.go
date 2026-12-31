package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

const controlClaimPrefix = "pending_overrides.claimed."
const maxLiveControlClaims = 8

// maxStrayClaimReservation is the first sequence number a file that is not a
// usable claim cannot reserve. It is far above any number the provider issues.
const maxStrayClaimReservation = uint64(1) << 62

// controlClaimStat looks at the directory entry itself: a symlink under a claim
// name is present even when its target is not.
var controlClaimStat = os.Lstat

type controlClaimFile struct {
	Path string
	Seq  uint64
	ID   string
}

// controlClaimRename is the claim's rename. It is a variable so a test can fail
// the one step that makes the batch durable, which is the failure a filesystem
// cannot be asked for on every platform.
var controlClaimRename = os.Rename

// claimControlQueue is called with the queue lock held. It only claims after
// every older file has been finalized or proven unusable; callers must drain
// those files first. A claimed file that is provably malformed does not block a
// new claim: it can never be applied, so it holds nothing that could reorder.
// Rename preserves the original queue's owner and mode.
func claimControlQueue(queuePath string, applied *controlAppliedClaims, supersededKeys []supersededKeyOp) (*controlClaimFile, error) {
	dir := filepath.Dir(queuePath)
	scan, err := scanControlClaimDir(dir)
	if err != nil {
		return nil, err
	}
	claims := scan.Claims
	// Only a claim that could still apply counts toward the bound. A receipted
	// file is kept only until its refusals are archived; it cannot replay, so it
	// must not stop new claims, or a permanently broken archive would wedge the
	// queue after a few refused batches.
	live := 0
	for _, claim := range claims {
		landed, err := claimApplied(claim, applied)
		if err == nil && landed {
			continue
		}
		if _, rerr := readControlClaimOps(claim.Path); rerr != nil && isMalformedControlClaimErr(rerr) {
			continue
		}
		live++
	}
	if live >= maxLiveControlClaims {
		return nil, fmt.Errorf("%d unapplied claimed queue files are already live in %s, at the bound of %d",
			live, dir, maxLiveControlClaims)
	}
	for _, older := range claims {
		blocks, err := controlClaimBlocksFreshClaim(older, applied)
		if err != nil {
			return nil, err
		}
		if blocks {
			return nil, fmt.Errorf("older claimed queue files remain in %s", dir)
		}
	}
	var seq uint64
	if applied != nil {
		seq = applied.HighWater
		for _, receipt := range applied.Receipts {
			if receipt.Seq > seq {
				seq = receipt.Seq
			}
		}
	}
	// A name on disk carries its sequence even when the rest of it is not a
	// claimed file this provider wrote. Taking the maximum over every name is
	// what keeps a malformed or stray file from being reused as a new claim's
	// sequence, which would make two files share a sequence and wedge the queue.
	if scan.Highest > seq {
		seq = scan.Highest
	}
	// A key record at sequence S says a socket write superseded every claim at
	// or below S. The file that carried S can be gone (malformed and deleted by
	// hand, or a landed file removed once its refusals were archived), so the
	// record is the only trace of S. Reusing S for a new claim would make the
	// record declare that claim dead on replay, and the newer queued value it
	// carries would be dropped. Take the maximum over the records as well.
	for _, record := range supersededKeys {
		if record.Seq > seq {
			seq = record.Seq
		}
	}
	if seq == math.MaxUint64 {
		return nil, fmt.Errorf("claimed queue sequence exhausted in %s", dir)
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	claim := &controlClaimFile{Seq: seq + 1, ID: hex.EncodeToString(id[:])}
	claim.Path = filepath.Join(dir, fmt.Sprintf("%s%020d.%s", controlClaimPrefix, claim.Seq, claim.ID))
	if err := controlClaimRename(queuePath, claim.Path); err != nil {
		return nil, err
	}
	if err := syncControlClaimDir(dir); err != nil {
		// The rename has already made the batch recoverable: the file exists
		// under its claimed name, so the next start applies it. A directory
		// fsync that fails (EACCES, or a platform where it always does) must
		// not report the claim as failed, or the caller treats a renamed claim
		// as an unclaimed queue and an older queued value replays over the
		// newer socket write that was acknowledged in the meantime.
		tlog("[control] claimed %s as %s but could not sync %s: %s\n",
			filepath.Base(queuePath), filepath.Base(claim.Path), dir, err)
	}
	return claim, nil
}

func syncControlClaimDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// controlClaimDirScan is one read of the claim namespace. Claims are the names
// that parse completely, in sequence order. Invalid names carry the claim
// prefix but do not parse: they are reported by the caller and skipped, never
// allowed to wedge the queue. Highest is the highest sequence any name carries,
// valid or not, so a stray or truncated name can never cause a duplicate
// sequence later.
type controlClaimDirScan struct {
	Claims  []controlClaimFile
	Invalid []string
	Highest uint64
}

// scanControlClaimDir reads the claim namespace once. It never fails on a name
// it cannot parse: a hand-made or truncated name is the operator's file, not a
// reason to stop applying every later batch.
func scanControlClaimDir(dir string) (controlClaimDirScan, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return controlClaimDirScan{}, err
	}
	var scan controlClaimDirScan
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, controlClaimPrefix) {
			continue
		}
		if entry.IsDir() {
			// A directory in the claim namespace is not a batch. Report and
			// skip it before the planner tries to read it as a claim file.
			scan.Invalid = append(scan.Invalid, name)
			continue
		}
		rest := strings.TrimPrefix(name, controlClaimPrefix)
		parts := strings.Split(rest, ".")
		claim, ok := parseControlClaimName(dir, name, parts)
		seq, hasSeq := leadingClaimSeq(parts[0])
		// Below maxStrayClaimReservation every number is reserved. This
		// provider never issues a larger one, so there only a claim that could
		// still apply reserves it: neither a stray name such as
		// ...claimed.18446744073709551615.bad nor a well-formed name over a
		// truncated file may exhaust the counter.
		if hasSeq && seq > scan.Highest && (seq < maxStrayClaimReservation || ok && !isMalformedControlClaim(claim.Path)) {
			scan.Highest = seq
		}
		if !ok {
			scan.Invalid = append(scan.Invalid, name)
			continue
		}
		scan.Claims = append(scan.Claims, claim)
	}
	sort.Slice(scan.Claims, func(i, j int) bool {
		if scan.Claims[i].Seq != scan.Claims[j].Seq {
			return scan.Claims[i].Seq < scan.Claims[j].Seq
		}
		return scan.Claims[i].ID < scan.Claims[j].ID
	})
	return scan, nil
}

// leadingClaimSeq parses the sequence prefix of a claim name, accepting a run
// of digits of any length. A name this provider wrote carries twenty zero-padded
// digits; a hand-made name may carry fewer, and its number still must not be
// reused.
func leadingClaimSeq(s string) (uint64, bool) {
	if s == "" {
		return 0, false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	seq, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return seq, true
}

// parseControlClaimName validates one name against the exact claimed-file
// grammar. Invalid means the caller reports the name once and plans around it.
func parseControlClaimName(dir, name string, parts []string) (controlClaimFile, bool) {
	if len(parts) != 2 || len(parts[0]) != 20 || len(parts[1]) != 32 {
		return controlClaimFile{}, false
	}
	seq, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil || seq == 0 || fmt.Sprintf("%020d", seq) != parts[0] {
		return controlClaimFile{}, false
	}
	for _, c := range parts[1] {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return controlClaimFile{}, false
		}
	}
	return controlClaimFile{Path: filepath.Join(dir, name), Seq: seq, ID: parts[1]}, true
}

// listControlClaims orders claims by their durable sequence, never by their
// random IDs. A name that does not parse is skipped (and reported by the plan),
// not returned as an error: a stray name with the claim prefix must not stop
// every later batch from applying.
func listControlClaims(dir string) ([]controlClaimFile, error) {
	scan, err := scanControlClaimDir(dir)
	if err != nil {
		return nil, err
	}
	return scan.Claims, nil
}

// claimApplied requires the matching ID even below the high-water mark. A
// surviving file without a matching receipt must never be silently replayed.
func claimApplied(claim controlClaimFile, applied *controlAppliedClaims) (bool, error) {
	if applied == nil {
		return false, nil
	}
	for _, receipt := range applied.Receipts {
		if receipt.Seq == claim.Seq && receipt.ID == claim.ID {
			if claim.Seq > applied.HighWater {
				return false, fmt.Errorf("claim %s is above receipt high-water mark", claim.Path)
			}
			return true, nil
		}
	}
	if claim.Seq <= applied.HighWater {
		return false, fmt.Errorf("claim %s has no matching receipt", claim.Path)
	}
	return false, nil
}

// controlClaimBlocksFreshClaim reports whether an older claimed file stops a
// new batch from being claimed. A file that parses and is not receipted could
// still apply, so it blocks. A file that is provably malformed holds no value
// and does not block. A file that cannot be read at all is not provable either
// way, so it blocks and the caller gets the read error.
func controlClaimBlocksFreshClaim(claim controlClaimFile, applied *controlAppliedClaims) (bool, error) {
	if _, err := readControlClaimOps(claim.Path); err != nil {
		if isMalformedControlClaimErr(err) {
			return false, nil
		}
		if landed, aerr := claimApplied(claim, applied); aerr == nil && landed {
			return false, nil
		}
		return false, err
	}
	landed, err := claimApplied(claim, applied)
	if err != nil {
		return true, nil
	}
	return !landed, nil
}

// controlPlannedBatch is one batch a start would apply, as the read-only
// planner found it: a claimed file with its ops, or the fresh queue (Claim nil).
type controlPlannedBatch struct {
	Claim *controlClaimFile
	Ops   []pendingOp
	// Landed is set when the receipts prove a claimed batch already committed.
	// The merge only removes such a file; the seed ignores its ops.
	Landed  bool
	ReadErr error
}

// controlSkippedClaim is a claimed file the planner passed over because it is
// provably malformed: it does not parse as a list of overrides, so it can never
// be applied and it holds no value that could replay over a newer write. It
// stays on disk for inspection; later batches are applied in order past it.
type controlSkippedClaim struct {
	Path string
	Err  error
}

// isMalformedControlClaimErr reports whether an unreadable claimed file is
// provably malformed (a JSON syntax or type error) rather than unprovable (an
// I/O error, where the contents cannot be judged at all).
func isMalformedControlClaimErr(err error) bool {
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	return errors.As(err, &syntaxErr) || errors.As(err, &typeErr)
}

// isMalformedControlClaim reports whether the file at path is provably not a
// batch. A file that cannot be read is not proven either way.
func isMalformedControlClaim(path string) bool {
	_, err := readControlClaimOps(path)
	return err != nil && isMalformedControlClaimErr(err)
}

// controlOverlayPlan is what the queue and the claimed files hold, in the order
// a start applies them, computed without renaming, persisting or deleting
// anything. The merge executes the plan; the startup env seed folds it.
type controlOverlayPlan struct {
	Batches []controlPlannedBatch
	// Skipped holds the claimed files that are provably malformed and were
	// passed over: they hold no applicable value, so later batches are still
	// planned in sequence order.
	Skipped []controlSkippedClaim
	// Invalid holds names in the claim namespace that do not parse as a
	// claimed file. They are reported and ignored: they hold no batch this
	// provider wrote, and they must not stop the queue.
	Invalid []string
	// StopErr is set when the plan could not be completed: the file in
	// StopPath is left in place by the caller. Everything in Batches before
	// it is still in order.
	StopErr  error
	StopPath string
}

// controlQueueFile is the queue name inside a state directory. It is not
// resolved from the environment because the planner works on a directory a
// caller already resolved, so the seed can read the same files the merge will.
const controlQueueFile = "pending_overrides.json"

// planControlOverlay reads the claimed files in sequence order and then the
// fresh queue. It is the one place that decides what a start would apply, so
// the mutating merge and the read-only startup seed can never disagree about
// order or precedence. A claimed file with a matching receipt is planned as
// Landed; a file that cannot be read or cannot be proven applied stops the plan
// rather than being skipped, because applying a newer batch over an unresolved
// older one is how a value gets replayed out of order.
func planControlOverlay(dir string, applied *controlAppliedClaims) controlOverlayPlan {
	var plan controlOverlayPlan
	scan, err := scanControlClaimDir(dir)
	if err != nil {
		plan.StopErr = err
		plan.StopPath = dir
		return plan
	}
	plan.Invalid = scan.Invalid
	for _, claim := range scan.Claims {
		ops, err := readControlClaimOps(claim.Path)
		if err != nil {
			if isMalformedControlClaimErr(err) {
				// Provably malformed: it can never be applied, so it holds no
				// value that could replay. Leave it and plan past it.
				plan.Skipped = append(plan.Skipped, controlSkippedClaim{Path: claim.Path, Err: err})
				continue
			}
			if landed, aerr := claimApplied(claim, applied); aerr == nil && landed {
				claim := claim
				plan.Batches = append(plan.Batches, controlPlannedBatch{Claim: &claim, Landed: true, ReadErr: err})
				continue
			}
			plan.StopErr = err
			plan.StopPath = claim.Path
			return plan
		}
		landed, err := claimApplied(claim, applied)
		if err != nil {
			plan.StopErr = err
			plan.StopPath = claim.Path
			return plan
		}
		claim := claim
		if landed {
			// The receipt is enough to plan past a landed claim. Keep its
			// identity, not its decoded payload; the drain rereads one such file
			// at a time only if it needs to retry refusal archiving.
			plan.Batches = append(plan.Batches, controlPlannedBatch{Claim: &claim, Landed: true})
			continue
		}
		plan.Batches = append(plan.Batches, controlPlannedBatch{Claim: &claim, Ops: ops})
	}
	queuePath := filepath.Join(dir, controlQueueFile)
	data, err := readRegularControlFile(queuePath)
	if err != nil {
		if os.IsNotExist(err) {
			return plan
		}
		plan.StopErr = err
		plan.StopPath = queuePath
		return plan
	}
	var ops []pendingOp
	if err := json.Unmarshal(data, &ops); err != nil {
		plan.StopErr = fmt.Errorf("%s is malformed: %w", controlQueueFile, err)
		plan.StopPath = queuePath
		return plan
	}
	if ops == nil {
		plan.StopErr = fmt.Errorf("invalid %s", controlQueueFile)
		plan.StopPath = queuePath
		return plan
	}
	plan.Batches = append(plan.Batches, controlPlannedBatch{Ops: ops})
	return plan
}

// controlOverlayValues folds a plan onto a copy of values, in plan order, and
// returns the effective overlay. It applies nothing: a batch the receipts prove
// landed contributes nothing, a queued op a later socket write superseded
// contributes nothing, and a set or clear only changes the copy.
func controlOverlayValues(values map[string]string, plan controlOverlayPlan, superseded []supersededControlOp, supersededKeys []supersededKeyOp) map[string]string {
	out := make(map[string]string, len(values))
	for k, v := range values {
		out[k] = v
	}
	for _, batch := range plan.Batches {
		if batch.Landed {
			continue
		}
		for i, op := range batch.Ops {
			if validateQueuedControlOp(op) != nil {
				continue
			}
			if batch.Claim != nil && (controlSupersededSeen(superseded, *batch.Claim, i) ||
				controlKeySupersededSeen(supersededKeys, *batch.Claim, op.Key)) {
				continue
			}
			switch op.Op {
			case "set":
				out[op.Key] = op.Value
			case "clear":
				delete(out, op.Key)
			}
		}
	}
	return out
}

// controlClaimPath is the on-disk name a claim with this sequence and id has.
func controlClaimPath(dir string, seq uint64, id string) string {
	return filepath.Join(dir, fmt.Sprintf("%s%020d.%s", controlClaimPrefix, seq, id))
}

// readControlClaimOps reads one claimed batch. A file that is not a list of ops
// is an error: the caller leaves it in place rather than deleting a batch it
// could not read.
func readControlClaimOps(path string) ([]pendingOp, error) {
	data, err := readRegularControlFile(path)
	if err != nil {
		return nil, err
	}
	var ops []pendingOp
	if err := json.Unmarshal(data, &ops); err != nil {
		return nil, err
	}
	if ops == nil {
		return nil, fmt.Errorf("invalid claimed settings")
	}
	return ops, nil
}

func readRegularControlFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return io.ReadAll(f)
}

// removeControlClaim deletes a claimed file once its batch is committed or
// proven receipted, then syncs the directory so the delete is durable. A missing
// file is success: the delete may already have happened before a crash. The
// directory sync is not fatal - the file is gone either way, and the next start
// only has to find no file.
func removeControlClaim(dir, path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	// Best effort: the delete has happened, and the next start only has to
	// find no file. A failed sync is worth a line, not a refusal.
	if err := syncControlClaimDir(dir); err != nil {
		tlog("[control] removed the claimed queue file %s but could not sync %s: %s\n", path, dir, err)
	}
	return nil
}

// dropClaimedFile removes a committed or receipted claimed file and forgets its
// receipt: once the file is gone nothing can be replayed from it, and the
// high-water mark keeps the sequence monotonic without it. A receipt is only
// ever dropped for a file that is gone, so a file that survives keeps the
// receipt that proves it landed.
func (s *controlState) dropClaimedFile(claim controlClaimFile) error {
	if err := removeControlClaim(filepath.Dir(claim.Path), claim.Path); err != nil {
		return err
	}
	s.dropClaimReceipt(claim.Seq, claim.ID)
	s.dropSupersededOps(claim)
	return nil
}

// controlValuesSnapshot is the value map and the claim receipts as they were
// before a claimed batch was applied, kept for the rollback a failed persist
// needs: a later persist must never write this batch's values without its
// receipt, and the receipt high-water mark must not advance for a batch that did
// not commit either (a later start would then refuse to apply the surviving
// file).
type controlValuesSnapshot struct {
	values         map[string]string
	meta           map[string]configMeta
	claims         *controlAppliedClaims
	superseded     []supersededControlOp
	supersededKeys []supersededKeyOp
}

// snapshotValues copies values, meta and receipts under the read lock. The
// caller holds txMu, so no other transaction can change them while the snapshot
// is in use.
func (s *controlState) snapshotValues() controlValuesSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	snap := controlValuesSnapshot{
		values: make(map[string]string, len(s.values)),
		meta:   make(map[string]configMeta, len(s.meta)),
	}
	for k, v := range s.values {
		snap.values[k] = v
	}
	for k, m := range s.meta {
		snap.meta[k] = m
	}
	if s.appliedClaims != nil {
		snap.claims = &controlAppliedClaims{
			HighWater: s.appliedClaims.HighWater,
			Receipts:  append([]controlClaimReceipt(nil), s.appliedClaims.Receipts...),
		}
	}
	snap.superseded = append([]supersededControlOp(nil), s.superseded...)
	snap.supersededKeys = append([]supersededKeyOp(nil), s.supersededKeys...)
	return snap
}

// restoreValues puts the value map, meta and receipts back the way
// snapshotValues found them. The batch's values, provenance and receipt are
// undone together; the passthrough sections are untouched because a batch never
// writes them.
func (s *controlState) restoreValues(snap controlValuesSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values = snap.values
	s.meta = snap.meta
	s.appliedClaims = snap.claims
	s.superseded = snap.superseded
	s.supersededKeys = snap.supersededKeys
}

// opSuperseded reports whether a socket mutation that persisted a value after
// this op was read wrote the same key, so the op must not be applied. It checks
// the exact (seq, id, index) records and the key-and-sequence records; the
// latter covers a claimed file that could not be read when the write landed.
func (s *controlState) opSuperseded(claim controlClaimFile, index int, op pendingOp) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, record := range s.superseded {
		if record.Seq == claim.Seq && record.ID == claim.ID && record.Index == index {
			return true
		}
	}
	for _, record := range s.supersededKeys {
		if record.Key == op.Key && claim.Seq <= record.Seq {
			return true
		}
	}
	return false
}

// supersedeKeysBySeq records that each key was written after every claim up to
// bound. Unlike the (seq, id, index) records it needs no readable claim file:
// any op for a key in a claim at or below the bound is dead on replay.
func (s *controlState) supersedeKeysBySeq(keys map[string]bool, bound uint64) (recorded int) {
	if len(keys) == 0 {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range keys {
		found := false
		for i := range s.supersededKeys {
			if s.supersededKeys[i].Key != key {
				continue
			}
			if bound > s.supersededKeys[i].Seq {
				s.supersededKeys[i].Seq = bound
			}
			found = true
			break
		}
		if !found {
			s.supersededKeys = append(s.supersededKeys, supersededKeyOp{Key: key, Seq: bound})
			recorded++
		}
	}
	return recorded
}

// pruneSupersededKeys forgets records no surviving claimed file can still need:
// a record for sequence S is useful only while a claim at or below S exists,
// and a file that is gone can never replay. A directory it cannot read keeps
// every record.
func (s *controlState) pruneSupersededKeys(dir string) {
	scan, err := scanControlClaimDir(dir)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.supersededKeys[:0]
	for _, record := range s.supersededKeys {
		needed := false
		for _, claim := range scan.Claims {
			if claim.Seq <= record.Seq {
				needed = true
				break
			}
		}
		if needed {
			kept = append(kept, record)
		}
	}
	s.supersededKeys = kept
}

// controlKeySupersededSeen reports whether a key in a claimed batch is dead
// because a socket write recorded it after the batch's sequence.
func controlKeySupersededSeen(list []supersededKeyOp, claim controlClaimFile, key string) bool {
	for _, record := range list {
		if record.Key == key && claim.Seq <= record.Seq {
			return true
		}
	}
	return false
}

// claimSeqBound returns the highest claim sequence that exists or could exist:
// the high-water mark, every receipt, and every on-disk name (malformed ones
// included). hasClaim reports whether a surviving claimed file is at or below
// it, so the caller knows a record has something to cover.
//
// A directory it cannot list is an error, not an empty namespace: the caller
// needs the listing as proof that nothing older survives. ReadDir needs a file
// descriptor, so a busy provider can hit EMFILE, and EACCES or an NFS hiccup can
// fail it too; one retry keeps a transient failure from refusing a write.
func (s *controlState) claimSeqBound(dir string) (bound uint64, hasClaim bool, err error) {
	if receipts := s.claimReceipts(); receipts != nil {
		bound = receipts.HighWater
		for _, receipt := range receipts.Receipts {
			if receipt.Seq > bound {
				bound = receipt.Seq
			}
		}
	}
	scan, err := scanControlClaimDir(dir)
	if err != nil {
		scan, err = scanControlClaimDir(dir)
	}
	if err != nil {
		return bound, false, err
	}
	if scan.Highest > bound {
		bound = scan.Highest
	}
	return bound, len(scan.Claims) > 0, nil
}

// supersedeUnappliedOps records, under the lock, every op the drain could not
// commit whose key this mutation is about to write. The record is durable with
// the mutation's own persist: the acknowledged value and the proof that the
// older queued op for that key is dead land in the same envelope, so a crash
// between them cannot resurrect the op.
func (s *controlState) supersedeUnappliedOps(keys map[string]bool, unapplied []controlUnappliedQueuedOp) (recorded int) {
	if len(unapplied) == 0 || len(keys) == 0 {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, queued := range unapplied {
		if queued.Claim == nil || !keys[queued.Op.Key] {
			// The fresh queue is superseded by rewriting the file (the
			// caller does that before this); only a claimed batch can outlive
			// the write with a (seq, index) identity.
			continue
		}
		if controlSupersededSeen(s.superseded, *queued.Claim, queued.Index) {
			continue
		}
		s.superseded = append(s.superseded, supersededControlOp{
			Seq:   queued.Claim.Seq,
			ID:    queued.Claim.ID,
			Index: queued.Index,
			Key:   queued.Op.Key,
		})
		recorded++
	}
	return recorded
}

func controlSupersededSeen(list []supersededControlOp, claim controlClaimFile, index int) bool {
	for _, op := range list {
		if op.Seq == claim.Seq && op.ID == claim.ID && op.Index == index {
			return true
		}
	}
	return false
}

// pruneSupersededOps forgets the records whose claimed file is gone: nothing
// can replay from a file that no longer exists, and the batch's receipt (or its
// removal) is the durable proof that it landed.
func (s *controlState) pruneSupersededOps(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.superseded[:0]
	for _, op := range s.superseded {
		if !controlClaimGone(controlClaimPath(dir, op.Seq, op.ID)) {
			kept = append(kept, op)
		}
	}
	s.superseded = kept
}

func controlClaimGone(path string) bool {
	_, err := controlClaimStat(path)
	return err != nil && errors.Is(err, fs.ErrNotExist)
}

// controlSupersededSnapshot is the supersession lists as a mutation found them,
// kept so a failed persist can drop the records the mutation's own persist never
// wrote: a record that outlived a value nobody wrote would drop the queued op
// without a replacement.
type controlSupersededSnapshot struct {
	ops  []supersededControlOp
	keys []supersededKeyOp
}

// supersededSnapshot copies the supersession lists so a mutation whose own
// persist fails can put them back.
func (s *controlState) supersededSnapshot() controlSupersededSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return controlSupersededSnapshot{
		ops:  append([]supersededControlOp(nil), s.superseded...),
		keys: append([]supersededKeyOp(nil), s.supersededKeys...),
	}
}

// restoreSuperseded puts the records back the way a failed persist found them.
func (s *controlState) restoreSuperseded(snap controlSupersededSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.superseded = snap.ops
	s.supersededKeys = snap.keys
}

// dropSupersededOps forgets every record for one claimed file, called when the
// file is removed after its batch committed.
func (s *controlState) dropSupersededOps(claim controlClaimFile) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.superseded[:0]
	for _, op := range s.superseded {
		if op.Seq == claim.Seq && op.ID == claim.ID {
			continue
		}
		kept = append(kept, op)
	}
	s.superseded = kept
}

// claimReceipts returns a copy of the receipts for the claim sequence
// assignment. The caller must not hold txMu: claimControlQueue runs before the
// batch transaction.
func (s *controlState) claimReceipts() *controlAppliedClaims {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.appliedClaims == nil {
		return nil
	}
	return &controlAppliedClaims{
		HighWater: s.appliedClaims.HighWater,
		Receipts:  append([]controlClaimReceipt(nil), s.appliedClaims.Receipts...),
	}
}

// recordClaimReceipt marks the batch committed. It is called under txMu, before
// the persist that writes the receipt, so values and receipt land together.
func (s *controlState) recordClaimReceipt(seq uint64, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.appliedClaims == nil {
		s.appliedClaims = &controlAppliedClaims{}
	}
	if seq > s.appliedClaims.HighWater {
		s.appliedClaims.HighWater = seq
	}
	for _, receipt := range s.appliedClaims.Receipts {
		if receipt.Seq == seq && receipt.ID == id {
			return
		}
	}
	s.appliedClaims.Receipts = append(s.appliedClaims.Receipts, controlClaimReceipt{Seq: seq, ID: id})
}

// dropClaimReceipt forgets one receipt, for the rollback after a failed
// persist: nothing was committed, so the receipt must not outlive the attempt.
func (s *controlState) dropClaimReceipt(seq uint64, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.appliedClaims == nil {
		return
	}
	kept := s.appliedClaims.Receipts[:0]
	for _, receipt := range s.appliedClaims.Receipts {
		if receipt.Seq == seq && receipt.ID == id {
			continue
		}
		kept = append(kept, receipt)
	}
	s.appliedClaims.Receipts = kept
}

// pruneClaimReceipts forgets the receipts whose claimed file no longer exists.
// The high-water mark keeps the sequence monotonic, and a receipt is only ever
// dropped for a file that is gone, so nothing that has to be recognized can be
// forgotten. It does not persist: the next persist writes the pruned list.
func (s *controlState) pruneClaimReceipts(dir string) (dropped int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.appliedClaims == nil {
		return 0
	}
	kept := s.appliedClaims.Receipts[:0]
	for _, receipt := range s.appliedClaims.Receipts {
		if !controlClaimGone(controlClaimPath(dir, receipt.Seq, receipt.ID)) {
			kept = append(kept, receipt)
			continue
		}
		dropped++
	}
	s.appliedClaims.Receipts = kept
	return dropped
}
