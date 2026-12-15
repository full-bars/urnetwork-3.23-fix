package main

// head_status.go is `provider head-status [--json]`: one read-only answer to
// "is this node in the head tier, and is the binding still good?". It reads
// the same chain state as `provider fleet status` (the native commitment, the
// fleet hotkey's UID and the coordinator's binding record) and says the result
// in plain words, with one next step.
//
// Nothing here writes. A device with no fleet manifest is an ordinary pool
// operator: it is not in the head tier and has nothing to do, which is a
// complete answer, so the command exits 0 without touching a chain.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/docopt/docopt-go"

	snchain "github.com/urfoundation/sn/chain"
	"github.com/urfoundation/sn/crv4"
	"github.com/urfoundation/sn/protocol"
)

// headStatusBinding is the coordinator's record for this node's client id.
type headStatusBinding struct {
	Present        bool
	Generation     uint64
	UID            uint16
	ValidFromEpoch uint64
	ValidToEpoch   uint64
}

// headStatusRead is the chain state head-status answers from. Every field is a
// value read once, so the wording and the epoch arithmetic are testable
// without a chain.
type headStatusRead struct {
	ManifestMember      bool
	SeatRegistered      bool
	UID                 uint16
	CommitmentPublished bool
	CommitmentCurrent   bool
	CommitmentBlock     uint64
	Binding             headStatusBinding
	CurrentEpoch        uint64
	CurrentEpochRead    bool
	// the generation of the manifest the command read, 0 when not known
	ManifestGeneration uint64
}

// headStatusReport is the answer, as the JSON document and the source of the
// plain lines.
type headStatusReport struct {
	ClientID            string  `json:"client_id,omitempty"`
	HeadTier            bool    `json:"head_tier"`
	BindingStale        bool    `json:"binding_stale,omitempty"`
	BindingNewer        bool    `json:"binding_newer,omitempty"`
	BindingSeatMismatch bool    `json:"binding_seat_mismatch,omitempty"`
	ManifestMember      bool    `json:"manifest_member"`
	SeatRegistered      bool    `json:"seat_registered"`
	UID                 *uint16 `json:"uid,omitempty"`
	CommitmentPublished bool    `json:"commitment_published"`
	CommitmentCurrent   bool    `json:"commitment_current"`
	CommitmentBlock     uint64  `json:"commitment_block,omitempty"`
	Bound               bool    `json:"bound"`
	BindingGeneration   uint64  `json:"binding_generation,omitempty"`
	BindingState        string  `json:"binding_state,omitempty"`
	ValidFromEpoch      uint64  `json:"valid_from_epoch,omitempty"`
	ValidToEpoch        uint64  `json:"valid_to_epoch,omitempty"`
	CurrentEpoch        uint64  `json:"current_epoch,omitempty"`
	EpochsRemaining     *int64  `json:"epochs_remaining,omitempty"`
	Next                string  `json:"next,omitempty"`
}

// The binding states, as the JSON value and the line both name them.
const (
	headBindingNone   = "none"
	headBindingStarts = "starts"
	headBindingNow    = "in effect now"
	headBindingEnded  = "ended"
)

