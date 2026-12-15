// A packet whose new flow fails to open is dropped after one open: the send
// that opened the flow never opens a second one for the same packet. The
// dialers and egress backends are synthetic, and no socket connects.
package connect

import (
	"context"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// waitForUdpSequencesToExit polls the flow table until every failed flow's
// goroutine has closed and removed itself, so each dial has been counted.
func waitForUdpSequencesToExit(t *testing.T, buffer *Udp4Buffer) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		buffer.mutex.Lock()
		remaining := len(buffer.sequences)
		buffer.mutex.Unlock()
		if remaining == 0 {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("%d udp flows still open, want every failed flow exited", remaining)
		}
		time.Sleep(time.Millisecond)
	}
}

// waitForIcmpSequencesToExit is the icmp counterpart of the udp helper.
func waitForIcmpSequencesToExit(t *testing.T, buffer *Icmp4Buffer) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		buffer.mutex.Lock()
		remaining := len(buffer.sequences)
		buffer.mutex.Unlock()
		if remaining == 0 {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("%d icmp flows still open, want every failed flow exited", remaining)
		}
		time.Sleep(time.Millisecond)
	}
}

// A datagram whose new flow fails to open dials its destination once, and its
// source gets one dial-failure signal where the lifecycle emits one. The hook
// hands the datagram over only once the flow has closed, the order in which
// the send opened a second flow for the same datagram. The per-flow lifecycle
// dials on the flow's worker, so a send met that order when it lost the race
// to the failed dial; the shared lifecycle dials inline, so every failed open
// met it. Without a readiness poller the shared settings run the per-flow
// lifecycle.
func TestUdpDatagramWhoseFlowFailsToOpenDialsOnce(t *testing.T) {
	for _, shared := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		settings := DefaultUdpBufferSettings()
		settings.SequenceBufferSize = 1
		settings.Log = NewNoopLogger()
		if shared {
			settings.SocketReadShardCount = 1
			settings.SharedSocketLifecycle = true
		}
		var dialCount atomic.Int64
		settings.DialContextSettings = &DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) {
			dialCount.Add(1)
			return nil, syscall.ENETUNREACH
		}}
		settings.beforeSequenceSendForTest = func(sequence *UdpSequence) {
			<-sequence.ctx.Done()
		}
		var signalCount atomic.Int64
		buffer := NewUdp4Buffer(ctx, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {
			signalCount.Add(1)
		}, settings, nil)
		packet := MessagePoolGet(32)
		udp := &parsedUdp{
			sourceIp:        net.IPv4(192, 0, 2, 2).To4(),
			destinationIp:   net.IPv4(203, 0, 113, 89).To4(),
			ttl:             64,
			sourcePort:      UDPPort(42000),
			destinationPort: UDPPort(443),
			payload:         packet[:2],
		}
		buffer.send(SourceId(NewId()), protocol.ProvideMode_Public, udp, 0, packet)
		sharedLifecycle := buffer.socketReadPoller != nil && settings.SharedSocketLifecycle
		if !sharedLifecycle {
			// each flow the datagram opened has failed its dial and exited
			waitForUdpSequencesToExit(t, buffer)
		}
		lifecycle := "per-flow"
		if sharedLifecycle {
			lifecycle = "shared"
		}
		// the shared lifecycle dials inline and closes without the per-flow
		// Run's dial-failure signal, so only the per-flow path signals
		wantSignalCount := int64(1)
		if sharedLifecycle {
			wantSignalCount = 0
		}
		if dialCount.Load() != 1 || signalCount.Load() != wantSignalCount {
			t.Errorf("%s lifecycle: %d dials and %d dial-failure signals, want 1 dial and %d signals",
				lifecycle, dialCount.Load(), signalCount.Load(), wantSignalCount)
		}
		cancel()
		if buffer.socketReadPoller != nil {
			buffer.socketReadPoller.waitForLifecycle()
		}
	}
}

