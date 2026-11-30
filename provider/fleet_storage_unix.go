//go:build linux || darwin

// `provider fleet storage` prepares, on the operator's own machine, the private
// journal directories mainnet fleet writes open and the one owner-local
// declaration that names them. Each directory goes through the same offline plan
// and apply by the owner-custody preparation dispatcher: an exact pinned request, an
// exact pinned plan, its control journal and its physical checkpoints. request
// only writes those inputs from what the operator states; it enrolls nothing.
// No RPC, signing key, manifest or runtime owner is reachable from here.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/docopt/docopt-go"
	"golang.org/x/sys/unix"

	"github.com/urnetwork/connect/durablesys"
	"github.com/urnetwork/connect/durablevolume"
	"github.com/urnetwork/connect/internal/durablepath"
)

const (
	fleetStorageRequestSchema = "urnetwork-fleet-storage-request-v1"
	fleetStoragePlanSchema    = "urnetwork-fleet-storage-plan-v1"
	fleetStorageResultSchema  = "urnetwork-fleet-storage-result-v1"

	// The private metadata beside the journals: never inside one.
	fleetStorageCustodyDirectory = "fleet-custody"
	fleetStorageRequestFile      = "preparation-request.json"
	fleetStoragePlanFile         = "preparation-plan.json"
	fleetStorageDeclarationFile  = "durable-volumes.json"

	// Admission floors, room for the largest journals both formats can hold.
	fleetStorageMinAvailableBytes  = 128 * 1024 * 1024
	fleetStorageMinAvailableInodes = 16 * 1024

	// The former-writer fence's own bound on its evidence.
	fleetStorageMaxEvidenceBytes = 8192
	fleetStorageMaxFileBytes     = 1024 * 1024
	// The member apply reads the former-writer fence under this bound, before it
	// decodes it: preparationAdmission fence in
	// durablevolume/preparation_plan_linux.go reads it with 64*1024. A fence over
	// it is refused by that member after the other root is enrolled, so the
	// preflight holds the same bound.
	fleetStorageMaxFenceBytes = 64 * 1024
	// A control journal's first record is bounded well below the library's
	// per-record limit; only that record is read here.
	fleetStorageMaxControlHeaderBytes = 64 * 1024
)

// What preparing one journal directory may cost. These bound preparation only;
// each journal's capacity is its fixed format.
var fleetStorageLimits = durablevolume.PreparationLimits{MaxEntries: 16, MaxBytes: 1024 * 1024, MaxDepth: 4, MaxOwnerAttributes: 4, MaxOwnerAttributeBytes: 16 * 1024, MaxPlanBytes: fleetStorageMaxFileBytes}

// One directory a fleet write opens, and the only owner that may prepare it:
// register opens both, and publish, bind and revoke the recovery journal alone.
type fleetStorageMember struct {
	kind   string
	root   string
	files  string
	inputs any
	pinned func(*fleetStorageCover) *durablevolume.Reference
}

func (self fleetStorageMember) fileNamed(name string) string {
	return filepath.Join(self.files, name)
}

func fleetStorageMembers(stateDir string) []fleetStorageMember {
	custody := filepath.Join(stateDir, fleetStorageCustodyDirectory)
	return []fleetStorageMember{
		{
			kind: "fleet-recovery", root: filepath.Join(stateDir, "fleet-mainnet-recovery"), files: filepath.Join(custody, "recovery"),
			inputs: minerStoragePreparationScope{Schema: "urnetwork-miner-snapshot-preparation-v1", Name: "journal.json", MaximumBytes: fleetRecoveryMaxBytes, MaximumRecords: fleetRecoveryMaxRecords, MaximumRawRecordBytes: fleetRecoveryMaxRaw, MaximumManifestBytes: 256 * 1024},
			pinned: func(cover *fleetStorageCover) *durablevolume.Reference { return &cover.Recovery },
		},
		{
			kind: fleetNativeJournalPreparationKind, root: filepath.Join(stateDir, "fleet-native"), files: filepath.Join(custody, "native"),
			inputs: freshFleetNativeJournalPreparationScope(),
			pinned: func(cover *fleetStorageCover) *durablevolume.Reference { return &cover.Native },
		},
	}
}

// The one file an operator pins at each step. It names each directory's request
// or plan by exact digest, and each of those is still checked on its own.
type fleetStorageCover struct {
	Schema string `json:"schema"`
	// On a plan, the request it was made from.
	Request  *durablevolume.Reference `json:"request,omitempty"`
	Recovery durablevolume.Reference  `json:"recovery"`
	Native   durablevolume.Reference  `json:"native"`
}

// What apply returns: the flags every fleet write takes.
type fleetStorageResult struct {
	Schema      string                  `json:"schema"`
	Plan        durablevolume.Reference `json:"plan"`
	Declaration durablevolume.Reference `json:"declaration"`
	Roots       []string                `json:"roots"`
}

// The fixed fresh adapters the owner-custody preparation dispatcher uses, with
// its owner-local scope. No restore adapter: retained or unknown history is never
// prepared here, and the shared planner refuses a restore request without one.
func fleetStorageAdapter() durablevolume.PreparationAdapter {
	return durablevolume.PreparationAdapter{
		Build: func(ctx context.Context, staging *os.File, name string, owner durablevolume.PreparationOwner) (durablevolume.PreparationOwnerPlan, error) {
			if owner.Kind == fleetNativeJournalPreparationKind {
				return buildFreshNativeJournalPreparation(ctx, staging, name, owner)
			}
			return BuildFreshStoragePreparation(ctx, staging, name, owner, true)
		},
		Inspect: func(ctx context.Context, root *os.File, owner durablevolume.PreparationOwnerPlan) ([]durablevolume.PreparedAttribute, error) {
			if owner.Owner.Kind == fleetNativeJournalPreparationKind {
				return inspectFreshNativeJournalPreparation(ctx, root, owner)
			}
			return InspectFreshStoragePreparation(ctx, root, owner, true)
		},
	}
}

