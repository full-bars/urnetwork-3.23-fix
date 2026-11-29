package main

// What `provider fleet bind` and `provider fleet status` tell a miner about the
// epoch 8 late-binding window (fleet_late_binding_epoch8.go): the settlement
// epoch a binding counts from, from the block it landed in.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/urfoundation/sn/crv4"
	"github.com/urfoundation/sn/protocol"
	"github.com/urfoundation/sn/stabi"
)

// The FleetBound log reads of `fleet status` span at most this many blocks.
const fleetLateBindingLogChunkBlocks = uint64(5_000)

// fleetBindingCountsFrom says which settlement epoch a binding signed for
// [validFromEpoch, validToEpoch] that landed in landedBlock counts from. The
// window never displaces an earlier binding, and a bind has no binding history
// to read, so its epoch 8 result is stated as the conditional it is.
func fleetBindingCountsFrom(manifest *protocol.FleetManifest, validFromEpoch uint64, validToEpoch uint64, landedBlock uint64) string {
	first := fleetBindingFirstEpoch(manifest.ChainID, manifest.Coordinator, validFromEpoch, landedBlock)
	if first != validFromEpoch {
		return fmt.Sprintf("fleet binding landed in block %d, inside the epoch %d late-binding window (blocks %d to %d): only if the client has no other binding in force for epoch %d, it counts from epoch %d at that block and then for its signed epochs [%d,%d]", landedBlock, fleetEpoch8LateBindingEpoch, fleetEpoch8LateBindingFirstBlock, fleetEpoch8LateBindingEndBlock-1, fleetEpoch8LateBindingEpoch, first, validFromEpoch, validToEpoch)
	}
	return fmt.Sprintf("fleet binding counts from epoch %d, its signed first epoch (it landed in block %d)", first, landedBlock)
}

// fleetStatusReport writes the status lines. A binding that is not the
// manifest's is refused before its landing block is read, so the command never
// waits for a lookup whose answer it would discard.
func fleetStatusReport(ctx context.Context, stdout io.Writer, authority *fleetMainnetRuntimeAuthority, manifest *protocol.FleetManifest, endpoint, rpc string, clientID [16]byte, record stabi.STCoordinatorBindingRecord, native *crv4.FinalizedCommitment) error {
	want, _ := manifest.CommitmentHash()
	fmt.Fprintf(stdout, "fleet status\n  manifest_commitment: 0x%x\n  native_commitment: 0x%x (block %d, finalized %d via %s)\n  coordinator: %s via %s\n  client: 0x%x generation=%d epochs=[%d,%d] cleaned=%d uid=%d\n", want, native.Hash, native.CommitmentBlock, native.FinalizedAt, endpoint, common.Address(manifest.Coordinator), rpc, clientID, record.Generation, record.ValidFromEpoch, record.ValidToEpoch, record.CleanedAtEpoch, record.Uid)
	if native.Hash != want || record.CommitmentHash != want || record.Hotkey != manifest.Hotkey || record.FleetId != manifest.FleetID {
		return errors.New("fleet status does not match the canonical manifest")
	}
	fmt.Fprintln(stdout, "  "+fleetStatusCountsFrom(ctx, authority, manifest, rpc, clientID, record))
	return nil
}

