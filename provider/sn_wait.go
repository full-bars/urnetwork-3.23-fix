package main

// sn_wait.go answers "when can I claim?". Subnet 25 epochs run for a fixed
// number of blocks and finalize a fixed number of blocks after they end, so a
// block number becomes a date at the chain's target block time. Every date
// here is an estimate and says so; the block numbers are exact.
//
// The block the chain is at comes from one ordinary JSON-RPC read against the
// settlement chain. sn-status and claim both take that endpoint from a value
// they already read (--rpc, or the settlement rpc url the epoch route
// publishes), so no new configuration is involved. A failed estimate never
// stops the command: the exact block number is still printed.

import (
	"context"
	"fmt"
	"time"

	"github.com/urnetwork/connect"
)

const (
	// subnetBlockSeconds is the subnet chain's target block time.
	subnetBlockSeconds = 12
	// epochFinalizeBlocks is how long an epoch's payout finalizes after the
	// epoch ends: two days at 12 seconds a block.
	epochFinalizeBlocks = 14_400
)

// claimOpenTime is when the payout of an epoch that finalizes at finalizeBlock
// can be claimed, from the block the chain is at now. ok is false when either
// block is unknown: an estimate needs both.
func claimOpenTime(finalizeBlock, currentBlock uint64, now time.Time) (time.Time, bool) {
	if finalizeBlock == 0 || currentBlock == 0 {
		return time.Time{}, false
	}
	if finalizeBlock <= currentBlock {
		return now, true
	}
	blocks := time.Duration(finalizeBlock-currentBlock) * subnetBlockSeconds * time.Second
	return now.Add(blocks), true
}

// previousEpochFinalizeBlock is the finalize block of the epoch before the
// one the epoch route describes. The route reports the open epoch, and its
// claim opens in the epoch before it. ok is false when the route did not send
// the epoch length, which a server still filling its epoch cache does.
func previousEpochFinalizeBlock(epoch, tEpochBlocks, finalizeBlock int64) (uint64, bool) {
	if tEpochBlocks <= 0 || finalizeBlock <= tEpochBlocks {
		return 0, false
	}
	if epoch < 2 {
		// the epoch length policy changed once at the subnet's start, so an
		// early epoch's own length is not the length to subtract
		return 0, false
	}
	return uint64(finalizeBlock - tEpochBlocks), true
}

// claimScheduleLines says when an epoch's payout finalizes, and the date that
// block is expected, when both blocks are known.
func claimScheduleLines(finalizeBlock, currentBlock uint64, now time.Time) []string {
	var lines []string
	if 0 < finalizeBlock {
		lines = append(lines, fmt.Sprintf("The epoch finalizes at block %d, about 2 days after it ends.", finalizeBlock))
	} else {
		lines = append(lines, "The epoch finalizes about 2 days after it ends.")
	}
	if open, ok := claimOpenTime(finalizeBlock, currentBlock, now); ok {
		if open.After(now) {
			lines = append(lines, fmt.Sprintf("That is about %s UTC. About %s from now.", open.UTC().Format("2006-01-02 15:04"), aboutDuration(open.Sub(now))))
		} else {
			lines = append(lines, "That time has passed, so the claim can open at any time.")
		}
	}
	return lines
}

// claimWaitLines explains a claim that cannot open yet. finalizeBlock and
// currentBlock may be zero when the command could not read them; the lines
// then keep to what is known.
func claimWaitLines(epoch uint64, finalizeBlock, currentBlock uint64, now time.Time) []string {
	return append([]string{fmt.Sprintf("claim for epoch %d is not open yet.", epoch)}, claimScheduleLines(finalizeBlock, currentBlock, now)...)
}

// noFinishedEpochLines is the wait when no epoch has ended yet, so no payout
// exists to claim.
func noFinishedEpochLines() []string {
	return []string{
		"No epoch has finished yet, so there is nothing to claim.",
		"An epoch runs about 9 days from start to finalize, and a claim can open about 2 days after the epoch ends.",
	}
}

// aboutDuration says a duration in the units a person uses, never more exact
// than the block estimate behind it.
func aboutDuration(d time.Duration) string {
	if d < time.Hour {
		return "under an hour"
	}
	hours := int(d.Round(time.Hour) / time.Hour)
	if hours < 48 {
		return fmt.Sprintf("%d hours", hours)
	}
	days, rest := hours/24, hours%24
	if rest == 0 {
		return fmt.Sprintf("%d days", days)
	}
	return fmt.Sprintf("%d days and %d hours", days, rest)
}