// fleetStorage implements `provider fleet storage request|plan|apply`.
func fleetStorage(ctx context.Context, opts docopt.Opts, stdout, stderr io.Writer) error {
	stateDir, err := providerStateDir()
	if err != nil {
		return err
	}
	switch {
	case mustBoolOpt(opts, "request"):
		return fleetStorageRequest(opts, stateDir, stdout, stderr)
	case mustBoolOpt(opts, "plan"):
		return fleetStoragePlan(ctx, opts, stateDir, stdout, stderr)
	case mustBoolOpt(opts, "apply"):
		return fleetStorageApply(ctx, opts, stateDir, stdout, stderr)
	}
	return errors.New("unknown fleet storage command")
}

// A separator boundary keeps one sibling prefix from admitting another.
func fleetStorageBeneath(parent, path string) bool {
	return parent == "/" && filepath.IsAbs(path) || path == parent || strings.HasPrefix(path, parent+"/")
}

func fleetStorageDigest(raw []byte) string {
	digest := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(digest[:])
}

// Reads at most fleetStorageMaxFileBytes of a regular file. A retained name that
// is a FIFO would block a plain read, and a file that grew after it was stated
// must not pass as the bytes that were pinned.
func fleetStorageReadFile(path string) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	raw, err := io.ReadAll(io.LimitReader(file, fleetStorageMaxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if fleetStorageMaxFileBytes < len(raw) {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, fleetStorageMaxFileBytes)
	}
	return raw, nil
}

// Reads exact bytes the operator pinned. The digest is what authenticates them;
// the shared preparation stage still applies its own protected read to each file
// it is handed.
func fleetStorageRead(reference durablevolume.Reference) ([]byte, error) {
	if !filepath.IsAbs(reference.Path) || filepath.Clean(reference.Path) != reference.Path {
		return nil, fmt.Errorf("%q: give the absolute path", reference.Path)
	}
	raw, err := fleetStorageReadFile(reference.Path)
	if err != nil {
		return nil, err
	}
	if fleetStorageDigest(raw) != reference.Sha256 {
		return nil, fmt.Errorf("%s: bytes differ from the accepted sha256: digest", reference.Path)
	}
	return raw, nil
}

// Reads one pinned cover of the expected schema.
func fleetStorageReadCover(reference durablevolume.Reference, schema string) (*fleetStorageCover, error) {
	raw, err := fleetStorageRead(reference)
	if err != nil {
		return nil, err
	}
	var cover fleetStorageCover
	if err := fleetRecoveryDecode(raw, &cover); err != nil {
		return nil, fmt.Errorf("%s: %w", reference.Path, err)
	}
	if cover.Schema != schema {
		return nil, fmt.Errorf("%s is not a %s file", reference.Path, schema)
	}
	return &cover, nil
}

// A directory entry is durable once its parent is synced. A retry that finds the
// same name syncs it again, so a lost acknowledgement after a failed sync is
// repaired by repeating the command.
func fleetStorageSyncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	defer directory.Close()
	if err := directory.Sync(); err != nil {
		return &os.PathError{Op: "sync", Path: path, Err: err}
	}
	return nil
}

// A published name holds complete bytes and never changes. Repeating the same
// bytes is a lost acknowledgement, and anything else is refused.
func fleetStoragePublish(path string, raw []byte) error {
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer directory.Close()
	syncDirectory := func() error {
		if err := directory.Sync(); err != nil {
			return &os.PathError{Op: "sync", Path: filepath.Dir(path), Err: err}
		}
		return nil
	}
	published := func() (bool, error) {
		existing, err := fleetStorageReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !bytes.Equal(existing, raw) {
			return false, fmt.Errorf("%s already exists with other contents", path)
		}
		return true, nil
	}
	if done, err := published(); done || err != nil {
		if err != nil {
			return err
		}
		// An earlier run may have renamed the same bytes and stopped before its
		// directory sync, so acknowledging them repeats that sync.
		return syncDirectory()
	}
	file, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".next-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(raw)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	err = durablesys.RenameNoReplace(int(directory.Fd()), filepath.Base(file.Name()), int(directory.Fd()), filepath.Base(path))
	runtime.KeepAlive(directory)
	if errors.Is(err, unix.EEXIST) {
		// Another publisher's name is acknowledged only when its bytes are the
		// same, and its directory entry is synced here as well.
		done, publishedErr := published()
		if publishedErr != nil {
			return publishedErr
		}
		if done {
			return syncDirectory()
		}
	}
	if err != nil {
		return &os.PathError{Op: "publish", Path: path, Err: err}
	}
	return syncDirectory()
}

func fleetStorageReport(stdout io.Writer, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if n, err := stdout.Write(raw); err != nil || n != len(raw) {
		return fmt.Errorf("fleet storage report was not fully delivered: %w", errors.Join(io.ErrShortWrite, err))
	}
	return nil
}

// A directory is created private or must already be. An operator's mode is never
// changed from here, and an alias of another directory is never followed.
func fleetStoragePrivateDirectory(path string) error {
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return fmt.Errorf("%s must be a private directory: chmod 700, or use another URNETWORK_STATE_DIR", path)
	}
	// The new entry is not durable until its parent is synced. An exact retry
	// finds the directory already there and syncs it then.
	if err := fleetStorageSyncDirectory(filepath.Dir(path)); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// An existing journal directory may only be empty, so nothing is written for
// history that can't be prepared as new. The planner checks this again.
func fleetStorageFreshRoot(path string) error {
	entries, err := os.ReadDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("%s already holds files, so it can't be prepared as new. A mainnet journal must continue where it is, and testnet records can stay: for those, use another URNETWORK_STATE_DIR", path)
	}
	return nil
}