// An echo whose new flow fails to open its egress opens it once and leaves
// no flow indexes behind. The hook hands the echo over only once the flow has
// closed, the order in which the send opened a second flow, and a second
// egress, for the same echo.
func TestIcmpEchoWhoseFlowFailsToOpenOpensOneEgress(t *testing.T) {
	resetIcmpGate(t)
	ctx, cancel := context.WithCancel(t.Context())
	settings := DefaultIcmpBufferSettingsWithBufferSize(1)
	settings.Log = NewNoopLogger()
	var egressCount atomic.Int64
	previousFactory := setIcmpEgressFactory(func(context.Context, int, net.IP, *IcmpBufferSettings) (icmpEgress, error) {
		egressCount.Add(1)
		return nil, syscall.ENETUNREACH
	})
	t.Cleanup(func() { setIcmpEgressFactory(previousFactory) })
	settings.beforeSequenceSendForTest = func(sequence *IcmpSequence) {
		<-sequence.ctx.Done()
	}
	buffer := NewIcmp4Buffer(ctx, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {}, settings)
	packet := MessagePoolGet(32)
	icmp := &parsedIcmp{
		sourceIp:       net.IPv4(192, 0, 2, 2).To4(),
		destinationIp:  net.IPv4(203, 0, 113, 89).To4(),
		echoRequest:    true,
		identifier:     42000,
		sequenceNumber: 1,
		ttl:            64,
		payload:        packet[:4],
	}
	success, err := buffer.send(SourceId(NewId()), protocol.ProvideMode_Public, icmp, 0, packet)
	if success || err == nil {
		t.Errorf("failed egress: success=%t err=%v, want failure", success, err)
	}
	// each flow the echo opened has failed to open its egress and exited
	waitForIcmpSequencesToExit(t, buffer)
	if egressCount.Load() != 1 {
		t.Errorf("%d egress opens, want 1", egressCount.Load())
	}
	buffer.mutex.Lock()
	sourceFlows := len(buffer.sourceSequences)
	buffer.mutex.Unlock()
	if sourceFlows != 0 {
		t.Errorf("source indexes=%d, want 0", sourceFlows)
	}
	cancel()
}

// waitForUdpFlowStateEmpty polls until every failed flow has released its
// buffer indexes, source session and active connection count.
func waitForUdpFlowStateEmpty(t *testing.T, buffer *Udp4Buffer, wantActive int64, wantClients int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		buffer.mutex.Lock()
		flows := len(buffer.sequences)
		sourceFlows := len(buffer.sourceSequences)
		buffer.mutex.Unlock()
		clients := int64(0)
		if buffer.bw != nil {
			clients = buffer.bw.Clients.Load()
		}
		sessions := 0
		if buffer.bw != nil {
			buffer.bw.mu.Lock()
			sessions = len(buffer.bw.sessions)
			buffer.bw.mu.Unlock()
		}
		if flows == 0 && sourceFlows == 0 &&
			ActiveConnectionCount() == wantActive &&
			clients == wantClients && sessions == 0 {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("failed flows retained state: flows=%d sourceFlows=%d active=%d wantActive=%d clients=%d wantClients=%d sessions=%d",
				flows, sourceFlows, ActiveConnectionCount(), wantActive, clients, wantClients, sessions)
		}
		time.Sleep(time.Millisecond)
	}
}

