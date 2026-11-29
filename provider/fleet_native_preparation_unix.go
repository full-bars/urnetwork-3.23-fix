//go:build linux || darwin

// Native preparation describes public empty custody. It never opens a writer,
// rewrites a retained journal, initializes an xattr, or authorizes an extrinsic.
//
// This is a port of the miner's native journal preparation (the chain package's
// journal preparation) so that `provider fleet storage` can prepare the
// fleet-native journal through the same fixed layout, capacities and custody
// checkpoint the journal opener reads back. The format constants below are the
// journal's own: native-transactions.jsonl, the native-transactions directory
// below it, and the custody attribute those checkpoints live under.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/urfoundation/sn/protocol"
	"github.com/urnetwork/connect/durablevolume"
)

const fleetNativeJournalPreparationKind = "native-journal"
const fleetNativeJournalPreparationSchema = "urnetwork-native-journal-preparation-v1"

// The journal's fixed names and the attribute its custody checkpoint is kept in.
const fleetNativeJournalFileName = "native-transactions.jsonl"
const fleetNativeJournalRawDir = "native-transactions"
const fleetNativeJournalCustodyAttribute = "user.urnetwork.native-journal-custody"
const fleetNativeJournalCustodySchema = "urnetwork-native-journal-custody-v1"

// The checkpoint an empty journal's custody attribute holds.
type fleetNativeJournalCheckpoint struct {
	JournalInode  uint64 `json:"journal_inode"`
	JournalSize   int64  `json:"journal_size"`
	JournalSha256 string `json:"journal_sha256"`
	RawCount      int    `json:"raw_count"`
	RawSha256     string `json:"raw_sha256"`
}

// The empty journal's admitted generation. Pending is never written here.
type fleetNativeJournalCustody struct {
	Schema            string                        `json:"schema"`
	DirectoryInode    uint64                        `json:"directory_inode"`
	RawDirectoryInode uint64                        `json:"raw_directory_inode"`
	Committed         fleetNativeJournalCheckpoint  `json:"committed"`
	Pending           *fleetNativeJournalCheckpoint `json:"pending,omitempty"`
}

// One raw member's identity, as the raw digest records it.
type fleetNativeRawMember struct {
	Name   string `json:"name"`
	Inode  uint64 `json:"inode"`
	Size   int64  `json:"size"`
	Sha256 string `json:"sha256"`
}

// Digest records are small and deterministic; no raw file is reread per append.
func fleetNativeRawDigest(members map[string]fleetNativeRawMember) string {
	names := make([]string, 0, len(members))
	for name := range members {
		names = append(names, name)
	}
	sort.Strings(names)
	hasher := sha256.New()
	encoder := json.NewEncoder(hasher)
	for _, name := range names {
		_ = encoder.Encode(members[name])
	}
	return hex.EncodeToString(hasher.Sum(nil))
}

func fleetNativeDigest(raw []byte) string {
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

// Observation failure alone never proves a changed physical generation.
func fleetNativeObservation(err error, retainedName bool) error {
	if err == nil || errors.Is(err, durablevolume.ErrIdentity) || errors.Is(err, durablevolume.ErrUnavailable) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrClosed) || errors.Is(err, os.ErrInvalid) || errors.Is(err, unix.EBADF) {
		return err
	}
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || retainedName && errors.Is(err, os.ErrNotExist) {
		return errors.Join(durablevolume.ErrIdentity, err)
	}
	return errors.Join(&durablevolume.UnavailableError{Reason: "native journal filesystem observation failed"}, err)
}

// The reviewed capacity vector matches the existing runtime's independent
// journal, raw-member, total-byte and per-record limits. It grants no expansion.
type fleetNativeJournalPreparationScope struct {
	Schema                string `json:"schema"`
	MaximumJournalBytes   uint64 `json:"maximum_journal_bytes"`
	MaximumRawBytes       uint64 `json:"maximum_raw_bytes"`
	MaximumRawMembers     uint64 `json:"maximum_raw_members"`
	MaximumRawRecordBytes uint64 `json:"maximum_raw_record_bytes"`
}

