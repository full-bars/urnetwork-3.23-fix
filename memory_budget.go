package connect

import (
	"sync/atomic"
)

// An advisory process-wide default SIZING TARGET, not an admission budget.
// Constructors copy its current value into new per-instance queue, receive,
// socket and cache limits. Independent instances never share a mutable
// admission root through this target. It is separate from the Go runtime soft
// memory limit; hosts set both through sdk.SetMemoryLimit.
//
// A zero target (the default) leaves every setting at its unscaled default.
// Settings sample it when a Default*Settings constructor runs, so it must be
// set before constructing the objects it should size. The
// mobile hosts set it at process start, before any device exists.

// budgets at or above the reference use the unscaled defaults; smaller
// budgets scale the memory-dominant settings proportionally, down to
// per-setting floors
var referenceMemoryBudgetByteCount = mib(64)

var memoryBudgetByteCount atomic.Int64

func newDefaultPlatformTransportBudget(budgetByteCount ByteCount) *PlatformTransportBudget {
	return newDefaultPlatformTransportBudgetWithParent(budgetByteCount, nil)
}

func newDefaultPlatformTransportBudgetWithParent(
	budgetByteCount ByteCount,
	parent *PlatformTransportBudget,
) *PlatformTransportBudget {
	return newPlatformTransportBudget(
		// Keep the normal share at one quarter, but leave room for one H3
		// carrier at the supported low-memory floor. Without this matching
		// floor, an explicit H3 selection on the 8 MiB legacy host target
		// would wait forever on a 2 MiB aggregate budget for a 3 MiB claim.
		min(budgetByteCount, max(mib(3), budgetByteCount/4)),
		16,
		parent,
	)
}

// NewPlatformTransportBudgetForMemoryTarget creates an independent carrier
// limit for one lifecycle owner. The owner passes the returned pointer to its
// descendant transports. A nonpositive target uses the unscaled default
// values, never a process-shared admission root.
func NewPlatformTransportBudgetForMemoryTarget(
	memoryTargetByteCount ByteCount,
) *PlatformTransportBudget {
	if memoryTargetByteCount <= 0 {
		return DefaultPlatformTransportBudget()
	}
	return newDefaultPlatformTransportBudget(memoryTargetByteCount)
}

// SetMemoryBudget sets only the process-wide default sizing target. It never
// creates or changes a shared admission budget. Zero disables scaling.
func SetMemoryBudget(budgetByteCount ByteCount) {
	memoryBudgetByteCount.Store(budgetByteCount)
}

func MemoryBudget() ByteCount {
	return memoryBudgetByteCount.Load()
}

// DefaultPlatformTransportBudget returns a fresh budget with default limit
// values. Callers that construct multiple transports for one lifecycle owner
// must retain and pass this pointer explicitly; separate calls never share
// admission capacity.
func DefaultPlatformTransportBudget() *PlatformTransportBudget {
	budgetByteCount := MemoryBudget()
	if budgetByteCount <= 0 {
		budgetByteCount = referenceMemoryBudgetByteCount
	}
	return newDefaultPlatformTransportBudget(budgetByteCount)
}

// memoryScale returns the budget scale in (0, 1]
func memoryTargetScale(budgetByteCount ByteCount) float64 {
	if budgetByteCount <= 0 || referenceMemoryBudgetByteCount <= budgetByteCount {
		return 1
	}
	return float64(budgetByteCount) / float64(referenceMemoryBudgetByteCount)
}

func memoryScale() float64 {
	return memoryTargetScale(memoryBudgetByteCount.Load())
}

// isLowMemoryTarget reports whether an explicit memory target below the 64 MiB
// reference is active (e.g. a phone/low-memory tier). Zero (unset) and targets
// at or above 64 MiB return false.
func isLowMemoryTarget(budgetByteCount ByteCount) bool {
	return 0 < budgetByteCount && budgetByteCount < referenceMemoryBudgetByteCount
}

func isLowMemoryBudget() bool {
	return isLowMemoryTarget(memoryBudgetByteCount.Load())
}

// MemoryTargetScaledByteCount scales one default byte count from an explicit
// owner target instead of the process-global target. A nonpositive target
// retains the unscaled default; floorByteCount preserves the working minimum.
func MemoryTargetScaledByteCount(
	memoryTargetByteCount ByteCount,
	unscaledByteCount ByteCount,
	floorByteCount ByteCount,
) ByteCount {
	scaledByteCount := ByteCount(
		memoryTargetScale(memoryTargetByteCount) * float64(unscaledByteCount),
	)
	return max(floorByteCount, scaledByteCount)
}