// The request step writes what the operator states about this machine. Nothing
// here proves it: the plan checks the facts, and only the operator can know that
// no other machine holds this fleet's signing state.
func fleetStorageRequest(opts docopt.Opts, stateDir string, stdout, stderr io.Writer) error {
	if !mustBoolOpt(opts, "--former-writers-stopped") || !mustBoolOpt(opts, "--no-previous-owner-state") {
		return errors.New("fleet storage request needs both --former-writers-stopped and --no-previous-owner-state: only you can state them")
	}
	evidence := fleetOpt(opts, "--evidence")
	if evidence == "" || fleetStorageMaxEvidenceBytes < len(evidence) {
		return fmt.Errorf("--evidence must say what you checked, in at most %d bytes", fleetStorageMaxEvidenceBytes)
	}
	mount := fleetOpt(opts, "--mount_path")
	if !filepath.IsAbs(mount) || filepath.Clean(mount) != mount {
		return fmt.Errorf("--mount_path %q must be the absolute mount point", mount)
	}
	if !fleetStorageBeneath(mount, stateDir) {
		return fmt.Errorf("the state directory %s is not below --mount_path %s. Run this with URNETWORK_STATE_DIR set to its physical path below that mount, and use the same value on every fleet write. On macOS the data volume is /System/Volumes/Data, so that is /System/Volumes/Data%s", stateDir, mount, stateDir)
	}
	if info, err := os.Lstat(stateDir); err != nil || !info.IsDir() {
		return errors.Join(fmt.Errorf("the state directory %s must already exist as a real directory: mkdir -m 700 it, or set URNETWORK_STATE_DIR", stateDir), err)
	}
	custody := filepath.Join(stateDir, fleetStorageCustodyDirectory)
	coverPath := filepath.Join(custody, fleetStorageRequestFile)
	if raw, err := fleetStorageReadFile(coverPath); err == nil {
		// The message names a reference, so the entry it names is made durable
		// first: an earlier run may have renamed it and stopped before its sync.
		if err := fleetStorageSyncDirectory(custody); err != nil {
			return err
		}
		return fmt.Errorf("a request already exists. To use it: provider fleet storage plan --request=%s --request-sha256=%s. To start over, before any apply has run, remove %s", fleetShellQuote(coverPath), fleetStorageDigest(raw), fleetShellQuote(custody))
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	members := fleetStorageMembers(stateDir)
	for _, member := range members {
		if err := fleetStorageFreshRoot(member.root); err != nil {
			return err
		}
	}
	if err := fleetStoragePrivateDirectory(custody); err != nil {
		return err
	}
	cover := fleetStorageCover{Schema: fleetStorageRequestSchema}
	for _, member := range members {
		for _, path := range []string{member.root, member.files, member.fileNamed("staging")} {
			if err := fleetStoragePrivateDirectory(path); err != nil {
				return err
			}
		}
		var root unix.Stat_t
		if err := unix.Lstat(member.root, &root); err != nil {
			return &os.PathError{Op: "lstat", Path: member.root, Err: err}
		}
		fence, err := json.MarshalIndent(durablevolume.PreparationFence{Schema: durablevolume.PreparationFenceSchema, RootPath: member.root, RootInode: root.Ino, Purpose: "fresh", FormerWritersStopped: true, NoPreviousOwnerState: true, Evidence: evidence}, "", "  ")
		if err != nil {
			return err
		}
		fence = append(fence, '\n')
		fencePath := member.fileNamed("former-writer.json")
		inputs, err := json.Marshal(member.inputs)
		if err != nil {
			return err
		}
		raw, err := json.MarshalIndent(durablevolume.PreparationRequest{
			Schema: durablevolume.PreparationRequestSchema, Purpose: "fresh", Scope: "owner-local",
			MountPath: mount, FilesystemUuid: fleetOpt(opts, "--filesystem_uuid"), FilesystemType: fleetOpt(opts, "--filesystem_type"),
			MinAvailableBytes: fleetStorageMinAvailableBytes, MinAvailableInodes: fleetStorageMinAvailableInodes,
			RootPath: member.root, MarkerPath: member.fileNamed("identity"), LeasePath: member.fileNamed("root.lease"),
			DeclarationPath: member.fileNamed(fleetStorageDeclarationFile), ControlPath: member.fileNamed("preparation.jsonl"), StagingDirectory: member.fileNamed("staging"),
			FormerWriterFence: durablevolume.Reference{Path: fencePath, Sha256: fleetStorageDigest(fence)},
			Limits:            fleetStorageLimits,
			Owners:            []durablevolume.PreparationOwner{{Kind: member.kind, RelativePath: ".", Purpose: "fresh", Inputs: inputs}},
		}, "", "  ")
		if err != nil {
			return err
		}
		raw = append(raw, '\n')
		requestPath := member.fileNamed(fleetStorageRequestFile)
		for _, file := range []struct {
			path string
			raw  []byte
		}{{fencePath, fence}, {requestPath, raw}} {
			if err := fleetStoragePublish(file.path, file.raw); err != nil {
				return fmt.Errorf("%w. To start over, before any apply has run, remove %s", err, fleetShellQuote(custody))
			}
		}
		*member.pinned(&cover) = durablevolume.Reference{Path: requestPath, Sha256: fleetStorageDigest(raw)}
	}
	raw, err := json.MarshalIndent(cover, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := fleetStoragePublish(coverPath, raw); err != nil {
		return err
	}
	reference := durablevolume.Reference{Path: coverPath, Sha256: fleetStorageDigest(raw)}
	if err := fleetStorageReport(stdout, reference); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "Wrote a request for %s and %s. Read it, then:\n  provider fleet storage plan --request=%s --request-sha256=%s\n", members[0].root, members[1].root, fleetShellQuote(reference.Path), reference.Sha256)
	return nil
}

// A fleet write opens one fixed path per format, so a request for anything else
// could never admit it. The state directory must be the one the request names.
func fleetStorageCheckMember(member fleetStorageMember, requestBytes []byte) error {
	var request durablevolume.PreparationRequest
	if err := json.Unmarshal(requestBytes, &request); err != nil {
		return err
	}
	if request.RootPath != member.root {
		return fmt.Errorf("this prepares %s, but fleet writes here open %s: use the URNETWORK_STATE_DIR the request was made with", request.RootPath, member.root)
	}
	if len(request.Owners) != 1 || request.Owners[0].Kind != member.kind {
		return fmt.Errorf("%s holds only a %s journal, as its one owner", member.root, member.kind)
	}
	// Each member's custody files have fixed names in its own folder. A request
	// that names the combined declaration, or a file of the other member, plans
	// cleanly, but its apply can only refuse after the first root is enrolled.
	// So every custody path must be the one the request command writes.
	for _, path := range []struct {
		requested, expected string
	}{
		{request.MarkerPath, member.fileNamed("identity")},
		{request.LeasePath, member.fileNamed("root.lease")},
		{request.DeclarationPath, member.fileNamed(fleetStorageDeclarationFile)},
		{request.ControlPath, member.fileNamed("preparation.jsonl")},
		{request.StagingDirectory, member.fileNamed("staging")},
		{request.FormerWriterFence.Path, member.fileNamed("former-writer.json")},
	} {
		if path.requested != path.expected {
			return fmt.Errorf("the request for %s names %s, where the request command writes %s: use the request it wrote", member.root, path.requested, path.expected)
		}
	}
	// The command writes the fleet floors into every request it makes. A request
	// below them would lower the admission every runtime open checks, so it is
	// refused here. A zero reserve is refused as well: the declaration loader
	// rejects it only inside the member apply, after an earlier member has been
	// prepared.
	if request.MinAvailableBytes < fleetStorageMinAvailableBytes ||
		request.MinAvailableInodes < fleetStorageMinAvailableInodes {
		return fmt.Errorf("%s reserves %d bytes and %d inodes, below the fleet floors of %d bytes and %d inodes", member.root, request.MinAvailableBytes, request.MinAvailableInodes, fleetStorageMinAvailableBytes, fleetStorageMinAvailableInodes)
	}
	return nil
}

// A document is read the way the library reads its own: unknown fields,
// duplicate keys and trailing input are refused before anything is planned. The
// library's decoder is durablevolume decodeStrict (config.go), which makes the
// same three refusals.
func fleetStorageDecodeStrict(path string, raw []byte, target any) error {
	if err := fleetRecoveryDecode(raw, target); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var document json.RawMessage
	if err := decoder.Decode(&document); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s has trailing input", path)
	}
	return nil
}

