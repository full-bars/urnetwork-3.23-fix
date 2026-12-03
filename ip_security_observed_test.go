package connect

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"
)

// The platform reports the address a provider is reachable from; a provider
// behind a NAT gateway has no such address on an interface, so this setter is
// the only way the dial control can learn it.
func TestProviderObservedAddressIsRefusedAtDial(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	previous := processProviderLocalNetworks
	settings := defaultProviderLocalNetworksSettings()
	settings.RefreshInterval = 0
	processProviderLocalNetworks = newProviderLocalNetworks(ctx, settings, func() ([]net.Addr, error) {
		return nil, nil
	}, time.After)
	t.Cleanup(func() {
		cancel()
		processProviderLocalNetworks = previous
	})
	observed := netip.MustParseAddr("8.8.8.8")
	SetProviderObservedAddresses([]netip.Addr{observed})
	t.Cleanup(func() { SetProviderObservedAddresses(nil) })

	err := ProviderDialControl("tcp", observed.String()+":443", nil)
	if err == nil {
		t.Fatalf("dial to the observed public address was allowed")
	}
	refused, ok := err.(*ProviderDialRefusedError)
	if !ok {
		t.Fatalf("refusal = %T, want *ProviderDialRefusedError", err)
	}
	if refused.Reason != SecurityPolicyReasonProviderLocal {
		t.Fatalf("reason = %v, want provider-local", refused.Reason)
	}

	if err := ProviderDialControl("tcp", "1.1.1.1:443", nil); err != nil {
		t.Fatalf("ordinary public destination refused: %v", err)
	}
}