// fleetStatusCountsFrom is `fleet status`'s counts_from_epoch line. Only a
// binding signed from epoch 9 on the mainnet coordinator can be in the window;
// for one, the line reads the binding's FleetBound event over the window,
// through the endpoint that served the record.
func fleetStatusCountsFrom(ctx context.Context, authority *fleetMainnetRuntimeAuthority, manifest *protocol.FleetManifest, endpoint string, clientID [16]byte, record stabi.STCoordinatorBindingRecord) string {
	if record.Generation == 0 {
		return "counts_from_epoch: none, the client has no binding"
	}
	if !fleetEpoch8LateBindingDeployment(manifest.ChainID, manifest.Coordinator) || record.ValidFromEpoch != fleetEpoch8LateBindingEpoch+1 {
		return fmt.Sprintf("counts_from_epoch: %d", record.ValidFromEpoch)
	}
	landed, err := fleetBoundBlock(ctx, authority, endpoint, clientID, record.Generation)
	if err != nil {
		return fmt.Sprintf("counts_from_epoch: %d, or %d if it landed in blocks %d to %d (the epoch %d late-binding window) and only if the client has no other binding in force for epoch %d; its FleetBound event was not read: %v", record.ValidFromEpoch, fleetEpoch8LateBindingEpoch, fleetEpoch8LateBindingFirstBlock, fleetEpoch8LateBindingEndBlock-1, fleetEpoch8LateBindingEpoch, fleetEpoch8LateBindingEpoch, err)
	}
	if landed == 0 {
		return fmt.Sprintf("counts_from_epoch: %d, it did not land in the epoch %d late-binding window (blocks %d to %d)", record.ValidFromEpoch, fleetEpoch8LateBindingEpoch, fleetEpoch8LateBindingFirstBlock, fleetEpoch8LateBindingEndBlock-1)
	}
	first := fleetBindingFirstEpoch(manifest.ChainID, manifest.Coordinator, record.ValidFromEpoch, landed)
	return fmt.Sprintf("counts_from_epoch: %d, only if the client has no other binding in force for epoch %d (it landed in block %d, inside the epoch %d late-binding window, blocks %d to %d)", first, fleetEpoch8LateBindingEpoch, landed, fleetEpoch8LateBindingEpoch, fleetEpoch8LateBindingFirstBlock, fleetEpoch8LateBindingEndBlock-1)
}

// fleetBoundBlock returns the block of the client's FleetBound event for
// generation inside the window. Zero is an answer only once the whole window is
// finalized on the endpoint read; a shorter view cannot show an event that
// landed later in the window.
func fleetBoundBlock(ctx context.Context, authority *fleetMainnetRuntimeAuthority, endpoint string, clientID [16]byte, generation uint64) (uint64, error) {
	if authority == nil {
		return 0, errors.New("no mainnet runtime authority")
	}
	client, _, err := authority.dialEvm(ctx, []string{endpoint})
	if err != nil {
		return 0, err
	}
	defer client.Close()
	finalized, err := client.HeaderByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
	if err != nil {
		return 0, err
	}
	last := min(fleetEpoch8LateBindingEndBlock-1, finalized.Number.Uint64())
	contractABI, err := stabi.STCoordinatorMetaData.ParseABI()
	if err != nil {
		return 0, err
	}
	var topic common.Hash
	copy(topic[:], clientID[:])
	query := ethereum.FilterQuery{Addresses: []common.Address{fleetEpoch8LateBindingCoordinator}, Topics: [][]common.Hash{{contractABI.Events["FleetBound"].ID}, {topic}}}
	for start := fleetEpoch8LateBindingFirstBlock; start <= last; start += fleetLateBindingLogChunkBlocks {
		query.FromBlock, query.ToBlock = new(big.Int).SetUint64(start), new(big.Int).SetUint64(min(start+fleetLateBindingLogChunkBlocks-1, last))
		logs, err := client.FilterLogs(ctx, query)
		if err != nil {
			return 0, err
		}
		for index := range logs {
			event, err := stCoordinator.UnpackFleetBoundEvent(&logs[index])
			if err != nil || logs[index].Removed {
				continue
			}
			if event.ClientId == clientID && event.Generation == generation {
				return logs[index].BlockNumber, nil
			}
		}
	}
	if finalized.Number.Uint64() < fleetEpoch8LateBindingEndBlock-1 {
		return 0, fmt.Errorf("the endpoint is finalized at block %d, before the window's last block %d", finalized.Number.Uint64(), fleetEpoch8LateBindingEndBlock-1)
	}
	return 0, nil
}