// A plan the apply path would refuse is refused here, for both members, before
// either journal is touched. Every check below reads the plan and its request
// alone, so it holds for a plan re-pinned after the cover was made. The apply's
// own read-only plan check then covers the staged source census.
func fleetStorageCheckPlan(member fleetStorageMember, request durablevolume.Reference, path string, raw []byte) error {
	var plan durablevolume.PreparationPlan
	if err := fleetStorageDecodeStrict(path, raw, &plan); err != nil {
		return err
	}
	if plan.Schema != durablevolume.PreparationPlanSchema || plan.RestartAuthorized {
		return fmt.Errorf("%s is not a fresh preparation plan", path)
	}
	if plan.Request != request {
		return fmt.Errorf("%s was planned from another request", path)
	}
	if plan.RequestSha256 != request.Sha256 || fleetStorageDigest(plan.RequestBytes) != plan.RequestSha256 {
		return fmt.Errorf("%s does not carry the accepted request", path)
	}
	if len(plan.Nonce) != 32 || len(plan.Generation) != durablevolume.RootGenerationBytes || len(plan.Marker) != 32 || len(plan.Lease) != 32 {
		return fmt.Errorf("%s does not carry a complete plan identity", path)
	}
	if err := fleetStorageCheckMember(member, plan.RequestBytes); err != nil {
		return err
	}
	var requestValue durablevolume.PreparationRequest
	if err := fleetRecoveryDecode(plan.RequestBytes, &requestValue); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if len(plan.Owners) != len(requestValue.Owners) {
		return fmt.Errorf("%s plans %d owners, and the request names %d", path, len(plan.Owners), len(requestValue.Owners))
	}
	for index, owner := range plan.Owners {
		if owner.StagingName != fmt.Sprintf("preparation-%s-%02d", hex.EncodeToString(plan.Nonce), index) || !fleetStorageSameOwner(owner.Owner, requestValue.Owners[index]) {
			return fmt.Errorf("%s plans an owner scope the request does not name", path)
		}
	}
	relative, staged := map[string]bool{}, map[string]bool{}
	for _, source := range plan.Sources {
		if relative[source.File.Path] || staged[source.Path] {
			return fmt.Errorf("%s source paths are duplicated: %s is named twice", path, source.File.Path)
		}
		relative[source.File.Path], staged[source.Path] = true, true
	}
	return nil
}

// Owners are compared as the apply path compares them: the exact scope, with the
// inputs in one compact form.
func fleetStorageSameOwner(planned, requested durablevolume.PreparationOwner) bool {
	if planned.Kind != requested.Kind || planned.RelativePath != requested.RelativePath || planned.Purpose != requested.Purpose {
		return false
	}
	var left, right bytes.Buffer
	if json.Compact(&left, planned.Inputs) != nil || json.Compact(&right, requested.Inputs) != nil {
		return false
	}
	return bytes.Equal(left.Bytes(), right.Bytes())
}

// The control journal a member apply opens names the plan it belongs to in its
// first record, before any target mutation. The library writes it as
// preparationControlHeader with the accepted plan's digest
// (durablevolume/preparation_apply_linux.go) under this schema, and reads it back
// through the same names there.
const fleetStorageControlSchema = "urnetwork-storage-preparation-control-v1"