// A failed open release both buffer indexes, the source session and the
// active connection count for distinct tuples, in both lifecycles.
func TestFailedUdpFlowDoesNotRetainState(t *testing.T) {
	for _, shared := range []bool{false, true} {
		name := "per-flow"
		if shared {
			name = "shared"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			settings := DefaultUdpBufferSettings()
			settings.SequenceBufferSize = 1
			settings.Log = NewNoopLogger()
			if shared {
				settings.SocketReadShardCount = 1
				settings.SharedSocketLifecycle = true
			}
			settings.DialContextSettings = &DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) {
				return nil, syscall.ENETUNREACH
			}}
			settings.beforeSequenceSendForTest = func(sequence *UdpSequence) {
				<-sequence.ctx.Done()
			}
			bw := &ProxyBandwidth{}
			buffer := NewUdp4Buffer(ctx, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {}, settings, bw)
			t.Cleanup(func() {
				cancel()
				if buffer.socketReadPoller != nil {
					buffer.socketReadPoller.waitForLifecycle()
				}
			})
			baseline := ActiveConnectionCount()
			source := SourceId(NewId())
			for i := range 2 {
				packet := MessagePoolGet(32)
				udp := &parsedUdp{
					sourceIp:        net.IPv4(192, 0, 2, 2).To4(),
					destinationIp:   net.IPv4(203, 0, 113, byte(89+i)).To4(),
					ttl:             64,
					sourcePort:      UDPPort(42000 + i),
					destinationPort: UDPPort(443 + i),
					payload:         packet[:2],
				}
				success, err := buffer.send(source, protocol.ProvideMode_Public, udp, 0, packet)
				if success || err == nil {
					t.Fatalf("failed open %d: success=%t err=%v, want failure", i, success, err)
				}
				if shared && buffer.socketReadPoller == nil {
					t.Skip("socket readiness poller unavailable on this platform")
				}
			}
			waitForUdpFlowStateEmpty(t, buffer, baseline, 0)
		})
	}
}

