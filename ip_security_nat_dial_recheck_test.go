package connect

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// The host's addresses can change between the nat's check and the socket. This
// runs real tcp and udp flows: the destination becomes local after the nat
// admitted it, and the guard carried on the dial context must refuse it at the
// socket. The dialer refuses every dial, so no packet leaves the host.
func TestProviderNatFlowRechecksAtTheSocket(t *testing.T) {
	SetProviderObservedAddresses(nil)
	ctx, cancel := context.WithCancel(context.Background())
	type result struct {
		network string
		err     error
	}
	results := make(chan result, 8)
	dial := &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			SetProviderObservedAddresses([]netip.Addr{netip.MustParseAddr(providerLocalTestOther)})
			control := DefaultConnectSettings().NetDialer().ControlContext
			results <- result{network: network, err: control(ctx, network+"4", address, nil)}
			return nil, errors.New("test dialer")
		},
	}
	settings := DefaultLocalUserNatSettings()
	settings.TcpBufferSettings.DialContextSettings = dial
	settings.UdpBufferSettings.DialContextSettings = dial
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), DefaultClientSettings())
	nat := NewLocalUserNat(ctx, "provider-local-recheck", nil, settings)
	provider := NewRemoteUserNatProvider(client, nat, nil, DefaultRemoteUserNatProviderSettings())
	t.Cleanup(func() {
		provider.Close()
		nat.Close()
		client.Cancel()
		cancel()
		SetProviderObservedAddresses(nil)
	})

	udp := ipOosUdpPacket(&IpPath{
		Version:         4,
		Protocol:        IpProtocolUdp,
		SourceIp:        net.ParseIP("10.0.0.2").To4(),
		SourcePort:      40021,
		DestinationIp:   net.ParseIP(providerLocalTestOther).To4(),
		DestinationPort: 443,
	}, []byte("recheck"))
	for network, packet := range map[string][]byte{
		"tcp": providerLocalTestSyn(providerLocalTestOther, 40020),
		"udp": udp,
	} {
		// admitted by the nat while the destination is still ordinary
		SetProviderObservedAddresses(nil)
		if !nat.SendPacketWithTimeout(TransferPath{SourceId: NewId()}, protocol.ProvideMode_Public, MessagePoolCopy(packet), time.Second) {
			t.Fatalf("%s: the nat did not take the packet", network)
		}
		select {
		case r := <-results:
			var refused *ProviderDialRefusedError
			if r.network != network || !errors.As(r.err, &refused) {
				t.Fatalf("%s: dialed %s, socket control = %v, want a refusal", network, r.network, r.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: no dial", network)
		}
	}
}