// Reads the plan digest the control journal at path records, or "" when there is
// no journal there. Only the first record is read, and only its two fields: the
// member apply authenticates the whole journal itself.
func fleetStorageControlPlan(path string) (string, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return "", nil
	}
	if err != nil {
		return "", &os.PathError{Op: "open", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	raw, err := io.ReadAll(io.LimitReader(file, fleetStorageMaxControlHeaderBytes))
	if err != nil {
		return "", err
	}
	line, _, _ := bytes.Cut(raw, []byte("\n"))
	var header struct {
		Schema     string `json:"schema"`
		PlanSha256 string `json:"plan_sha256"`
	}
	// A torn or foreign first record records no progress this plan can continue.
	if err := json.Unmarshal(line, &header); err != nil || header.Schema != fleetStorageControlSchema {
		return "", nil
	}
	return header.PlanSha256, nil
}

// The member apply validates its former-writer fence before its first write, but
// only inside that member, and the check is unexported: preparationAdmission
// fence, with fenceRootMatches for the root identity, in
// durablevolume/preparation_plan_linux.go and preparation_root_linux.go. That
// read is bounded at fleetStorageMaxFenceBytes, below this preflight's
// pinned-file read, so a fence over the bound refuses the whole command here
// rather than inside the member after the other root is enrolled. The same field
// checks are made here, for every member, so a fence whose contents were replaced
// and re-pinned refuses the whole command while both roots are still as fresh as
// they were. If the library exports this check, call it here instead.
func fleetStorageCheckFence(member fleetStorageMember, request durablevolume.PreparationRequest) error {
	path := request.FormerWriterFence.Path
	raw, err := fleetStorageRead(request.FormerWriterFence)
	if err != nil {
		return fmt.Errorf("former-writer fence for %s: %w", member.root, err)
	}
	if fleetStorageMaxFenceBytes < len(raw) {
		return fmt.Errorf("former-writer fence for %s: %s is %d bytes and the member apply reads at most %d of them, so that apply would refuse this fence after the other root is enrolled. The request command writes that fence", member.root, path, len(raw), fleetStorageMaxFenceBytes)
	}
	var fence durablevolume.PreparationFence
	if err := fleetStorageDecodeStrict(path, raw, &fence); err != nil {
		return fmt.Errorf("former-writer fence for %s: %w", member.root, err)
	}
	fenceRoot := request.RootPath
	if request.RootCreation == "create-private" {
		fenceRoot = filepath.Dir(request.RootPath)
	}
	var observed unix.Stat_t
	if err := unix.Lstat(fenceRoot, &observed); err != nil {
		return &os.PathError{Op: "lstat", Path: fenceRoot, Err: err}
	}
	matches := fence.ParentInode == 0 && fence.RootInode == observed.Ino
	if request.RootCreation == "create-private" {
		matches = fence.RootInode == 0 && fence.ParentInode != 0 && fence.ParentInode == observed.Ino
	}
	fresh := request.Purpose == "fresh" && fence.NoPreviousOwnerState && !fence.NoPreviousTargetState
	restore := request.Purpose == "restore" && !fence.NoPreviousOwnerState && fence.NoPreviousTargetState
	if fence.Schema != durablevolume.PreparationFenceSchema || fence.RootPath != request.RootPath || !matches ||
		fence.Purpose != request.Purpose || !fence.FormerWritersStopped || !fresh && !restore ||
		strings.TrimSpace(fence.Evidence) == "" || fleetStorageMaxEvidenceBytes < len(fence.Evidence) {
		return fmt.Errorf("former-writer fence for %s: %s must name this root and purpose, record that the former writers stopped, record no previous owner state and carry what was checked. The request command writes that fence", member.root, path)
	}
	return nil
}

// A plan records each directory's identity, not its contents, so a file added to
// a fresh root after planning still matches the plan. The member apply refuses
// that root only when it opens its control journal, and only then: with the
// journal absent it requires the root to be empty
// (durablevolume/preparation_apply_linux.go, preparationApply openControl). By
// then an earlier member may already be enrolled. The same read-only refusal is
// made here, for both members, before either can write. Contents are accepted
// when this plan's control journal already records its progress, which is what a
// replay after a lost reply and a resume after an interrupted apply both look
// like.
func fleetStorageCheckTarget(member fleetStorageMember, request durablevolume.PreparationRequest, planSha256 string) error {
	entries, err := os.ReadDir(request.RootPath)
	if err != nil {
		return &os.PathError{Op: "readdir", Path: request.RootPath, Err: err}
	}
	if len(entries) == 0 {
		return nil
	}
	recorded, err := fleetStorageControlPlan(request.ControlPath)
	if err != nil {
		return fmt.Errorf("the control journal for %s: %w", member.root, err)
	}
	if recorded == planSha256 {
		return nil
	}
	return fmt.Errorf("%s is not empty and %s records no progress from this plan, so this plan can't prepare it as new: a fresh journal directory holds only what a member apply of this plan writes into it", request.RootPath, request.ControlPath)
}

// The member apply opens its control journal first, and with no journal there it
// requires its marker, lease and declaration absent before its first write
// (durablevolume/preparation_apply_unix.go, preparationApply openControl). A plan
// records each directory's identity, not its contents, so a file added to a
// member's custody directory after planning passes every earlier check, and the
// member apply then refuses only after the earlier member's root is enrolled. The
// same absence check is made here, for both members, through the directories the
// plan recorded, before either can write. A directory already holding this
// plan's control journal is the recorded-progress path, and its contents are left
// to the member apply.
func fleetStorageCheckDestinations(member fleetStorageMember, request durablevolume.PreparationRequest, plan durablevolume.PreparationPlan) error {
	opened := map[string]*os.File{}
	defer func() {
		for _, file := range opened {
			file.Close()
		}
	}()
	// Each destination is observed in the planned directory it is written into,
	// opened once and compared with the plan's identity as the member apply's
	// admission does, so no name below it is resolved outside that directory.
	parent := func(path string) (*os.File, error) {
		directory := filepath.Dir(path)
		if file, present := opened[directory]; present {
			return file, nil
		}
		identity, present := plan.Directories[directory]
		if !present {
			return nil, fmt.Errorf("%s does not record %s, where %s is written", member.root, directory, path)
		}
		file, err := fleetStorageOpenDirectory(directory, identity)
		if err != nil {
			return nil, err
		}
		opened[directory] = file
		return file, nil
	}
	control, err := parent(request.ControlPath)
	if err != nil {
		return err
	}
	absent, err := fleetStorageAbsentIn(control, filepath.Base(request.ControlPath))
	if err != nil {
		return err
	}
	if !absent {
		return nil
	}
	for _, path := range []string{request.MarkerPath, request.LeasePath, request.DeclarationPath} {
		directory, err := parent(path)
		if err != nil {
			return err
		}
		absent, err := fleetStorageAbsentIn(directory, filepath.Base(path))
		if err != nil {
			return err
		}
		if !absent {
			return fmt.Errorf("%s already exists and %s records no progress from this plan, so this plan can't prepare %s as new: a member apply writes that file only after it enrolls", path, request.ControlPath, member.root)
		}
	}
	return nil
}

// Opens one planned directory without following a link and compares it with the
// identity the plan recorded, as the member apply's admission does before it
// writes anything.
func fleetStorageOpenDirectory(path string, identity durablevolume.PreparationIdentity) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("%s can't be opened as a directory: %w", path, err)
	}
	file := os.NewFile(uintptr(fd), path)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		file.Close()
		return nil, err
	}
	if fleetStorageDirectoryIdentity(&stat) != identity {
		file.Close()
		return nil, fmt.Errorf("%s changed since it was planned, so this plan can't be applied to it", path)
	}
	return file, nil
}

