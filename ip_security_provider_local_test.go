package connect

// The provider-local rule on the ordinary provider path: a relationship other
// than Network must not reach this provider's own addresses, neither through
// the packet policy nor at the nat's socket. A Network relationship (the
// owner's own devices) is not restricted.

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

const (
	// stands in for the provider's own public address
	providerLocalTestOwn = "8.8.4.4"
	// an ordinary destination
	providerLocalTestOther = "1.1.1.1"
)

// providerLocalTestNat is a nat whose tcp dials are recorded and then refused,
// so no packet leaves the host.
func providerLocalTestNat(ctx context.Context, t *testing.T) (*LocalUserNat, chan string) {
	t.Helper()
	dials := make(chan string, 16)
	settings := DefaultLocalUserNatSettings()
	settings.TcpBufferSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			dials <- address
			return nil, errors.New("test dialer")
		},
	}
	return NewLocalUserNat(ctx, "provider-local-test", nil, settings), dials
}

func providerLocalTestProvider(t *testing.T) (*RemoteUserNatProvider, *LocalUserNat, chan string) {
	t.Helper()
	SetProviderObservedAddresses([]netip.Addr{netip.MustParseAddr(providerLocalTestOwn)})
	ctx, cancel := context.WithCancel(context.Background())
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), DefaultClientSettings())
	nat, dials := providerLocalTestNat(ctx, t)
	provider := NewRemoteUserNatProvider(client, nat, nil, DefaultRemoteUserNatProviderSettings())
	t.Cleanup(func() {
		provider.Close()
		nat.Close()
		client.Cancel()
		cancel()
		SetProviderObservedAddresses(nil)
	})
	return provider, nat, dials
}

func providerLocalTestSyn(destination string, sourcePort int) []byte {
	// 0x02 is SYN
	return blockerTestTcp4Packet(net.ParseIP(destination), sourcePort, 443, 0x02)
}