// A closed flow left in the shared index is replaced on the next packet, and
// when the replacement fails to open it leaves no indexes, source session or
// active connection count behind.
func TestFailedSharedReplacementOpenDoesNotRetainState(t *testing.T) {
	echoPort := startUdpSocketReadTestEcho(t)
	ctx, cancel := context.WithCancel(t.Context())
	settings := DefaultUdpBufferSettings()
	settings.SequenceBufferSize = 1
	settings.Log = NewNoopLogger()
	settings.SocketReadShardCount = 1
	settings.SharedSocketLifecycle = true
	var failDial atomic.Bool
	var dialCount atomic.Int64
	settings.DialContextSettings = &DialContextSettings{DialContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
		dialCount.Add(1)
		if failDial.Load() {
			return nil, syscall.ENETUNREACH
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}
	bw := &ProxyBandwidth{}
	buffer := NewUdp4Buffer(ctx, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {}, settings, bw)
	t.Cleanup(func() {
		cancel()
		buffer.mutex.Lock()
		for bufferId, sequence := range buffer.sequences {
			sequence.Close()
			delete(buffer.sequences, bufferId)
		}
		for source := range buffer.sourceSequences {
			delete(buffer.sourceSequences, source)
		}
		buffer.mutex.Unlock()
		if buffer.socketReadPoller != nil {
			buffer.socketReadPoller.waitForLifecycle()
		}
	})
	baseline := ActiveConnectionCount()
	source := SourceId(NewId())
	destinationIp := net.IPv4(127, 0, 0, 1).To4()
	destinationPort := UDPPort(echoPort)
	send := func(marker byte) (bool, error) {
		packet := MessagePoolGet(32)
		packet[0] = marker
		udp := &parsedUdp{
			sourceIp:        net.IPv4(192, 0, 2, 2).To4(),
			destinationIp:   destinationIp,
			ttl:             64,
			sourcePort:      UDPPort(42000),
			destinationPort: destinationPort,
			payload:         packet[:1],
		}
		return buffer.send(source, protocol.ProvideMode_Public, udp, 0, packet)
	}
	success, err := send(0x33)
	if err != nil || !success {
		t.Fatalf("initial send: success=%t err=%v, want success", success, err)
	}
	if buffer.socketReadPoller == nil {
		t.Skip("socket readiness poller unavailable on this platform")
	}
	// close the flow directly, as a readiness read error does, leaving its
	// entry in the shared index
	buffer.mutex.Lock()
	var stale *UdpSequence
	for _, sequence := range buffer.sequences {
		stale = sequence
	}
	buffer.mutex.Unlock()
	if stale == nil {
		t.Fatal("initial flow is not indexed")
	}
	stale.Close()
	failDial.Store(true)
	success, err = send(0x44)
	if success || err == nil {
		t.Fatalf("replacement open: success=%t err=%v, want failure", success, err)
	}
	waitForUdpFlowStateEmpty(t, buffer, baseline, 0)
	if dialCount.Load() != 2 {
		t.Fatalf("dials=%d, want 2", dialCount.Load())
	}
}

// After a failed open releases its state, a later packet on the same tuple
// opens a fresh flow and carries data in both lifecycles.
func TestFailedUdpFlowLaterRetrySucceeds(t *testing.T) {
	for _, shared := range []bool{false, true} {
		name := "per-flow"
		if shared {
			name = "shared"
		}
		t.Run(name, func(t *testing.T) {
			echoPort := startUdpSocketReadTestEcho(t)
			ctx, cancel := context.WithCancel(t.Context())
			settings := DefaultUdpBufferSettings()
			settings.SequenceBufferSize = 1
			settings.Log = NewNoopLogger()
			if shared {
				settings.SocketReadShardCount = 1
				settings.SharedSocketLifecycle = true
			}
			var dialCount atomic.Int64
			settings.DialContextSettings = &DialContextSettings{DialContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
				if dialCount.Add(1) == 1 {
					return nil, syscall.ENETUNREACH
				}
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			}}
			var hookedOnce atomic.Bool
			settings.beforeSequenceSendForTest = func(sequence *UdpSequence) {
				if hookedOnce.CompareAndSwap(false, true) {
					<-sequence.ctx.Done()
				}
			}
			responses := make(chan byte, 4)
			buffer := NewUdp4Buffer(ctx, func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
				if len(packet) == Ipv4HeaderSizeWithoutExtensions+UdpHeaderSize+1 &&
					packet[9] == byte(ipProtocolNumberUdp) {
					select {
					case responses <- packet[len(packet)-1]:
					default:
					}
				}
			}, settings, nil)
			t.Cleanup(func() {
				cancel()
				buffer.mutex.Lock()
				for bufferId, sequence := range buffer.sequences {
					sequence.Close()
					delete(buffer.sequences, bufferId)
				}
				for source := range buffer.sourceSequences {
					delete(buffer.sourceSequences, source)
				}
				buffer.mutex.Unlock()
				if buffer.socketReadPoller != nil {
					buffer.socketReadPoller.waitForLifecycle()
				}
			})
			baseline := ActiveConnectionCount()
			source := SourceId(NewId())
			destinationIp := net.IPv4(127, 0, 0, 1).To4()
			destinationPort := UDPPort(echoPort)
			send := func(marker byte) (bool, error) {
				packet := MessagePoolGet(32)
				packet[0] = marker
				udp := &parsedUdp{
					sourceIp:        net.IPv4(192, 0, 2, 2).To4(),
					destinationIp:   destinationIp,
					ttl:             64,
					sourcePort:      UDPPort(42000),
					destinationPort: destinationPort,
					payload:         packet[:1],
				}
				return buffer.send(source, protocol.ProvideMode_Public, udp, 0, packet)
			}
			success, err := send(0x11)
			if success || err == nil {
				t.Fatalf("failed open: success=%t err=%v, want failure", success, err)
			}
			if shared && buffer.socketReadPoller == nil {
				t.Skip("socket readiness poller unavailable on this platform")
			}
			waitForUdpFlowStateEmpty(t, buffer, baseline, 0)
			success, err = send(0x5a)
			if err != nil || !success {
				t.Fatalf("retry send: success=%t err=%v, want success", success, err)
			}
			select {
			case marker := <-responses:
				if marker != 0x5a {
					t.Fatalf("reply marker=%#x, want 0x5a", marker)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("retry reply timed out")
			}
			buffer.mutex.Lock()
			flows := len(buffer.sequences)
			buffer.mutex.Unlock()
			if flows != 1 {
				t.Fatalf("flows=%d, want 1", flows)
			}
			if dialCount.Load() != 2 {
				t.Fatalf("dials=%d, want 2", dialCount.Load())
			}
		})
	}
}