// newHeadStatusReport turns one chain read into the answer. currentEpochKnown
// is false when the coordinator's epoch could not be read, so no epoch
// arithmetic is claimed.
func newHeadStatusReport(clientID string, state headStatusRead) headStatusReport {
	report := headStatusReport{
		ClientID:            clientID,
		ManifestMember:      state.ManifestMember,
		SeatRegistered:      state.SeatRegistered,
		CommitmentPublished: state.CommitmentPublished,
		CommitmentCurrent:   state.CommitmentCurrent,
		CommitmentBlock:     state.CommitmentBlock,
		Bound:               state.Binding.Present,
		BindingGeneration:   state.Binding.Generation,
		ValidFromEpoch:      state.Binding.ValidFromEpoch,
		ValidToEpoch:        state.Binding.ValidToEpoch,
	}
	if state.SeatRegistered {
		uid := state.UID
		report.UID = &uid
	}
	stateName, remaining := headBindingEpochState(state.Binding, state.CurrentEpoch, state.CurrentEpochRead)
	report.BindingState = stateName
	if stateName == headBindingNow {
		report.EpochsRemaining = &remaining
	}
	// a binding signed for an earlier manifest generation does not put the node in the head tier of this one
	report.BindingStale = state.Binding.Present && state.ManifestGeneration != 0 && state.Binding.Generation < state.ManifestGeneration
	// a binding of a newer generation than the manifest file means the file is out of date
	report.BindingNewer = state.Binding.Present && state.ManifestGeneration != 0 && state.Binding.Generation > state.ManifestGeneration
	// a binding that names another fleet seat than the registered one is not honored either
	report.BindingSeatMismatch = state.Binding.Present && state.SeatRegistered && state.Binding.UID != state.UID
	report.HeadTier = stateName == headBindingNow && state.ManifestMember && state.SeatRegistered && state.CommitmentCurrent && !report.BindingStale && !report.BindingNewer && !report.BindingSeatMismatch
	report.CurrentEpoch = state.CurrentEpoch
	report.Next = headStatusNext(report)
	return report
}

// headBindingEpochState names where the binding is against the coordinator's
// current epoch: not bound, starting later, in effect, or ended. remaining is
// the epochs left before the binding must be renewed.
func headBindingEpochState(binding headStatusBinding, currentEpoch uint64, epochKnown bool) (string, int64) {
	if !binding.Present {
		return headBindingNone, 0
	}
	if !epochKnown {
		// the window is stated without an epoch comparison
		return "", 0
	}
	switch {
	case currentEpoch < binding.ValidFromEpoch:
		return headBindingStarts, int64(binding.ValidFromEpoch - currentEpoch)
	case currentEpoch <= binding.ValidToEpoch:
		return headBindingNow, int64(binding.ValidToEpoch - currentEpoch)
	default:
		return headBindingEnded, 0
	}
}

// headStatusNext is the one next step, in the order that unblocks the others.
func headStatusNext(report headStatusReport) string {
	switch {
	case !report.ManifestMember:
		return "This node is not a member of the fleet manifest. Nothing to do for this node."
	case !report.SeatRegistered:
		return "The fleet seat is not registered. Run `provider fleet register`."
	case report.BindingNewer:
		return "The chain holds a binding for a newer manifest generation than this manifest file. Get the current manifest file and run this command again."
	case !report.CommitmentCurrent:
		return "The commitment on chain is not this manifest generation. Run `provider fleet publish`."
	case report.BindingStale:
		return "The binding was signed for an earlier manifest generation. Run `provider fleet bind`."
	case report.BindingSeatMismatch:
		return "The binding names another fleet seat than the registered one. Publish a manifest of a higher generation with `provider fleet publish`, then run `provider fleet bind`."
	case report.BindingState == headBindingNone:
		return "Not bound yet. Run `provider fleet bind`."
	case report.BindingState == headBindingStarts:
		return fmt.Sprintf("Nothing to do until epoch %d.", report.ValidFromEpoch)
	case report.BindingState == headBindingEnded:
		return "The binding has ended. This node earns in the pool again. Run `provider fleet bind` to rejoin."
	case report.EpochsRemaining != nil && *report.EpochsRemaining <= 2:
		return "Re-sign soon. Run `provider fleet bind` with a later --valid_to_epoch."
	}
	return fmt.Sprintf("Nothing to do. Re-sign before epoch %d.", report.ValidToEpoch)
}

