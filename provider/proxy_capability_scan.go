package main

import "context"

// The scan runs checks through the same store as the background sweep. These
// context values let it borrow a larger socket pool and force a measurement
// without changing the stored TTLs or IPv6 intervals the sweep relies on.

type proxyScanSlotsKey struct{}
type proxyForceCheckKey struct{}

func withScanSlots(ctx context.Context, slots chan struct{}) context.Context {
	return context.WithValue(ctx, proxyScanSlotsKey{}, slots)
}

func scanSlotsFromContext(ctx context.Context) chan struct{} {
	slots, _ := ctx.Value(proxyScanSlotsKey{}).(chan struct{})
	return slots
}

func withForceCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, proxyForceCheckKey{}, true)
}

func forceCheckFromContext(ctx context.Context) bool {
	force, _ := ctx.Value(proxyForceCheckKey{}).(bool)
	return force
}

// slotsForCheck returns the scan's own pool when the check came from a scan.
// The global pool stays in charge of every other check.
func (self *proxyUDPCheckStore) slotsForCheck(ctx context.Context) chan struct{} {
	if slots := scanSlotsFromContext(ctx); slots != nil {
		return slots
	}
	return self.slots
}