// Fresh preparation supports exactly the current native runtime profile.
func (self fleetNativeJournalPreparationScope) validate() error {
	if self.Schema != fleetNativeJournalPreparationSchema || self.MaximumJournalBytes != 16*1024*1024 ||
		self.MaximumRawBytes != 64*1024*1024 || self.MaximumRawMembers != 10000 || self.MaximumRawRecordBytes != 1024*1024 {
		return errors.New("native preparation capacity vector differs from the fixed runtime profile")
	}
	return nil
}

// The fixed portable census contains no account, nonce, signature or call.
func fleetNativeJournalPreparationLayout(scope fleetNativeJournalPreparationScope) ([]durablevolume.PreparationFile, error) {
	if err := scope.validate(); err != nil {
		return nil, err
	}
	return []durablevolume.PreparationFile{
		{Path: fleetNativeJournalRawDir, Kind: "directory", Mode: 0700},
		{Path: fleetNativeJournalFileName, Kind: "file", Mode: 0600, Sha256: "sha256:" + fleetNativeDigest(nil)},
	}, nil
}

// The borrowed descriptor must already be private and physically admitted by
// the base plan. Observation failure is not proof of changed identity.
func fleetNativePreparationStat(file *os.File, directory bool) (unix.Stat_t, error) {
	var stat unix.Stat_t
	if file == nil {
		return stat, errors.New("native preparation requires its borrowed descriptor")
	}
	if err := unix.Fstat(int(file.Fd()), &stat); err != nil {
		return stat, fleetNativeObservation(err, false)
	}
	kind, mode := uint32(unix.S_IFREG), uint32(0600)
	if directory {
		kind, mode = unix.S_IFDIR, 0700
	}
	if uint32(stat.Mode)&unix.S_IFMT != kind || uint32(stat.Mode)&07777 != mode || stat.Uid != uint32(os.Geteuid()) || !directory && (stat.Size != 0 || stat.Nlink != 1) {
		return stat, errors.Join(durablevolume.ErrIdentity, errors.New("fresh native member is not an original private empty member"))
	}
	return stat, nil
}

// Named and opened members must remain the same physical generation throughout
// read-only checkpoint construction. No failed observation invents a mismatch.
func fleetNativePreparationNamed(root *os.File, name string, file *os.File, before unix.Stat_t, directory bool) error {
	after, err := fleetNativePreparationStat(file, directory)
	if err != nil {
		return err
	}
	var named unix.Stat_t
	if err := unix.Fstatat(int(root.Fd()), name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fleetNativeObservation(err, true)
	}
	if before.Dev != after.Dev || before.Ino != after.Ino || before.Mode != after.Mode || before.Size != after.Size || before.Mtim != after.Mtim || before.Ctim != after.Ctim ||
		named.Dev != after.Dev || named.Ino != after.Ino || named.Mode != after.Mode || named.Size != after.Size || named.Uid != after.Uid || named.Gid != after.Gid || named.Nlink != after.Nlink {
		return errors.Join(durablevolume.ErrIdentity, errors.New("fresh native member changed during checkpoint construction"))
	}
	return nil
}

