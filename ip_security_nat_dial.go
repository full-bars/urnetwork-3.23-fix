package connect

// The provider-local rule at the nat. The packet policy judges a destination
// when a packet arrives. The host's addresses can change before the flow's
// socket opens, so the nat judges the numeric destination again. Every
// relationship but Network is checked: a same-network source is the owner's
// own device and may reach this host and its LAN.

import (
	"context"
	"net"
	"sync/atomic"

	"github.com/urnetwork/connect/protocol"
)

// providerNatDialPolicy is one nat's slot for the guard of the provider that
// attaches to it. It stays empty on a nat with no provider (client side).
type providerNatDialPolicy struct {
	current atomic.Pointer[providerLocalGuard]
}

// guard is nil safe: settings built without a nat have no slot.
func (self *providerNatDialPolicy) guard() *providerLocalGuard {
	if self == nil {
		return nil
	}
	return self.current.Load()
}

// refuse is the nat's check of one numeric destination ("ip:port").
func (self *providerNatDialPolicy) refuse(mode protocol.ProvideMode, address string) (*providerLocalGuard, error) {
	guard := self.guard()
	if guard == nil || mode == protocol.ProvideMode_Network {
		return nil, nil
	}
	return guard, guard.networks.inspectDial(address, guard.settings)
}

// providerNatDialKey carries the guard to the final socket of a direct dial
// (providerEgressDialer).
type providerNatDialKey struct{}

// providerNatClientKey marks a dial made for a client's flow, as opposed to one
// of the provider's own.
type providerNatClientKey struct{}

// isProviderNatClientDial reports whether ctx carries a client flow's dial.
func isProviderNatClientDial(ctx context.Context) bool {
	marked, _ := ctx.Value(providerNatClientKey{}).(bool)
	return marked
}

// dialProviderNatDestination dials a nat flow's upstream. Custom and proxied
// dials get the same destination check. A direct dial checks again at the
// socket.
func dialProviderNatDestination(policy *providerNatDialPolicy, settings *ConnectSettings, mode protocol.ProvideMode, ctx context.Context, network string, address string) (net.Conn, error) {
	guard, err := policy.refuse(mode, address)
	if err != nil {
		return nil, err
	}
	if guard != nil && settings.ProxySettings == nil {
		ctx = context.WithValue(ctx, providerNatDialKey{}, guard)
	}
	return settings.DialContext(context.WithValue(ctx, providerNatClientKey{}, true), network, address)
}

// withProviderDialPolicy copies the buffer settings so that this nat owns one
// policy slot, and a provider attaching later cannot change another nat that
// was built from the same settings.
func withProviderDialPolicy(settings *LocalUserNatSettings) (*LocalUserNatSettings, *providerNatDialPolicy) {
	policy := &providerNatDialPolicy{}
	copied := *settings
	if copied.UdpBufferSettings != nil {
		udpCopied := *copied.UdpBufferSettings
		udpCopied.providerDialPolicy = policy
		copied.UdpBufferSettings = &udpCopied
	}
	if copied.TcpBufferSettings != nil {
		tcpCopied := *copied.TcpBufferSettings
		tcpCopied.providerDialPolicy = policy
		copied.TcpBufferSettings = &tcpCopied
	}
	if copied.IcmpBufferSettings != nil {
		icmpCopied := *copied.IcmpBufferSettings
		icmpCopied.providerDialPolicy = policy
		copied.IcmpBufferSettings = &icmpCopied
	}
	return &copied, policy
}