// Observes one name in a directory already opened and identified, without
// following a link and without blocking on a FIFO. Anything that can't be shown
// absent is refused rather than passed over.
func fleetStorageAbsentIn(directory *os.File, name string) (bool, error) {
	fd, err := unix.Openat(int(directory.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return true, nil
	}
	if err != nil {
		return false, &os.PathError{Op: "openat", Path: filepath.Join(directory.Name(), name), Err: err}
	}
	unix.Close(fd)
	return false, nil
}

func fleetStorageDirectoryIdentity(stat *unix.Stat_t) durablevolume.PreparationIdentity {
	return durablevolume.PreparationIdentity{Device: durablesys.StatDevice(stat), Inode: stat.Ino, Mode: uint32(stat.Mode), Uid: stat.Uid, Gid: stat.Gid}
}

// The read-only input check both steps make before either journal moves. Every
// pinned plan is authenticated against its request, each request is decoded and
// its former-writer fence is read and validated as its own apply validates it,
// each fresh root is still empty or already carries this plan's apply progress,
// each member with no control journal has its marker, lease and declaration still
// absent, and the shared owner-local check reads the declaration, the plan bound
// and the staged source census for both members. A missing or altered input
// therefore refuses the whole command while both roots are still as fresh as they
// were.
func fleetStorageApplyPreflight(ctx context.Context, stateDir string, plans, requests *fleetStorageCover) error {
	members := fleetStorageMembers(stateDir)
	references := make([]durablevolume.Reference, len(members))
	values := make([]durablevolume.PreparationRequest, len(members))
	for index, member := range members {
		reference := *member.pinned(plans)
		requestReference := *member.pinned(requests)
		raw, err := fleetStorageRead(reference)
		if err != nil {
			return err
		}
		requestBytes, err := fleetStorageRead(requestReference)
		if err != nil {
			return err
		}
		if err := fleetStorageCheckPlan(member, requestReference, reference.Path, raw); err != nil {
			return err
		}
		plan, err := fleetStorageCheckDirectories(member, reference.Path, raw)
		if err != nil {
			return err
		}
		if err := fleetRecoveryDecode(requestBytes, &values[index]); err != nil {
			return fmt.Errorf("%s: %w", requestReference.Path, err)
		}
		if err := fleetStorageCheckFence(member, values[index]); err != nil {
			return err
		}
		if err := fleetStorageCheckTarget(member, values[index], reference.Sha256); err != nil {
			return err
		}
		if err := fleetStorageCheckDestinations(member, values[index], plan); err != nil {
			return err
		}
		references[index] = reference
	}
	for index, member := range members {
		if err := durablevolume.CheckOwnerLocalPreparation(ctx, references[index]); err != nil {
			return fmt.Errorf("fleet storage for %s: %w", member.root, err)
		}
	}
	return fleetStorageCheckCombinedDeclaration(stateDir, values)
}

// The plan step reports nothing until every directory has its plan. Each plan is
// retained as exact bytes under its own name and never replaced, so repeating
// this after a lost reply returns the same one.
func fleetStoragePlan(ctx context.Context, opts docopt.Opts, stateDir string, stdout, stderr io.Writer) error {
	source := durablevolume.Reference{Path: fleetOpt(opts, "--request"), Sha256: fleetOpt(opts, "--request-sha256")}
	requests, err := fleetStorageReadCover(source, fleetStorageRequestSchema)
	if err != nil {
		return err
	}
	members := fleetStorageMembers(stateDir)
	cover := fleetStorageCover{Schema: fleetStoragePlanSchema, Request: &source}
	for _, member := range members {
		reference := *member.pinned(requests)
		requestBytes, err := fleetStorageRead(reference)
		if err != nil {
			return err
		}
		if err := fleetStorageCheckMember(member, requestBytes); err != nil {
			return err
		}
		var requestValue durablevolume.PreparationRequest
		if err := fleetRecoveryDecode(requestBytes, &requestValue); err != nil {
			return fmt.Errorf("%s: %w", reference.Path, err)
		}
		path := member.fileNamed(fleetStoragePlanFile)
		raw, err := fleetStorageReadFile(path)
		if err == nil {
			if err := fleetStorageCheckPlan(member, reference, path, raw); err != nil {
				return fmt.Errorf("%w. Apply the plan the request produced or, before any apply has run, remove %s and start over", err, fleetShellQuote(filepath.Join(stateDir, fleetStorageCustodyDirectory)))
			}
			// A run interrupted between the rename and its directory sync leaves
			// the retained plan reachable but not durable: acknowledging the same
			// bytes repeats that sync.
			if err := fleetStoragePublish(path, raw); err != nil {
				return err
			}
		} else if errors.Is(err, os.ErrNotExist) {
			plan, err := durablepath.PlanOwnerLocalPreparation(ctx, reference, fleetStorageAdapter())
			if err != nil {
				return fmt.Errorf("fleet storage plan for %s: %w", member.root, err)
			}
			if raw, err = json.Marshal(plan); err != nil {
				return err
			}
			raw = append(raw, '\n')
			// The apply path reads the whole retained file, newline included,
			// against the request's plan bound, so the bytes are checked as
			// they are written rather than as the planner measured them.
			if limit := requestValue.Limits.MaxPlanBytes; uint64(len(raw)) > limit {
				return fmt.Errorf("the plan for %s is %d bytes with its trailing newline, and its request admits %d", member.root, len(raw), limit)
			}
			if err := fleetStoragePublish(path, raw); err != nil {
				return err
			}
		} else {
			return err
		}
		*member.pinned(&cover) = durablevolume.Reference{Path: path, Sha256: fleetStorageDigest(raw)}
	}
	// The same read-only preflight apply makes, so a plan that apply would refuse
	// is refused here instead of being handed back with an apply command. An
	// intact retained plan is unchanged by it and returns the same cover.
	if err := fleetStorageApplyPreflight(ctx, stateDir, &cover, requests); err != nil {
		return fmt.Errorf("%w. Apply the plan the request produced or, before any apply has run, remove %s and start over", err, fleetShellQuote(filepath.Join(stateDir, fleetStorageCustodyDirectory)))
	}
	raw, err := json.MarshalIndent(cover, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	path := filepath.Join(stateDir, fleetStorageCustodyDirectory, fleetStoragePlanFile)
	if err := fleetStoragePublish(path, raw); err != nil {
		return fmt.Errorf("%w. Apply the plan already there or, before any apply has run, remove %s and start over", err, fleetShellQuote(filepath.Dir(path)))
	}
	reference := durablevolume.Reference{Path: path, Sha256: fleetStorageDigest(raw)}
	if err := fleetStorageReport(stdout, reference); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "Planned without changing the journal directories. Read %s, then:\n  provider fleet storage apply --plan=%s --plan-sha256=%s\n", fleetShellQuote(filepath.Dir(path)), fleetShellQuote(reference.Path), reference.Sha256)
	return nil
}

// The apply step runs each directory's accepted plan through its own journal, and
// exposes a usable declaration only once every directory is complete. An
// interrupted run continues from the same plan with the same command.
func fleetStorageApply(ctx context.Context, opts docopt.Opts, stateDir string, stdout, stderr io.Writer) error {
	source := durablevolume.Reference{Path: fleetOpt(opts, "--plan"), Sha256: fleetOpt(opts, "--plan-sha256")}
	cover, err := fleetStorageReadCover(source, fleetStoragePlanSchema)
	if err != nil {
		return err
	}
	members := fleetStorageMembers(stateDir)
	// Every pinned plan is read and checked before either journal is touched, so
	// an input refused here leaves both roots as fresh as it found them. A
	// failure during a physical apply still resumes from the same plan.
	if cover.Request == nil {
		return fmt.Errorf("%s names no request", source.Path)
	}
	requests, err := fleetStorageReadCover(*cover.Request, fleetStorageRequestSchema)
	if err != nil {
		return err
	}
	// Every pinned input is authenticated for both members before either journal
	// is touched, so an input refused here leaves both roots as fresh as it found
	// them. A failure during a physical apply still resumes from the same plan.
	if err := fleetStorageApplyPreflight(ctx, stateDir, cover, requests); err != nil {
		return err
	}
	references := make([]durablevolume.Reference, len(members))
	for index, member := range members {
		references[index] = *member.pinned(cover)
	}
	var declarations []durablevolume.Reference
	for index, member := range members {
		result, err := durablepath.ApplyOwnerLocalPreparation(ctx, references[index], fleetStorageAdapter())
		if err != nil {
			return fmt.Errorf("fleet storage apply for %s: %w", member.root, err)
		}
		declarations = append(declarations, result.Declaration)
	}
	declaration, err := fleetStorageCombine(filepath.Join(stateDir, fleetStorageCustodyDirectory, fleetStorageDeclarationFile), declarations)
	if err != nil {
		return err
	}
	// The same physical admission a fleet write starts with, read-only, before
	// the operator is told this declaration is ready.
	check := durablevolume.WithReference(ctx, declaration)
	result := fleetStorageResult{Schema: fleetStorageResultSchema, Plan: source, Declaration: declaration}
	for _, member := range members {
		owner, err := durablepath.OpenOwnerLocalVolume(check, member.root, durablevolume.ReadOnly)
		if err != nil {
			return fmt.Errorf("the declaration does not admit %s: %w", member.root, err)
		}
		if err := owner.Close(); err != nil {
			return err
		}
		result.Roots = append(result.Roots, member.root)
	}
	if err := fleetStorageReport(stdout, result); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "Prepared. On every fleet register, publish, bind and revoke, pass:\n  --durable-volumes=%s --durable-volumes-sha256=%s\nand keep URNETWORK_STATE_DIR=%s. Keep everything in %s, and never restore these directories from a backup.\n", fleetShellQuote(declaration.Path), declaration.Sha256, fleetShellQuote(stateDir), fleetShellQuote(filepath.Dir(declaration.Path)))
	return nil
}

