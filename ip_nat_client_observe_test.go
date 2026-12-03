package connect

import (
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// testIpv4Udp builds a plain ipv4 udp packet. The parsers on these paths do not
// check the ip or udp checksum, so the headers carry zeroes there.
func testIpv4Udp(src, dst net.IP, srcPort, dstPort int, payload []byte) []byte {
	udp := make([]byte, UdpHeaderSize+len(payload))
	binary.BigEndian.PutUint16(udp[0:2], uint16(srcPort))
	binary.BigEndian.PutUint16(udp[2:4], uint16(dstPort))
	binary.BigEndian.PutUint16(udp[4:6], uint16(len(udp)))
	copy(udp[UdpHeaderSize:], payload)

	packet := make([]byte, Ipv4HeaderSizeWithoutExtensions+len(udp))
	packet[0] = 0x45
	binary.BigEndian.PutUint16(packet[2:4], uint16(len(packet)))
	packet[8] = 64
	packet[9] = byte(ipProtocolNumberUdp)
	copy(packet[12:16], src.To4())
	copy(packet[16:20], dst.To4())
	copy(packet[Ipv4HeaderSizeWithoutExtensions:], udp)
	return packet
}

func observeNextNATClient(t *testing.T) <-chan Id {
	t.Helper()
	observed := make(chan Id, 1)
	SetNATClientObserver(func(id Id, at time.Time) {
		select {
		case observed <- id:
		default:
		}
	})
	t.Cleanup(func() { SetNATClientObserver(nil) })
	return observed
}

// The return path of a relayed packet is a client sighting: without it a client
// that only receives never counts as active.
func TestProviderReceiveObservesNATClient(t *testing.T) {
	observed := observeNextNATClient(t)
	provider := newV6ExtReceiveProvider(t)

	source := TransferPath{SourceId: NewId()}
	path := dmcaIdleTestPath(6881)
	packet := testIpv4Udp(net.ParseIP("10.0.0.9"), net.ParseIP("198.51.100.7"), 42001, 6881, []byte("return"))
	provider.Receive(source, protocol.ProvideMode_Public, path, packet)

	select {
	case got := <-observed:
		if got != source.SourceId {
			t.Fatalf("observed %v, want the source %v", got, source.SourceId)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Receive did not observe the NAT client")
	}
}

// A packet forwarded from a client into the nat is the other half of the same
// sighting, and it is only recorded when the nat accepts the packet.
func TestProviderClientReceiveObservesNATClient(t *testing.T) {
	listener, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no ipv4 loopback: %v", err)
	}
	defer listener.Close()
	destination := listener.LocalAddr().(*net.UDPAddr)

	observed := observeNextNATClient(t)
	provider := newV6ExtReceiveProvider(t)

	id := NewId()
	source := TransferPath{SourceId: id}
	packet := testIpv4Udp(net.ParseIP("10.0.0.9"), destination.IP, 42002, destination.Port, []byte("forward"))
	pooled := MessagePoolCopy(packet)
	frame, err := ToFrame(&protocol.IpPacketToProvider{
		IpPacket: &protocol.IpPacket{PacketBytes: pooled},
	}, DefaultProtocolVersion)
	if err != nil {
		MessagePoolReturn(pooled)
		t.Fatal(err)
	}
	defer MessagePoolReturn(frame.MessageBytes)
	provider.ClientReceive(source, []*protocol.Frame{frame}, Peer{ProvideMode: protocol.ProvideMode_Public})

	// Delivery to the destination is what makes the observation meaningful.
	buf := make([]byte, 64)
	listener.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := listener.ReadFrom(buf); err != nil {
		t.Fatalf("the forwarded packet never reached the destination: %v", err)
	}
	select {
	case got := <-observed:
		if got != id {
			t.Fatalf("observed %v, want the source %v", got, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ClientReceive did not observe the NAT client")
	}
}