// A fresh checkpoint is computed only from the actual empty log/raw inodes.
// The caller publishes it with XATTR_CREATE after its plan-owned file steps;
// this read-only adapter cannot enroll an arbitrary root or repair old custody.
func buildFreshNativeJournalPreparationCheckpoint(ctx context.Context, root *os.File, scope fleetNativeJournalPreparationScope) (result []byte, resultErr error) {
	defer func() {
		if resultErr != nil {
			result = nil
		}
	}()
	if ctx == nil {
		return nil, errors.New("native preparation requires cancellation context")
	}
	if err := errors.Join(ctx.Err(), scope.validate()); err != nil {
		return nil, err
	}
	rootStat, err := fleetNativePreparationStat(root, true)
	if err != nil {
		return nil, err
	}
	open := func(name string, directory bool) (*os.File, unix.Stat_t, error) {
		flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
		if directory {
			flags |= unix.O_DIRECTORY
		}
		fd, err := unix.Openat(int(root.Fd()), name, flags, 0)
		if err != nil {
			return nil, unix.Stat_t{}, fleetNativeObservation(err, true)
		}
		file := os.NewFile(uintptr(fd), name)
		stat, err := fleetNativePreparationStat(file, directory)
		if err != nil {
			return nil, stat, errors.Join(err, file.Close())
		}
		return file, stat, nil
	}
	journal, journalStat, err := open(fleetNativeJournalFileName, false)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, journal.Close()) }()
	raw, rawStat, err := open(fleetNativeJournalRawDir, true)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, raw.Close()) }()
	names, err := raw.Readdirnames(1)
	if err != nil && err != io.EOF {
		return nil, fleetNativeObservation(err, false)
	}
	if len(names) != 0 {
		return nil, errors.Join(durablevolume.ErrIdentity, errors.New("fresh native raw directory retains existing intent"))
	}
	if err := errors.Join(ctx.Err(), fleetNativePreparationNamed(root, fleetNativeJournalFileName, journal, journalStat, false), fleetNativePreparationNamed(root, fleetNativeJournalRawDir, raw, rawStat, true)); err != nil {
		return nil, err
	}
	after, err := fleetNativePreparationStat(root, true)
	if err != nil {
		return nil, err
	}
	if after.Dev != rootStat.Dev || after.Ino != rootStat.Ino || journalStat.Dev != rootStat.Dev || rawStat.Dev != rootStat.Dev {
		return nil, errors.Join(durablevolume.ErrIdentity, errors.New("native preparation root or member device changed"))
	}
	checkpoint := fleetNativeJournalCustody{Schema: fleetNativeJournalCustodySchema, DirectoryInode: rootStat.Ino, RawDirectoryInode: rawStat.Ino,
		Committed: fleetNativeJournalCheckpoint{JournalInode: journalStat.Ino, JournalSha256: fleetNativeDigest(nil), RawSha256: fleetNativeRawDigest(nil)}}
	encoded, err := json.Marshal(checkpoint)
	if err := errors.Join(err, ctx.Err()); err != nil {
		return nil, err
	}
	return encoded, nil
}

// fleetNativeJournalPreparationScope is the one capacity vector validate admits,
// so a request can name it without repeating its numbers.
func freshFleetNativeJournalPreparationScope() fleetNativeJournalPreparationScope {
	return fleetNativeJournalPreparationScope{Schema: fleetNativeJournalPreparationSchema, MaximumJournalBytes: 16 * 1024 * 1024, MaximumRawBytes: 64 * 1024 * 1024, MaximumRawMembers: 10000, MaximumRawRecordBytes: 1024 * 1024}
}

// Public inputs are one strict object, with nothing after it.
func fleetNativePreparationDecode(raw []byte, target any) error {
	if err := protocol.ValidateUniqueJsonKeys(raw); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("native preparation input has trailing JSON")
	}
	return nil
}

