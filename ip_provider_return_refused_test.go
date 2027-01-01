package connect

import (
	"context"
	"net"
	"testing"
)

// A return the send queue refuses stays with the provider, which must give the
// pooled buffers back: the read-only share of the packet, and for protocol
// version 1 the marshaled frame. The packet is sized for the 16 KiB pool, which
// nothing else in this test takes from.
func TestRemoteUserNatProviderReleasesRefusedReturn(t *testing.T) {
	ipPath := &IpPath{
		Version:         4,
		Protocol:        IpProtocolUdp,
		SourceIp:        net.IPv4(203, 0, 113, 1).To4(),
		SourcePort:      443,
		DestinationIp:   net.IPv4(10, 0, 0, 2).To4(),
		DestinationPort: 40000,
	}
	for _, protocolVersion := range []int{1, 2} {
		ctx, cancel := context.WithCancel(context.Background())
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), DefaultClientSettings())
		settings := DefaultRemoteUserNatProviderSettings()
		settings.ProtocolVersion = protocolVersion
		nat := NewLocalUserNatWithDefaults(ctx, "refused-return", nil)
		provider := NewRemoteUserNatProvider(client, nat, nil, settings)
		// a canceled client refuses every send
		client.Cancel()

		taken, returned := MessagePoolTotals(16384)
		packet := MessagePoolGet(8000)
		for range 16 {
			provider.Receive(SourceId(NewId()), 0, ipPath, packet)
		}
		MessagePoolReturn(packet)
		afterTaken, afterReturned := MessagePoolTotals(16384)
		if outstanding := int64(afterTaken-taken) - int64(afterReturned-returned); outstanding != 0 {
			t.Errorf("protocol version %d: %d pooled buffers not released", protocolVersion, outstanding)
		}

		provider.Close()
		nat.Close()
		cancel()
	}
}