// MemoryScaledByteCount scales a default byte count by the memory budget,
// with a floor that preserves a working minimum
func MemoryScaledByteCount(unscaledByteCount ByteCount, floorByteCount ByteCount) ByteCount {
	scaledByteCount := ByteCount(memoryScale() * float64(unscaledByteCount))
	return max(floorByteCount, scaledByteCount)
}

// MemoryScaledCount scales a default count by the memory budget,
// with a floor that preserves a working minimum
func MemoryScaledCount(unscaledCount int, floorCount int) int {
	scaledCount := int(memoryScale() * float64(unscaledCount))
	return max(floorCount, scaledCount)
}

// The sizing target at and below which a low-tier count
// (memoryTargetLowTierCount) takes its low-memory value (32 MiB).
var lowMemoryTierBudgetByteCount = mib(32)

// MemoryLowTierCount sizes a default count from the process sizing target
// (memoryTargetLowTierCount).
func MemoryLowTierCount(unscaledCount int, lowTierCount int) int {
	return memoryTargetLowTierCount(MemoryBudget(), unscaledCount, lowTierCount)
}

// memoryTargetLowTierCount sizes a count that no ledger charges: lowTierCount
// at a target at or below lowMemoryTierBudgetByteCount, unscaledCount with no
// target or at or above the 64 MiB reference, and linear between the two.
func memoryTargetLowTierCount(memoryTargetByteCount ByteCount, unscaledCount int, lowTierCount int) int {
	if memoryTargetByteCount <= 0 || referenceMemoryBudgetByteCount <= memoryTargetByteCount {
		return unscaledCount
	}
	if memoryTargetByteCount <= lowMemoryTierBudgetByteCount {
		return lowTierCount
	}
	fraction := float64(memoryTargetByteCount-lowMemoryTierBudgetByteCount) /
		float64(referenceMemoryBudgetByteCount-lowMemoryTierBudgetByteCount)
	return lowTierCount + int(fraction*float64(unscaledCount-lowTierCount))
}

// scaledPow2WindowSize scales a base window size by the memory budget and
// returns a power-of-two value clamped to [minWindowSize, maxWindowSize].
// Used for the TCP initial window: a memory-constrained box starts flows at a
// smaller warmup window, a RAM-rich box at the full base.
func scaledPow2WindowSize(baseByteCount, minWindowSize, maxWindowSize ByteCount) uint32 {
	scaled := MemoryScaledByteCount(baseByteCount, minWindowSize)
	if scaled < minWindowSize {
		scaled = minWindowSize
	}
	if maxWindowSize < scaled {
		scaled = maxWindowSize
	}
	// Round down to a power of two (clamped >= min). Guard against v*2
	// overflow so a scaled value >= 2^31 cannot loop forever.
	v := uint32(1)
	for v <= uint32(maxWindowSize)/2 && v*2 <= uint32(scaled) {
		v *= 2
	}
	if v < uint32(minWindowSize) {
		v = uint32(minWindowSize)
	}
	return v
}

var lowMemoryTierBudgetByteCount = mib(32)

// MemoryLowTierCount sizes a default count from the process sizing target
// (memoryTargetLowTierCount).
func MemoryLowTierCount(unscaledCount int, lowTierCount int) int {
	return memoryTargetLowTierCount(MemoryBudget(), unscaledCount, lowTierCount)
}

// memoryTargetLowTierCount sizes a count that no ledger charges, whose
// linearly scaled value would still be far past what the low-memory tier can
// hold: lowTierCount at a target at or below lowMemoryTierBudgetByteCount,
// unscaledCount with no target or at or above the reference, and linear
// between the two, so Android's 64 MiB, the desktop and an unset target keep
// the unscaled default.
func memoryTargetLowTierCount(memoryTargetByteCount ByteCount, unscaledCount int, lowTierCount int) int {
	if memoryTargetByteCount <= 0 || referenceMemoryBudgetByteCount <= memoryTargetByteCount {
		return unscaledCount
	}
	if memoryTargetByteCount <= lowMemoryTierBudgetByteCount {
		return lowTierCount
	}
	fraction := float64(memoryTargetByteCount-lowMemoryTierBudgetByteCount) /
		float64(referenceMemoryBudgetByteCount-lowMemoryTierBudgetByteCount)
	return lowTierCount + int(fraction*float64(unscaledCount-lowTierCount))
}