// headStatusLines is the answer in plain words.
func headStatusLines(report headStatusReport) []string {
	lines := []string{"head tier status"}
	if report.ClientID != "" {
		lines = append(lines, "Client:      "+report.ClientID)
	}
	if !report.ManifestMember {
		lines = append(lines, "Head tier:   no. This node is not a member of this fleet manifest.")
		return append(lines, "Next:        "+report.Next)
	}
	if report.HeadTier {
		lines = append(lines, "Head tier:   yes. This node earns in the head tier now.")
	} else if report.BindingState == headBindingStarts && !report.BindingStale && !report.BindingNewer && !report.BindingSeatMismatch {
		lines = append(lines, "Head tier:   not yet. The binding takes effect at a later epoch.")
	} else {
		lines = append(lines, "Head tier:   no.")
	}
	if report.SeatRegistered && report.UID != nil {
		lines = append(lines, fmt.Sprintf("Fleet seat:  registered, UID %d.", *report.UID))
	} else {
		lines = append(lines, "Fleet seat:  not registered.")
	}
	if report.CommitmentCurrent {
		lines = append(lines, fmt.Sprintf("Commitment:  published at block %d, and it matches this manifest generation.", report.CommitmentBlock))
	} else if report.CommitmentPublished {
		lines = append(lines, fmt.Sprintf("Commitment:  published at block %d, and it belongs to a different manifest generation.", report.CommitmentBlock))
	} else {
		lines = append(lines, "Commitment:  not published.")
	}
	switch report.BindingState {
	case headBindingNone:
		lines = append(lines, "Binding:     not bound.")
	case headBindingStarts:
		lines = append(lines, fmt.Sprintf("Binding:     starts in %s, epoch %d to %d.", epochCount(report.ValidFromEpoch-report.CurrentEpoch), report.ValidFromEpoch, report.ValidToEpoch))
	case headBindingNow:
		lines = append(lines, fmt.Sprintf("Binding:     in effect now, epoch %d to %d. %s left before renewal.", report.ValidFromEpoch, report.ValidToEpoch, epochCount(uint64(*report.EpochsRemaining))))
	case headBindingEnded:
		lines = append(lines, fmt.Sprintf("Binding:     ended at epoch %d.", report.ValidToEpoch))
	default:
		lines = append(lines, fmt.Sprintf("Binding:     epoch %d to %d.", report.ValidFromEpoch, report.ValidToEpoch))
	}
	return append(lines, "Next:        "+report.Next)
}

// epochCount says an epoch count with the right plural.
func epochCount(count uint64) string {
	if count == 1 {
		return "1 epoch"
	}
	return fmt.Sprintf("%d epochs", count)
}

// parseHeadClientID reads the 16-byte client id in either form the state and
// the manifest use: UUID text or hex.
func parseHeadClientID(value string) ([16]byte, error) {
	return parseClientID16(strings.ReplaceAll(strings.TrimSpace(value), "-", ""))
}

// headStatusClientID is --client_id when given, else this device's client id
// from the client jwt store, else from the jwt `provider auth` wrote.
func headStatusClientID(opts docopt.Opts) ([16]byte, string, error) {
	if value := fleetOpt(opts, "--client_id"); value != "" {
		id, err := parseHeadClientID(value)
		return id, value, err
	}
	// the provider's own identity is in the client jwt store: the network jwt
	// in the state directory names the network and carries no client id
	if id, err := headStatusStoreClientID(); err == nil {
		return id, headClientIDHex(id), nil
	}
	byJwt, err := readNetworkJwt()
	if err != nil {
		return [16]byte{}, "", errors.New("this device has no client id yet")
	}
	clientID := jwtClientId(byJwt)
	if clientID == "" {
		return [16]byte{}, "", errors.New("the jwt in the state directory carries no client id")
	}
	id, err := parseHeadClientID(clientID)
	return id, clientID, err
}

func headClientIDHex(clientID [16]byte) string {
	return "0x" + hex.EncodeToString(clientID[:])
}