// ethRpcBlockNumber reads one endpoint's latest block number. A nonzero
// expectedChainId is checked first, so a wrong chain cannot supply the block
// that dates a claim.
func ethRpcBlockNumber(ctx context.Context, rpcUrl string, expectedChainId uint64) (uint64, error) {
	if 0 < expectedChainId {
		chainIdHex, err := ethRpcHexResult(ctx, rpcUrl, "eth_chainId", []any{})
		if err != nil {
			return 0, err
		}
		chainId, err := parseEthHexQuantity(chainIdHex)
		if err != nil {
			return 0, err
		}
		if chainId != expectedChainId {
			return 0, fmt.Errorf("%s chain id %d differs from expected %d", rpcUrl, chainId, expectedChainId)
		}
	}
	blockHex, err := ethRpcHexResult(ctx, rpcUrl, "eth_blockNumber", []any{})
	if err != nil {
		return 0, err
	}
	return parseEthHexQuantity(blockHex)
}

// claimBlockNumber is the chain's block number from the first endpoint that
// answers, or 0 when none does. The endpoints are the ones the command already
// uses, tried once each: dating a claim is not worth a retry budget.
func claimBlockNumber(ctx context.Context, rpcUrls []string, settlementRpcUrl string, chainId uint64) uint64 {
	endpoints := append([]string{}, rpcUrls...)
	if settlementRpcUrl != "" {
		duplicate := false
		for _, endpoint := range endpoints {
			if endpoint == settlementRpcUrl {
				duplicate = true
				break
			}
		}
		if !duplicate {
			endpoints = append(endpoints, settlementRpcUrl)
		}
	}
	for _, endpoint := range endpoints {
		if number, err := ethRpcBlockNumber(ctx, endpoint, chainId); err == nil {
			return number
		}
	}
	return 0
}

// snEpochStatus is the fields of GET /sn/epoch this file needs. The pinned
// connect SnEpochResult carries no rpc url, and the settlement rpc url lets
// sn-status date a claim without asking the user for one, so the route is read
// through this wire struct instead.
type snEpochStatus struct {
	Epoch           int64  `json:"epoch"`
	StartBlock      int64  `json:"start_block"`
	FinalizeBlock   int64  `json:"finalize_block"`
	TEpochBlocks    int64  `json:"t_epoch_blocks"`
	ChainID         int64  `json:"chain_id"`
	ContractAddress string `json:"contract_address"`
	RpcUrl          string `json:"rpc_url,omitempty"`
}

func readSnEpochStatus(ctx context.Context, clientStrategy *connect.ClientStrategy, apiUrl string, byJwt string) (*snEpochStatus, error) {
	return connect.HttpGetWithStrategy(ctx, clientStrategy, fmt.Sprintf("%s/sn/epoch", apiUrl), byJwt, &snEpochStatus{}, connect.NewNoopApiCallback[*snEpochStatus]())
}

// printClaimWait prints when the claim for epoch can open, once the command
// knows it is not open yet. When no endpoint answered with the chain's block,
// it prints only the schedule: the block is exact and the date is not.
func printClaimWait(ctx context.Context, epoch int64, epochStatus *snEpochStatus, rpcUrls []string) {
	var finalizeBlock uint64
	var chainId uint64
	settlementRpcUrl := ""
	if epochStatus != nil {
		if epoch == epochStatus.Epoch-1 {
			finalizeBlock, _ = previousEpochFinalizeBlock(epochStatus.Epoch, epochStatus.TEpochBlocks, epochStatus.FinalizeBlock)
		}
		settlementRpcUrl = epochStatus.RpcUrl
		if 0 < epochStatus.ChainID {
			chainId = uint64(epochStatus.ChainID)
		}
	}
	currentBlock := uint64(0)
	if 0 < finalizeBlock {
		readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		currentBlock = claimBlockNumber(readCtx, rpcUrls, settlementRpcUrl, chainId)
		cancel()
		if finalizeBlock <= currentBlock {
			// the epoch is final, so the refusal has another cause
			return
		}
	}
	lines := claimWaitLines(uint64(epoch), finalizeBlock, currentBlock, time.Now())
	if currentBlock == 0 {
		lines = claimScheduleLines(finalizeBlock, currentBlock, time.Now())
	}
	for _, line := range lines {
		fmt.Println(line)
	}
}
