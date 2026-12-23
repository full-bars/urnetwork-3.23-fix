package connect

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// An echo backend whose writes never finish, so its flow's sender stalls in
// the first one. Both calls end with the flow.
type natSendShardStalledEcho struct {
	ctx context.Context
}

func (self *natSendShardStalledEcho) WriteEcho(time.Time, int, uint16, []byte) error {
	<-self.ctx.Done()
	return net.ErrClosed
}

func (self *natSendShardStalledEcho) ReadEcho(time.Time) (uint16, []byte, error) {
	<-self.ctx.Done()
	return 0, nil, net.ErrClosed
}

func (self *natSendShardStalledEcho) Close() {}

// buildMinimalIpv4Packet constructs a pooled IPv4 packet with valid checksums
// for TCP, UDP, or ICMP echo request.
func buildMinimalIpv4TcpPacket(srcIP, dstIP net.IP, srcPort, dstPort uint16, seq uint32, flags byte, payload []byte) []byte {
	totalLen := 20 + 20 + len(payload)
	pkt := MessagePoolGet(totalLen)
	clear(pkt)
	pkt[0] = 0x45
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	pkt[8] = 64
	pkt[9] = byte(ipProtocolNumberTcp)
	copy(pkt[12:16], srcIP.To4())
	copy(pkt[16:20], dstIP.To4())
	binary.BigEndian.PutUint16(pkt[10:12], ipv4HeaderChecksum(pkt[:20]))

	tcp := pkt[20:]
	binary.BigEndian.PutUint16(tcp[0:2], srcPort)
	binary.BigEndian.PutUint16(tcp[2:4], dstPort)
	binary.BigEndian.PutUint32(tcp[4:8], seq)
	tcp[12] = 5 << 4
	tcp[13] = flags
	binary.BigEndian.PutUint16(tcp[14:16], 65535)
	copy(tcp[20:], payload)
	binary.BigEndian.PutUint16(tcp[16:18], ipv4TransportChecksum(srcIP.To4(), dstIP.To4(), byte(ipProtocolNumberTcp), tcp))
	return pkt
}

func buildMinimalIpv4UdpPacket(srcIP, dstIP net.IP, srcPort, dstPort uint16, payload []byte) []byte {
	udpLen := 8 + len(payload)
	totalLen := 20 + udpLen
	pkt := MessagePoolGet(totalLen)
	clear(pkt)
	pkt[0] = 0x45
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	pkt[8] = 64
	pkt[9] = byte(ipProtocolNumberUdp)
	copy(pkt[12:16], srcIP.To4())
	copy(pkt[16:20], dstIP.To4())
	binary.BigEndian.PutUint16(pkt[10:12], ipv4HeaderChecksum(pkt[:20]))

	udp := pkt[20:]
	binary.BigEndian.PutUint16(udp[0:2], srcPort)
	binary.BigEndian.PutUint16(udp[2:4], dstPort)
	binary.BigEndian.PutUint16(udp[4:6], uint16(udpLen))
	copy(udp[8:], payload)
	return pkt
}

func buildMinimalIpv4IcmpEchoPacket(srcIP, dstIP net.IP, id, seq uint16, payload []byte) []byte {
	icmpLen := 8 + len(payload)
	totalLen := 20 + icmpLen
	pkt := MessagePoolGet(totalLen)
	clear(pkt)
	pkt[0] = 0x45
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	pkt[8] = 64
	pkt[9] = byte(ipProtocolNumberIcmp4)
	copy(pkt[12:16], srcIP.To4())
	copy(pkt[16:20], dstIP.To4())
	binary.BigEndian.PutUint16(pkt[10:12], ipv4HeaderChecksum(pkt[:20]))

	icmp := pkt[20:]
	icmp[0] = 8 // Echo Request
	icmp[1] = 0
	binary.BigEndian.PutUint16(icmp[4:6], id)
	binary.BigEndian.PutUint16(icmp[6:8], seq)
	copy(icmp[8:], payload)
	binary.BigEndian.PutUint16(icmp[2:4], ipv4HeaderChecksum(icmp))
	return pkt
}

func ipv4HeaderChecksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i : i+2]))
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