// headStatusCmd implements `provider head-status [--json]`. Read only.
func headStatusCmd(opts docopt.Opts, stdout io.Writer) int {
	jsonMode, _ := opts.Bool("--json")
	manifestPath := fleetOpt(opts, "--manifest")
	clientID, _, clientErr := headStatusClientID(opts)
	if manifestPath == "" {
		// No manifest: this device is an ordinary pool operator. That is a
		// complete answer, not an error, and no chain is touched.
		if jsonMode {
			return writeHeadStatusJSON(stdout, headStatusReport{Next: "Not in the head tier. Nothing to do."})
		}
		fmt.Fprintln(stdout, "head tier status")
		fmt.Fprintln(stdout, "Head tier:   no. This node has no fleet manifest.")
		fmt.Fprintln(stdout, "Next:        Nothing to do. An ordinary pool operator is not in the head tier.")
		fmt.Fprintln(stdout, "             If this node belongs to a fleet, run this command with --manifest=<path>.")
		return 0
	}
	manifest, err := loadFleetManifest(manifestPath)
	if err != nil {
		return headStatusFail(stdout, jsonMode, "head-status: the manifest could not be read: %v", err)
	}
	if clientErr != nil {
		return headStatusFail(stdout, jsonMode, "head-status: %v. Run `provider auth` first, or pass --client_id=<hex>.", clientErr)
	}
	if len(fleetOpts(opts, "--substrate")) == 0 {
		opts["--substrate"] = headStatusEndpoints(nil, os.Getenv(EnvSubstrateRpc))
		if len(fleetOpts(opts, "--substrate")) == 0 {
			return headStatusFail(stdout, jsonMode, "head-status: %s holds no usable endpoint. Set it to a comma separated list or unset it.", EnvSubstrateRpc)
		}
	}
	if len(fleetOpts(opts, "--rpc")) == 0 {
		opts["--rpc"] = headStatusEndpoints(nil, os.Getenv(EnvEvmRpc))
		if len(fleetOpts(opts, "--rpc")) == 0 {
			return headStatusFail(stdout, jsonMode, "head-status: %s holds no usable endpoint. Set it to a comma separated list or unset it.", EnvEvmRpc)
		}
	}
	state, err := readHeadStatusState(context.Background(), opts, manifest, clientID)
	if err != nil {
		return headStatusFail(stdout, jsonMode, "head-status could not read the chain: %v", err)
	}
	state.ManifestMember = headManifestMember(manifest, clientID)
	state.ManifestGeneration = manifest.Generation
	report := newHeadStatusReport(headClientIDHex(clientID), state)
	if jsonMode {
		return writeHeadStatusJSON(stdout, report)
	}
	for _, line := range headStatusLines(report) {
		fmt.Fprintln(stdout, line)
	}
	return 0
}

func writeHeadStatusJSON(stdout io.Writer, report headStatusReport) int {
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		fmt.Fprintf(os.Stderr, "json encode error: %v\n", err)
		return 1
	}
	return 0
}

func headManifestMember(manifest *protocol.FleetManifest, clientID [16]byte) bool {
	for _, member := range manifest.Members {
		if member.ClientID == clientID {
			return true
		}
	}
	return false
}

