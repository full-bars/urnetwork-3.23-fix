package connect

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/protocol"
)

// atNatDialGuardCustomPolicy is a provider policy a host brought itself. The
// provider-local rule is a property of the built-in policy, so the type switch
// that reads it has nothing to read here.
type atNatDialGuardCustomPolicy struct {
	SecurityPolicy
}

// The service anycast address the built-in provider-local guard refuses
// wherever the provider is (ip_security_local.go).
const atNatDialGuardRefusedAddress = "192.0.0.9:443"

// A LocalUserNat outlives the provider that attaches to it: nothing makes the
// nat single use, and the constructor accepts a nat a provider has already
// attached to. The dial guard at the nat is the guard of the provider attached
// NOW, so a provider with a custom security policy must not inherit the
// previous provider's, and a closing provider must not remove a newer
// provider's.
func TestTheNatDialGuardFollowsTheAttachedProvider(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), DefaultClientSettings())
	nat := NewLocalUserNat(ctx, "nat dial guard attach", nil, DefaultLocalUserNatSettings())
	t.Cleanup(func() {
		nat.Close()
		client.Cancel()
		cancel()
	})

	slot := nat.providerDialPolicy
	if slot == nil {
		t.Fatal("precondition: the nat has no dial policy slot")
	}
	if guard := slot.guard(); guard != nil {
		t.Fatal("precondition: a nat with no provider already has a dial guard")
	}

	first := NewRemoteUserNatProvider(client, nat, nil, DefaultRemoteUserNatProviderSettings())
	t.Cleanup(first.Close)
	firstGuard := slot.guard()
	if firstGuard == nil {
		t.Fatal("the built-in provider policy installed no guard at the nat")
	}
	if egress, ok := first.securityPolicy.(*egressSecurityPolicy); !ok || egress.providerLocal != firstGuard {
		t.Fatal("the nat holds a guard that is not the attached provider's")
	}
	// the user-visible shape of the guard: the built-in policy refuses this
	// destination on every provider host, and the nat asks the guard again
	// before a flow's socket opens
	if _, err := slot.refuse(protocol.ProvideMode_Public, atNatDialGuardRefusedAddress); err == nil {
		t.Fatalf("precondition: the built-in guard allows %s", atNatDialGuardRefusedAddress)
	}

	// a provider that brings its own policy has no provider-local rule of its
	// own, and must not take over the earlier provider's
	custom := DefaultRemoteUserNatProviderSettings()
	custom.EgressSecurityPolicyGenerator = func(ctx context.Context, stats *SecurityPolicyStatsCollector) SecurityPolicy {
		return &atNatDialGuardCustomPolicy{SecurityPolicy: DefaultEgressSecurityPolicyWithStats(ctx, stats)}
	}
	second := NewRemoteUserNatProvider(client, nat, nil, custom)
	t.Cleanup(second.Close)
	if guard := slot.guard(); guard != nil {
		t.Fatal("a provider with its own security policy inherited the previous provider's dial guard")
	}
	if _, err := slot.refuse(protocol.ProvideMode_Public, atNatDialGuardRefusedAddress); err != nil {
		t.Fatalf(
			"the closed-over provider's guard still refuses %s at the nat: %v",
			atNatDialGuardRefusedAddress, err)
	}

	// and an older provider closing does not take a newer provider's guard
	// with it
	third := NewRemoteUserNatProvider(client, nat, nil, DefaultRemoteUserNatProviderSettings())
	thirdGuard := slot.guard()
	if thirdGuard == nil || thirdGuard == firstGuard {
		t.Fatal("the third attach did not install its own guard")
	}
	second.Close()
	if guard := slot.guard(); guard != thirdGuard {
		t.Fatal("closing the provider that installed no guard removed the newer provider's")
	}
	first.Close()
	if guard := slot.guard(); guard != thirdGuard {
		t.Fatal("closing an older provider removed the newer provider's guard")
	}
	third.Close()
	if guard := slot.guard(); guard != nil {
		t.Fatal("the nat kept the guard of the provider that closed last")
	}
}