func ipv4TransportChecksum(srcIP, dstIP []byte, proto byte, seg []byte) uint16 {
	var sum uint32
	sum += uint32(binary.BigEndian.Uint16(srcIP[0:2]))
	sum += uint32(binary.BigEndian.Uint16(srcIP[2:4]))
	sum += uint32(binary.BigEndian.Uint16(dstIP[0:2]))
	sum += uint32(binary.BigEndian.Uint16(dstIP[2:4]))
	sum += uint32(proto)
	sum += uint32(len(seg))
	for i := 0; i+1 < len(seg); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(seg[i : i+2]))
	}
	if len(seg)%2 == 1 {
		sum += uint32(seg[len(seg)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

// The local nat's send shard hands a packet to its flow without waiting
// (runShard). One flow whose upstream stopped reading fills its send queue;
// the next packet for it is dropped and counted in FlowQueueFullDropCount,
// and another flow pinned to the same shard establishes and receives immediately
// in 0s of virtual time while the stalled flow still holds its full queue.
func TestNatSendShardNeverWaitsOnAFullFlow(t *testing.T) {
	for _, stalledProtocol := range []IpProtocol{IpProtocolTcp, IpProtocolUdp, IpProtocolIcmp} {
		t.Run(stalledProtocol.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testNatSendShardNeverWaitsOnAFullFlow(t, stalledProtocol)
			})
		})
	}
}

