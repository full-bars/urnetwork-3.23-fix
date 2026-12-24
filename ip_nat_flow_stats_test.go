package connect

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

func TestNatFlowCountersPeakAndStandalone(t *testing.T) {
	var c natFlowCounters
	c.init()

	// All-protocol peak is its own high-water mark, not the sum of protocol peaks.
	c.udp.indexed()
	c.udp.indexed()
	c.tcp.indexed()
	if got := c.flowCount.Load(); got != 3 {
		t.Fatalf("flowCount = %d, want 3", got)
	}
	if got := c.peakFlowCount.Load(); got != 3 {
		t.Fatalf("peakFlowCount = %d, want 3", got)
	}
	c.udp.unindexed()
	c.udp.unindexed()
	c.icmp.indexed()
	c.icmp.indexed()
	// Now live = 1 tcp + 2 icmp = 3; udp peak = 2, tcp peak = 1, icmp peak = 2 (sum = 5),
	// but all-protocol peak must remain 3.
	if got := c.peakFlowCount.Load(); got != 3 {
		t.Fatalf("peakFlowCount = %d, want 3 (not sum of protocol peaks)", got)
	}
	c.tcp.unindexed()
	c.icmp.unindexed()
	c.icmp.unindexed()
	if got := c.flowCount.Load(); got != 0 {
		t.Fatalf("flowCount after unindex = %d, want 0", got)
	}

	// Nil protocol counters (standalone buffer outside a nat) are no-ops.
	var nilProto *natProtocolFlowCounters
	nilProto.indexed()
	nilProto.unindexed()
	nilProto.flowLimitEvicted()
	nilProto.flowQueueFullDropped()
}

func TestNatFlowStatsEvictionAndQueueFullDrop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Test UdpBuffer flowCounters directly for eviction + full queue drop.
	var counters natFlowCounters
	counters.init()

	settings := DefaultUdpBufferSettings()
	settings.Log = NewNoopLogger()
	settings.SharedSocketLifecycle = false
	settings.SequenceBufferSize = 1
	settings.UserLimit = 1
	settings.IdleTimeout = 5 * time.Second
	settings.WriteTimeout = 5 * time.Second
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(_ context.Context, _ string, _ string) (net.Conn, error) {
			local, _ := net.Pipe()
			return local, nil
		},
	}

	buf := NewUdp4Buffer(ctx, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {}, settings, nil)
	buf.flowCounters = &counters.udp

	src := TransferPath{SourceId: NewId()}
	srcIP := net.IPv4(192, 0, 2, 1).To4()
	dstIP := net.IPv4(198, 51, 100, 1).To4()

	// Helper to build a minimal UDP/IPv4 packet from the pool.
	makeUdp := func(dstPort uint16) ([]byte, *parsedUdp) {
		pkt := MessagePoolGet(40)
		pkt[0] = 0x45
		pkt[8] = 64
		pkt[9] = byte(ipProtocolNumberUdp)
		copy(pkt[12:16], srcIP)
		copy(pkt[16:20], dstIP)
		return pkt, &parsedUdp{
			sourceIp:        srcIP,
			sourcePort:      40000,
			destinationIp:   dstIP,
			destinationPort: UDPPort(dstPort),
			payload:         []byte("hi"),
			ttl:             64,
		}
	}

	// Open flow 1 (blocks on net.Pipe write once dequeued, then queue fills).
	pkt1, u1 := makeUdp(5001)
	ok, err := buf.send(src, 0, u1, 0, pkt1)
	if !ok || err != nil {
		t.Fatalf("first send failed: ok=%v err=%v", ok, err)
	}
	if got := counters.udp.flowCount.Load(); got != 1 {
		t.Fatalf("udp flowCount = %d, want 1", got)
	}

	// Fill flow 1's send queue (size 1) and trigger a full drop with timeout 0.
	dropped := false
	for i := 0; i < 64; i++ {
		p, u := makeUdp(5001)
		accepted, sendErr := buf.send(src, 0, u, 0, p)
		if sendErr != nil {
			t.Fatalf("unexpected err: %v", sendErr)
		}
		if !accepted {
			dropped = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !dropped {
		t.Fatalf("expected at least one full-queue drop")
	}
	if got := counters.flowQueueFullDropCount.Load(); got == 0 {
		t.Fatalf("FlowQueueFullDropCount = 0, want > 0")
	}

	// Open two more distinct flows to trigger UserLimit=1 eviction.
	pkt2, u2 := makeUdp(5002)
	_, _ = buf.send(src, 0, u2, 0, pkt2)
	pkt3, u3 := makeUdp(5003)
	_, _ = buf.send(src, 0, u3, 0, pkt3)

	if got := counters.udp.flowLimitEvictionCount.Load(); got == 0 {
		t.Fatalf("UdpFlowLimitEvictionCount = 0, want > 0")
	}
	// The old flow leaves before the new one is admitted, so the peak never
	// passes the limit of one.
	if got := counters.udp.peakFlowCount.Load(); got != 1 {
		t.Fatalf("UdpPeakFlowCount = %d, want 1", got)
	}
}
