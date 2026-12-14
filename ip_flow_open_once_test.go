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

// An echo whose new flow fails to open its egress opens it once. The hook
// hands the echo over only once the flow has closed, the order in which the
// send opened a second flow, and a second egress, for the same echo.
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
	buffer.send(SourceId(NewId()), protocol.ProvideMode_Public, icmp, 0, packet)
	// each flow the echo opened has failed to open its egress and exited
	waitForIcmpSequencesToExit(t, buffer)
	if egressCount.Load() != 1 {
		t.Errorf("%d egress opens, want 1", egressCount.Load())
	}
	cancel()
}