func testNatSendShardNeverWaitsOnAFullFlow(t *testing.T, stalledProtocol IpProtocol) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	settings := DefaultLocalUserNatSettings()
	settings.Log = NewNoopLogger()
	settings.UdpBufferSettings.SharedSocketLifecycle = false
	settings.TcpBufferSettings.SequenceBufferSize = 2
	settings.UdpBufferSettings.SequenceBufferSize = 2
	settings.IcmpBufferSettings.SequenceBufferSize = 2
	settings.TcpBufferSettings.WriteTimeout = 60 * time.Second
	settings.UdpBufferSettings.WriteTimeout = 15 * time.Second
	settings.IcmpBufferSettings.WriteTimeout = 15 * time.Second

	sourceIp := net.IPv4(192, 0, 2, 1).To4()
	stalledIp := net.IPv4(198, 51, 100, 1).To4()
	healthyIp := net.IPv4(203, 0, 113, 1).To4()
	const sourcePort, stalledPort = 40000, 1001
	const icmpIdentifier = 7

	// In-memory upstreams: the stalled flow's upstream never reads, so its
	// write blocks and fills its send queue.
	stalledLocal, stalledUpstream := net.Pipe()
	defer stalledLocal.Close()
	defer stalledUpstream.Close()

	healthyLocal, healthyUpstream := net.Pipe()
	defer healthyLocal.Close()
	defer healthyUpstream.Close()

	var healthyPort uint16 = 1002
	dial := &DialContextSettings{DialContext: func(_ context.Context, network string, address string) (net.Conn, error) {
		_, port, _ := net.SplitHostPort(address)
		if strings.HasPrefix(network, "tcp") && port == strconv.Itoa(int(healthyPort)) {
			return healthyLocal, nil
		}
		if port == strconv.Itoa(stalledPort) {
			return stalledLocal, nil
		}
		return nil, errors.New("unexpected dial: " + network + " " + address)
	}}
	settings.TcpBufferSettings.DialContextSettings = dial
	settings.UdpBufferSettings.DialContextSettings = dial
	prevIcmpFactory := setIcmpEgressFactory(func(ctx context.Context, _ int, _ net.IP, _ *IcmpBufferSettings) (icmpEgress, error) {
		return &natSendShardStalledEcho{ctx: ctx}, nil
	})
	defer setIcmpEgressFactory(prevIcmpFactory)

	var stalledQueueFull atomic.Pointer[func() bool]
	settings.TcpBufferSettings.beforeSequenceSendForTest = func(sequence *TcpSequence) {
		if sequence.destinationPort == stalledPort {
			full := func() bool { return len(sequence.sendItems.in()) == cap(sequence.sendItems.in()) }
			stalledQueueFull.Store(&full)
		}
	}
	settings.UdpBufferSettings.beforeSequenceSendForTest = func(sequence *UdpSequence) {
		full := func() bool { return len(sequence.sendItems.in()) == cap(sequence.sendItems.in()) }
		stalledQueueFull.Store(&full)
	}
	settings.IcmpBufferSettings.beforeSequenceSendForTest = func(sequence *IcmpSequence) {
		full := func() bool { return len(sequence.sendItems) == cap(sequence.sendItems) }
		stalledQueueFull.Store(&full)
	}

	nat := NewLocalUserNat(ctx, "send-shard", nil, settings)
	defer nat.Close()

	// Pick a healthy TCP port that hashes to the exact same shard as the stalled flow.
	var stalledSample []byte
	switch stalledProtocol {
	case IpProtocolTcp:
		stalledSample = buildMinimalIpv4TcpPacket(sourceIp, stalledIp, sourcePort, stalledPort, 1, 0x02, nil)
	case IpProtocolUdp:
		stalledSample = buildMinimalIpv4UdpPacket(sourceIp, stalledIp, sourcePort, stalledPort, []byte("x"))
	case IpProtocolIcmp:
		stalledSample = buildMinimalIpv4IcmpEchoPacket(sourceIp, stalledIp, icmpIdentifier, 1, []byte("x"))
	}
	targetShard := nat.pickShard(stalledSample)
	MessagePoolReturn(stalledSample)

	for p := uint16(1002); p < 20000; p++ {
		probe := buildMinimalIpv4TcpPacket(sourceIp, healthyIp, sourcePort, p, 1, 0x02, nil)
		s := nat.pickShard(probe)
		MessagePoolReturn(probe)
		if s == targetShard {
			healthyPort = p
			break
		}
	}

	var healthySynAck atomic.Bool
	unsub := nat.AddReceivePacketCallback(func(_ TransferPath, _ protocol.ProvideMode, ipPath *IpPath, _ []byte) {
		if ipPath != nil && ipPath.Protocol == IpProtocolTcp && ipPath.DestinationPort == int(healthyPort) {
			healthySynAck.Store(true)
		}
	})
	defer unsub()

	source := TransferPath{SourceId: NewId()}
	payload := make([]byte, 64)

	// Open the stalled flow and fill its send queue.
	switch stalledProtocol {
	case IpProtocolTcp:
		nat.SendPacket(source, protocol.ProvideMode_Public, buildMinimalIpv4TcpPacket(sourceIp, stalledIp, sourcePort, stalledPort, 1, 0x02, nil), time.Second)
		synctest.Wait()
		for i := 0; i < 6; i++ {
			nat.SendPacket(source, protocol.ProvideMode_Public, buildMinimalIpv4TcpPacket(sourceIp, stalledIp, sourcePort, stalledPort, uint32(2+i*len(payload)), 0x18, payload), time.Second)
			synctest.Wait()
		}
	case IpProtocolUdp:
		for i := 0; i < 6; i++ {
			nat.SendPacket(source, protocol.ProvideMode_Public, buildMinimalIpv4UdpPacket(sourceIp, stalledIp, sourcePort, stalledPort, payload), time.Second)
			synctest.Wait()
		}
	case IpProtocolIcmp:
		for i := 0; i < 6; i++ {
			nat.SendPacket(source, protocol.ProvideMode_Public, buildMinimalIpv4IcmpEchoPacket(sourceIp, stalledIp, icmpIdentifier, uint16(i+1), payload), time.Second)
			synctest.Wait()
		}
	}

	fullFn := stalledQueueFull.Load()
	if fullFn == nil || !(*fullFn)() {
		t.Fatalf("stalled %s flow queue did not fill", stalledProtocol)
	}
	dropsBefore := nat.FlowStats().FlowQueueFullDropCount

	// Send one more packet to the full flow AND a SYN for the healthy flow on
	// the same shard. Measure virtual time until the healthy flow gets its SYN-ACK.
	start := time.Now()
	switch stalledProtocol {
	case IpProtocolTcp:
		nat.SendPacket(source, protocol.ProvideMode_Public, buildMinimalIpv4TcpPacket(sourceIp, stalledIp, sourcePort, stalledPort, 1000, 0x18, payload), time.Second)
	case IpProtocolUdp:
		nat.SendPacket(source, protocol.ProvideMode_Public, buildMinimalIpv4UdpPacket(sourceIp, stalledIp, sourcePort, stalledPort, payload), time.Second)
	case IpProtocolIcmp:
		nat.SendPacket(source, protocol.ProvideMode_Public, buildMinimalIpv4IcmpEchoPacket(sourceIp, stalledIp, icmpIdentifier, 99, payload), time.Second)
	}
	nat.SendPacket(source, protocol.ProvideMode_Public, buildMinimalIpv4TcpPacket(sourceIp, healthyIp, sourcePort, healthyPort, 1, 0x02, nil), time.Second)
	synctest.Wait()
	elapsed := time.Since(start)

	if !healthySynAck.Load() {
		t.Fatalf("healthy TCP flow on same shard did not receive SYN-ACK")
	}
	if elapsed != 0 {
		t.Fatalf("healthy flow waited %v behind stalled %s flow, want 0", elapsed, stalledProtocol)
	}
	if got := nat.FlowStats().FlowQueueFullDropCount; got <= dropsBefore {
		t.Fatalf("FlowQueueFullDropCount did not advance: before=%d after=%d", dropsBefore, got)
	}
}