// An earlier run of this same command may have published the combined
// declaration and lost its acknowledgement. A file at that path is accepted only
// when it is exactly the declaration rebuilt from the two declarations the member
// applies retain, which is the only way that file is ever written; anything else
// is refused before either root is enrolled. With no retained declaration there
// is no state this command could have produced it from, so a file there is
// refused as well.
func fleetStorageCheckCombinedDeclaration(stateDir string, requests []durablevolume.PreparationRequest) error {
	path := filepath.Join(stateDir, fleetStorageCustodyDirectory, fleetStorageDeclarationFile)
	existing, err := fleetStorageReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var declarations []durablevolume.Reference
	for _, request := range requests {
		raw, err := fleetStorageReadFile(request.DeclarationPath)
		if errors.Is(err, os.ErrNotExist) {
			// The combined file is written only after both member declarations,
			// so this command did not write it. Whether an apply has run decides
			// what else the operator may remove.
			applied, err := fleetStorageApplyStarted(requests)
			if err != nil {
				return err
			}
			if !applied {
				return fmt.Errorf("%s already exists, and %s holds no declaration from this plan's apply: a combined declaration is only written after both roots are prepared, and no apply has run yet. Remove %s and run the same command again", path, request.RootPath, fleetShellQuote(path))
			}
			return fmt.Errorf("%s already exists, and %s holds no declaration from this plan's apply: a combined declaration is only written after both roots are prepared. An apply has already run, so don't start over. If you didn't remove a file from %s, remove only %s and run the same command again", path, request.RootPath, fleetShellQuote(filepath.Dir(path)), fleetShellQuote(path))
		}
		if err != nil {
			return err
		}
		declarations = append(declarations, durablevolume.Reference{Path: request.DeclarationPath, Sha256: fleetStorageDigest(raw)})
	}
	expected, err := fleetStorageCombinedDeclaration(declarations)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if !bytes.Equal(existing, expected) {
		return fmt.Errorf("%s already exists with other contents", path)
	}
	return nil
}