// readHeadStatusState reads the native commitment, the fleet hotkey's UID and
// the coordinator's binding at one finalized block, then the coordinator's
// current epoch.
func readHeadStatusState(ctx context.Context, opts docopt.Opts, manifest *protocol.FleetManifest, clientID [16]byte) (headStatusRead, error) {
	state := headStatusRead{}
	authority, err := loadFleetMainnetRuntimeAuthority(opts, manifest)
	if err != nil {
		return state, err
	}
	ctx, cancel := context.WithTimeout(ctx, fleetStatusTimeout)
	defer cancel()
	chain, _, err := dialFleetNativeAuthorityContext(ctx, opts, manifest, authority)
	if err != nil {
		return state, err
	}
	defer chain.API.Client.Close()
	block, err := crv4.FinalizedHeadContext(ctx, chain)
	if err != nil {
		return state, fmt.Errorf("finalized head: %w", err)
	}
	view, err := authority.viewAt(ctx, chain, block)
	if err != nil {
		return state, err
	}
	uid, registered, err := snchain.UIDAtContext(ctx, view, manifest.Netuid, manifest.Hotkey, block)
	if err != nil {
		return state, err
	}
	state.SeatRegistered, state.UID = registered, uid
	want, err := manifest.CommitmentHash()
	if err != nil {
		return state, err
	}
	commitment, err := view.FleetCommitmentAtContext(ctx, manifest.Netuid, manifest.Hotkey, block)
	if err != nil {
		return state, err
	}
	if commitment != nil {
		state.CommitmentPublished = commitment.Hash != ([32]byte{})
		state.CommitmentCurrent = commitment.Hash == want
		state.CommitmentBlock = commitment.CommitmentBlock
	}
	rpcs := fleetOpts(opts, "--rpc")
	ret, _, err := authority.coordinatorCall(ctx, manifest, rpcs, stCoordinator.PackGetFleetBinding(clientID))
	if err != nil {
		return state, err
	}
	record, err := stCoordinator.UnpackGetFleetBinding(ret)
	if err != nil {
		return state, err
	}
	state.Binding = headStatusBinding{
		Present:        record.Generation != 0,
		Generation:     record.Generation,
		UID:            record.Uid,
		ValidFromEpoch: record.ValidFromEpoch,
		ValidToEpoch:   record.ValidToEpoch,
	}
	epochRet, _, err := authority.coordinatorCall(ctx, manifest, rpcs, stCoordinator.PackCurrentEpoch())
	if err != nil {
		return state, err
	}
	epoch, err := stCoordinator.UnpackCurrentEpoch(epochRet)
	if err != nil {
		return state, err
	}
	if epoch != nil && epoch.Sign() >= 0 && epoch.IsUint64() {
		state.CurrentEpoch = epoch.Uint64()
		state.CurrentEpochRead = true
	}
	return state, nil
}

// headStatusEndpoints picks the chain endpoints to read: the flag values when
// given, otherwise the comma separated environment value, otherwise the
// built-in public mainnet list.
func headStatusEndpoints(flagValues []string, envValue string) []string {
	if len(flagValues) > 0 {
		return flagValues
	}
	if fromEnv := parseEnvEndpoints(envValue); len(fromEnv) > 0 {
		return fromEnv
	}
	if envValue != "" {
		// a value that names no endpoint is a configuration mistake, so the
		// caller reports it. Only an empty value falls back to the public list.
		return nil
	}
	return append([]string(nil), HeadStatusDefaultEndpoints...)
}

// headStatusStoreClientID reads the direct identity's client id from the
// client jwt store file without loading the store. Loading logs to stdout and
// writes a snapshot, and a read-only command with --json must do neither.
func headStatusStoreClientID() ([16]byte, error) {
	var out [16]byte
	data, err := os.ReadFile(globalClientJWTStore.path)
	if err != nil {
		return out, err
	}
	var entries map[string]clientJWTEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return out, err
	}
	// the direct identity is never pruned, so read it as it is on disk
	entry, ok := entries[clientJWTDirectKey]
	if !ok {
		return out, errors.New("no direct client id in the client jwt store")
	}
	return parseHeadClientID(entry.ClientID)
}

// headStatusFail reports a failure on stderr, so a script that reads stdout as
// JSON never receives prose. With --json it also prints {"error": ...}.
func headStatusFail(stdout io.Writer, jsonMode bool, format string, args ...any) int {
	message := fmt.Sprintf(format, args...)
	fmt.Fprintln(os.Stderr, message)
	if jsonMode {
		_ = json.NewEncoder(stdout).Encode(map[string]string{"error": message})
	}
	return 1
}
