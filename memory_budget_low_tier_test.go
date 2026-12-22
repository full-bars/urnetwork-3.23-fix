package connect

import (
	"testing"
)

func TestMemoryLowTierCountShapeAndDefaults(t *testing.T) {
	prev := MemoryBudget()
	defer SetMemoryBudget(prev)

	// Unset (0) and >= 64 MiB keep the unscaled default.
	if got := memoryTargetLowTierCount(0, 65536, 4096); got != 65536 {
		t.Fatalf("target=0: got %d, want 65536", got)
	}
	if got := memoryTargetLowTierCount(mib(64), 65536, 4096); got != 65536 {
		t.Fatalf("target=64MiB: got %d, want 65536", got)
	}
	if got := memoryTargetLowTierCount(mib(128), 65536, 4096); got != 65536 {
		t.Fatalf("target=128MiB: got %d, want 65536", got)
	}

	// <= 32 MiB takes the low-tier floor.
	if got := memoryTargetLowTierCount(mib(32), 65536, 4096); got != 4096 {
		t.Fatalf("target=32MiB: got %d, want 4096", got)
	}
	if got := memoryTargetLowTierCount(mib(28), 65536, 4096); got != 4096 {
		t.Fatalf("target=28MiB: got %d, want 4096", got)
	}

	// Midpoint (48 MiB) is linear halfway between 4096 and 65536.
	if got := memoryTargetLowTierCount(mib(48), 65536, 4096); got != 4096+(65536-4096)/2 {
		t.Fatalf("target=48MiB: got %d, want %d", got, 4096+(65536-4096)/2)
	}

	// Verify all low-tier defaults at 28 MiB vs 0.
	SetMemoryBudget(0)
	if got := DefaultDmcaSecurityPolicySettings().MaxFlows; got != 65536 {
		t.Fatalf("unscaled DMCA MaxFlows = %d, want 65536", got)
	}
	if got := DefaultReceiveBufferSettings().MaxPeerSequenceCount; got != defaultPeerSlotLimit() {
		t.Fatalf("unscaled MaxPeerSequenceCount = %d, want %d", got, defaultPeerSlotLimit())
	}
	if got := DefaultEncryptionSettings().MaxSessionCount; got != defaultPeerSlotLimit() {
		t.Fatalf("unscaled MaxSessionCount = %d, want %d", got, defaultPeerSlotLimit())
	}
	if got := DefaultStreamBufferSettings().MaxStreamSequenceCount; got != 1024 {
		t.Fatalf("unscaled MaxStreamSequenceCount = %d, want 1024", got)
	}

	SetMemoryBudget(mib(28))
	if got := DefaultDmcaSecurityPolicySettings().MaxFlows; got != 4096 {
		t.Fatalf("28 MiB DMCA MaxFlows = %d, want 4096", got)
	}
	if got := DefaultReceiveBufferSettings().MaxPeerSequenceCount; got != 40 {
		t.Fatalf("28 MiB MaxPeerSequenceCount = %d, want 40", got)
	}
	if got := DefaultEncryptionSettings().MaxSessionCount; got != 32 {
		t.Fatalf("28 MiB MaxSessionCount = %d, want 32", got)
	}
	if got := DefaultStreamBufferSettings().MaxStreamSequenceCount; got != 16 {
		t.Fatalf("28 MiB MaxStreamSequenceCount = %d, want 16", got)
	}
}