// An apply has run once either member's control journal exists: it is the first
// file a member apply creates.
func fleetStorageApplyStarted(requests []durablevolume.PreparationRequest) (bool, error) {
	for _, request := range requests {
		_, err := os.Lstat(request.ControlPath)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

// The plan records the identity of every directory it admitted, and each member
// apply refuses a directory that differs. A later member would refuse only after
// the first root is enrolled, and a replaced directory can't be put back, so each
// one is compared here first. A completed apply leaves these identities as they
// were planned, so a replay is unaffected.
func fleetStorageCheckDirectories(member fleetStorageMember, path string, raw []byte) (durablevolume.PreparationPlan, error) {
	var plan durablevolume.PreparationPlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return plan, fmt.Errorf("%s: %w", path, err)
	}
	directories := make([]string, 0, len(plan.Directories))
	for directory := range plan.Directories {
		directories = append(directories, directory)
	}
	sort.Strings(directories)
	if plan.Directories[member.root] != plan.Root {
		return plan, fmt.Errorf("%s does not record %s as its root", path, member.root)
	}
	for _, directory := range directories {
		var stat unix.Stat_t
		if err := unix.Lstat(directory, &stat); err != nil {
			return plan, fmt.Errorf("%s was planned and can't be observed now: %w", directory, err)
		}
		if fleetStorageDirectoryIdentity(&stat) != plan.Directories[directory] {
			return plan, fmt.Errorf("%s changed since it was planned, so this plan can't be applied to it. If only its mode changed, chmod 700 it. Before any apply has run, you can also remove %s and start over", directory, fleetShellQuote(filepath.Dir(member.files)))
		}
	}
	return plan, nil
}

// A write takes one declaration, and the shared preparation produces one for each
// root it prepares, so this lists every root of one volume in a single document:
// the shape connect's daemon cohorts publish, with the first marker as the volume's.
// It only names what each apply already proved. Every runtime open checks all of
// it again, and the owner-local loader refuses a document that doesn't validate.
func fleetStorageCombinedDeclaration(declarations []durablevolume.Reference) ([]byte, error) {
	combined := durablevolume.VolumeSpec{}
	for index, reference := range declarations {
		config, err := durablevolume.LoadOwnerLocal(reference)
		if err != nil {
			return nil, err
		}
		if len(config.Volumes) != 1 || len(config.Volumes[0].StateRoots) != 1 {
			return nil, fmt.Errorf("%s must name exactly its one prepared root", reference.Path)
		}
		volume := config.Volumes[0]
		if index == 0 {
			combined = volume
			continue
		}
		if volume.MountPath != combined.MountPath || volume.FilesystemUuid != combined.FilesystemUuid || volume.FilesystemType != combined.FilesystemType {
			return nil, fmt.Errorf("%s names another filesystem than %s", reference.Path, declarations[0].Path)
		}
		combined.MinAvailableBytes = max(combined.MinAvailableBytes, volume.MinAvailableBytes)
		combined.MinAvailableInodes = max(combined.MinAvailableInodes, volume.MinAvailableInodes)
		combined.StateRoots = append(combined.StateRoots, volume.StateRoots...)
	}
	sort.Slice(combined.StateRoots, func(i, j int) bool { return combined.StateRoots[i].Path < combined.StateRoots[j].Path })
	raw, err := json.MarshalIndent(durablevolume.Config{Schema: durablevolume.OwnerLocalSchema, Volumes: []durablevolume.VolumeSpec{combined}}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

func fleetStorageCombine(path string, declarations []durablevolume.Reference) (durablevolume.Reference, error) {
	raw, err := fleetStorageCombinedDeclaration(declarations)
	if err != nil {
		return durablevolume.Reference{}, err
	}
	if err := fleetStoragePublish(path, raw); err != nil {
		return durablevolume.Reference{}, err
	}
	reference := durablevolume.Reference{Path: path, Sha256: fleetStorageDigest(raw)}
	if _, err := durablevolume.LoadOwnerLocal(reference); err != nil {
		return durablevolume.Reference{}, err
	}
	return reference, nil
}