// buildFreshNativeJournalPreparation is the native journal's entry in the fixed
// owner registry `provider fleet storage` dispatches to. It creates only public
// empty staging bytes, which the base planner reads and binds itself.
func buildFreshNativeJournalPreparation(ctx context.Context, staging *os.File, name string, owner durablevolume.PreparationOwner) (durablevolume.PreparationOwnerPlan, error) {
	if owner.Kind != fleetNativeJournalPreparationKind || owner.Purpose != "fresh" || owner.RelativePath != "." {
		return durablevolume.PreparationOwnerPlan{}, errors.New("fixed preparation supports explicitly fresh custody only")
	}
	var scope fleetNativeJournalPreparationScope
	if err := fleetNativePreparationDecode(owner.Inputs, &scope); err != nil {
		return durablevolume.PreparationOwnerPlan{}, err
	}
	files, err := fleetNativeJournalPreparationLayout(scope)
	if err != nil {
		return durablevolume.PreparationOwnerPlan{}, err
	}
	raw, err := json.Marshal(scope)
	if err != nil {
		return durablevolume.PreparationOwnerPlan{}, err
	}
	if err := fleetNativePreparationStage(ctx, staging, name, files); err != nil {
		return durablevolume.PreparationOwnerPlan{}, err
	}
	return durablevolume.PreparationOwnerPlan{Owner: owner, StagingName: name, Files: files, Census: raw,
		Attributes: []durablevolume.PreparationAttributeSpec{{Path: ".", Name: fleetNativeJournalCustodyAttribute}}}, nil
}

// inspectFreshNativeJournalPreparation derives the only permitted format again
// from the original request, then observes the published members for its checkpoint.
func inspectFreshNativeJournalPreparation(ctx context.Context, root *os.File, owner durablevolume.PreparationOwnerPlan) ([]durablevolume.PreparedAttribute, error) {
	if owner.Owner.Kind != fleetNativeJournalPreparationKind || owner.Owner.Purpose != "fresh" || owner.Owner.RelativePath != "." {
		return nil, errors.New("fixed preparation cannot reinterpret retained or restored custody as fresh")
	}
	var scope, census fleetNativeJournalPreparationScope
	if err := errors.Join(fleetNativePreparationDecode(owner.Owner.Inputs, &scope), fleetNativePreparationDecode(owner.Census, &census)); err != nil {
		return nil, err
	}
	if scope != census {
		return nil, errors.New("native preparation census changed its reviewed capacity vector")
	}
	files, err := fleetNativeJournalPreparationLayout(scope)
	if err != nil {
		return nil, err
	}
	spec := durablevolume.PreparationAttributeSpec{Path: ".", Name: fleetNativeJournalCustodyAttribute}
	if !reflect.DeepEqual(files, owner.Files) || len(owner.Attributes) != 1 || owner.Attributes[0] != spec {
		return nil, errors.New("fresh owner plan changed its fixed member or checkpoint census")
	}
	raw, err := buildFreshNativeJournalPreparationCheckpoint(ctx, root, scope)
	if err != nil {
		return nil, err
	}
	return []durablevolume.PreparedAttribute{{Spec: spec, Raw: raw}}, nil
}

// Exclusive and private: every member is created new under a new directory.
func fleetNativePreparationStage(ctx context.Context, parent *os.File, name string, files []durablevolume.PreparationFile) (resultErr error) {
	if ctx == nil || parent == nil || name == "" || name == "." || name == ".." || filepath.Base(name) != name || strings.ContainsRune(name, 0) {
		return errors.New("fresh owner staging requires its named borrowed parent")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Mkdirat(int(parent.Fd()), name, 0700); err != nil {
		return err
	}
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	directory := os.NewFile(uintptr(fd), name)
	defer func() { resultErr = errors.Join(resultErr, directory.Close()) }()
	for _, member := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		flags := unix.O_RDWR | unix.O_CREAT | unix.O_EXCL | unix.O_NOFOLLOW | unix.O_CLOEXEC
		if member.Kind == "directory" {
			if err := unix.Mkdirat(fd, member.Path, member.Mode); err != nil {
				return err
			}
			flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		}
		child, err := unix.Openat(fd, member.Path, flags, member.Mode)
		if err != nil {
			return err
		}
		file := os.NewFile(uintptr(child), member.Path)
		if err := errors.Join(file.Sync(), file.Close()); err != nil {
			return err
		}
	}
	return errors.Join(directory.Sync(), parent.Sync(), ctx.Err())
}
