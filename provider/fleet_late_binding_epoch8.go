package main

// The epoch 8 late-binding window: a one-time exception, for SN25 mainnet
// epoch 8 only, to the rule that a fleet binding starts no earlier than the
// settlement epoch after the one it lands in.
//
// Finney moved to node-subtensor runtime 497 at block 9,587,045 (2026-11-25),
// and the reviewed fleet runtime authority document for runtime 497 was
// published only at about 2026-11-27 20:40Z, after epoch 8 began at block
// 9,600,028 (2026-11-27 18:33:24Z). So no fleet could bind in time for epoch 8.
// A binding that lands from epoch 8's first block through block 9,615,060
// counts for epoch 8, starting when it lands.
//
// The window is block-exact: blocks 9,600,028 through 9,615,060. Block
// 9,615,061 is the fixed deadline, and it lands no earlier than
// 2026-11-29 20:40:00Z: block 9,600,763 carries 2026-11-27 21:00:24Z, 14,298
// blocks of 12 s earlier, and Finney's 12-second slots never produce blocks
// faster than that, so a skipped slot moves a later block later, never
// earlier.
//
// Only a binding signed to start at epoch 9, the earliest epoch the coordinator
// admits during epoch 8, is moved. It counts for epoch 8 only where the client
// has no binding in force for epoch 8: the window never displaces a binding
// made before epoch 8.
//
// The window must never generalize: there is no setting, and no other epoch,
// block range or deployment has one.

const (
	// The chain of the SN25 mainnet coordinator the window belongs to.
	fleetEpoch8LateBindingChainID uint64 = 964
	// The settlement epoch the window lets bindings count for.
	fleetEpoch8LateBindingEpoch uint64 = 8
	// Epoch 8's first block, the first block of the window.
	fleetEpoch8LateBindingFirstBlock uint64 = 9_600_028
	// The fixed first block after the window: the deadline, no earlier than
	// 2026-11-29 20:40:00Z.
	fleetEpoch8LateBindingEndBlock uint64 = 9_615_061
)

// The SN25 mainnet coordinator proxy, 0xC18925925E2B7bb9059b7d696b8c92762AE86406,
// the only coordinator the window belongs to.
var fleetEpoch8LateBindingCoordinator = [20]byte{
	0xc1, 0x89, 0x25, 0x92, 0x5e, 0x2b, 0x7b, 0xb9, 0x05, 0x9b,
	0x7d, 0x69, 0x6b, 0x8c, 0x92, 0x76, 0x2a, 0xe8, 0x64, 0x06,
}

// fleetEpoch8LateBindingDeployment reports whether a coordinator is the SN25
// mainnet coordinator the window belongs to.
func fleetEpoch8LateBindingDeployment(chainID uint64, coordinator [20]byte) bool {
	return chainID == fleetEpoch8LateBindingChainID && coordinator == fleetEpoch8LateBindingCoordinator
}

// fleetEpoch8LateBindingLanded reports whether a binding signed to start at
// validFromEpoch, whose FleetBound event is in landedBlock, landed in the
// window and so counts from epoch 8.
func fleetEpoch8LateBindingLanded(chainID uint64, coordinator [20]byte, validFromEpoch uint64, landedBlock uint64) bool {
	return fleetEpoch8LateBindingDeployment(chainID, coordinator) &&
		validFromEpoch == fleetEpoch8LateBindingEpoch+1 &&
		fleetEpoch8LateBindingFirstBlock <= landedBlock && landedBlock < fleetEpoch8LateBindingEndBlock
}

// fleetBindingFirstEpoch returns the first settlement epoch a binding counts
// for: its signed validFromEpoch, or epoch 8 for a binding that landed in the
// window.
func fleetBindingFirstEpoch(chainID uint64, coordinator [20]byte, validFromEpoch uint64, landedBlock uint64) uint64 {
	if fleetEpoch8LateBindingLanded(chainID, coordinator, validFromEpoch, landedBlock) {
		return fleetEpoch8LateBindingEpoch
	}
	return validFromEpoch
}