func providerLocalTestReceive(t *testing.T, provider *RemoteUserNatProvider, mode protocol.ProvideMode, packet []byte) {
	t.Helper()
	pooled := MessagePoolCopy(packet)
	frame, err := ToFrame(&protocol.IpPacketToProvider{
		IpPacket: &protocol.IpPacket{PacketBytes: pooled},
	}, DefaultProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	provider.ClientReceive(TransferPath{SourceId: NewId()}, []*protocol.Frame{frame}, Peer{ProvideMode: mode})
}

func expectDial(t *testing.T, dials chan string, destination string) {
	t.Helper()
	want := net.JoinHostPort(destination, "443")
	select {
	case address := <-dials:
		if address != want {
			t.Fatalf("dialed %s, want %s", address, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no dial, want %s", want)
	}
}

func expectNoDial(t *testing.T, dials chan string) {
	t.Helper()
	select {
	case address := <-dials:
		t.Fatalf("dialed %s, want no dial", address)
	case <-time.After(500 * time.Millisecond):
	}
}

func TestProviderPacketPolicyRefusesOwnAddressForPublic(t *testing.T) {
	provider, _, dials := providerLocalTestProvider(t)

	providerLocalTestReceive(t, provider, protocol.ProvideMode_Public, providerLocalTestSyn(providerLocalTestOther, 40001))
	expectDial(t, dials, providerLocalTestOther)

	r, err := provider.securityPolicy.Inspect(protocol.ProvideMode_Public, &IpPath{
		Version:         4,
		Protocol:        IpProtocolTcp,
		SourceIp:        net.ParseIP("10.0.0.2"),
		SourcePort:      40002,
		DestinationIp:   net.ParseIP(providerLocalTestOwn),
		DestinationPort: 443,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r != SecurityPolicyResultDrop {
		t.Fatalf("public to own address: policy = %s, want drop", r)
	}

	providerLocalTestReceive(t, provider, protocol.ProvideMode_Public, providerLocalTestSyn(providerLocalTestOwn, 40003))
	expectNoDial(t, dials)
}

func TestProviderNetworkModeReachesOwnAddress(t *testing.T) {
	provider, _, dials := providerLocalTestProvider(t)

	providerLocalTestReceive(t, provider, protocol.ProvideMode_Network, providerLocalTestSyn(providerLocalTestOwn, 40004))
	expectDial(t, dials, providerLocalTestOwn)
}

// the packet policy ran against an older view of the host, or was bypassed:
// the nat checks again before the socket
func TestProviderNatRefusesOwnAddressAtDial(t *testing.T) {
	_, nat, dials := providerLocalTestProvider(t)
	source := TransferPath{SourceId: NewId()}

	nat.SendPacketWithTimeout(source, protocol.ProvideMode_Public, MessagePoolCopy(providerLocalTestSyn(providerLocalTestOwn, 40005)), time.Second)
	expectNoDial(t, dials)

	nat.SendPacketWithTimeout(source, protocol.ProvideMode_Public, MessagePoolCopy(providerLocalTestSyn(providerLocalTestOther, 40006)), time.Second)
	expectDial(t, dials, providerLocalTestOther)

	nat.SendPacketWithTimeout(source, protocol.ProvideMode_Network, MessagePoolCopy(providerLocalTestSyn(providerLocalTestOwn, 40007)), time.Second)
	expectDial(t, dials, providerLocalTestOwn)
}

// until the host's addresses have been read once, a public relationship is
// allowed, except the addresses that need no read (an observed address here),
// and the owner's own devices are unaffected
func TestProviderUnreadHostAllowsPublicOnly(t *testing.T) {
	provider, _, _ := providerLocalTestProvider(t)
	networks, _ := dialTestNetworks(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	egress := provider.securityPolicy.(*egressSecurityPolicy)
	egress.providerLocal = newProviderLocalGuard(ctx, nil, networks)

	ipPath := &IpPath{
		Version:         4,
		Protocol:        IpProtocolTcp,
		SourceIp:        net.ParseIP("10.0.0.2"),
		SourcePort:      40009,
		DestinationIp:   net.ParseIP(providerLocalTestOther),
		DestinationPort: 443,
	}
	for mode, want := range map[protocol.ProvideMode]SecurityPolicyResult{
		protocol.ProvideMode_Public:  SecurityPolicyResultAllow,
		protocol.ProvideMode_Network: SecurityPolicyResultAllow,
	} {
		r, err := egress.Inspect(mode, ipPath, nil)
		if err != nil || r != want {
			t.Errorf("mode %s: policy = %s err = %v, want %s", mode, r, err, want)
		}
	}
	// the provider's own published address needs no interface read
	networks.setObservedAddresses([]netip.Addr{netip.MustParseAddr(providerLocalTestOwn)})
	own := *ipPath
	own.DestinationIp = net.ParseIP(providerLocalTestOwn)
	if r, _ := egress.Inspect(protocol.ProvideMode_Public, &own, nil); r != SecurityPolicyResultDrop {
		t.Errorf("the observed own address before the first read: %s, want drop", r)
	}
	networks.setObservedAddresses(nil)
}

// the udp and icmp buffers carry the same slot as tcp, and each nat its own
func TestProviderNatPolicyCoversEveryBufferOfOneNat(t *testing.T) {
	_, nat, _ := providerLocalTestProvider(t)
	slot := nat.providerDialPolicy
	if nat.settings.TcpBufferSettings.providerDialPolicy != slot ||
		nat.settings.UdpBufferSettings.providerDialPolicy != slot ||
		nat.settings.IcmpBufferSettings.providerDialPolicy != slot {
		t.Fatal("a buffer does not share the nat's slot")
	}
	own := net.JoinHostPort(providerLocalTestOwn, "0")
	if _, err := slot.refuse(protocol.ProvideMode_Public, own); err == nil {
		t.Error("public to own address was not refused")
	}
	if _, err := slot.refuse(protocol.ProvideMode_Network, own); err != nil {
		t.Errorf("network to own address refused: %v", err)
	}

	shared := DefaultLocalUserNatSettings()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := NewLocalUserNat(ctx, "first", nil, shared)
	defer first.Close()
	second := NewLocalUserNat(ctx, "second", nil, shared)
	defer second.Close()
	if first.providerDialPolicy == second.providerDialPolicy || shared.TcpBufferSettings.providerDialPolicy != nil {
		t.Fatal("two nats built from one settings share a slot")
	}
}

// a udp flow from a public relationship is refused before its socket
func TestProviderNatRefusesOwnAddressUdp(t *testing.T) {
	_, nat, _ := providerLocalTestProvider(t)
	_, err := dialProviderNatDestination(nat.providerDialPolicy, &nat.settings.UdpBufferSettings.ConnectSettings,
		protocol.ProvideMode_Public, context.Background(), "udp", net.JoinHostPort(providerLocalTestOwn, "443"))
	var refused *ProviderDialRefusedError
	if !errors.As(err, &refused) || refused.Reason != SecurityPolicyReasonProviderLocal {
		t.Fatalf("err = %v, want a provider-local refusal", err)
	}
}

// the host's addresses can change between the nat's check and the socket
func TestProviderEgressDialerRechecksAtTheSocket(t *testing.T) {
	provider, nat, _ := providerLocalTestProvider(t)
	_ = provider
	ctx := context.WithValue(context.Background(), providerNatDialKey{}, nat.providerDialPolicy.guard())
	dialer := DefaultConnectSettings().NetDialer()
	err := dialer.ControlContext(ctx, "tcp4", net.JoinHostPort(providerLocalTestOwn, "443"), nil)
	var refused *ProviderDialRefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("err = %v, want a refusal at the socket", err)
	}
}

// a nat with no provider attached is client side and keeps no guard
func TestNatWithoutProviderKeepsNoLocalGuard(t *testing.T) {
	SetProviderObservedAddresses([]netip.Addr{netip.MustParseAddr(providerLocalTestOwn)})
	ctx, cancel := context.WithCancel(context.Background())
	nat, dials := providerLocalTestNat(ctx, t)
	t.Cleanup(func() {
		nat.Close()
		cancel()
		SetProviderObservedAddresses(nil)
	})

	nat.SendPacketWithTimeout(TransferPath{SourceId: NewId()}, protocol.ProvideMode_Public, MessagePoolCopy(providerLocalTestSyn(providerLocalTestOwn, 40008)), time.Second)
	expectDial(t, dials, providerLocalTestOwn)
}
