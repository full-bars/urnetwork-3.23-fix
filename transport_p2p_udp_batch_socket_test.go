//go:build !js

// Covers the batch network on real sockets and inside a real peer connection.
// The upstream unit tests drive the queue with a fake writer, and this tree has
// no fast path that would exercise the platform writer.
package connect

import (
	"bytes"
	"context"
	"net"
	"net/netip"
	"runtime/pprof"
	"testing"
	"time"

	"github.com/pion/transport/v5/stdnet"
)

// The platform writer (sendmmsg on Linux) delivers a queued burst in order.
func TestP2pUdpBatchNetSendsABurstOnRealSockets(t *testing.T) {
	forEachIpVersion(t, func(t *testing.T, ipVersion int) {
		standardNet, err := stdnet.NewNet()
		if err != nil {
			t.Fatal(err)
		}
		receiver, err := net.ListenUDP(testUdpNetwork(ipVersion), testLoopbackUdpAddr(ipVersion))
		if err != nil {
			t.Fatal(err)
		}
		defer receiver.Close()
		batchNet := newP2pUdpBatchNet(standardNet, 16, 4, 1<<20)
		connection, err := batchNet.ListenUDP(testUdpNetwork(ipVersion), testLoopbackUdpAddr(ipVersion))
		if err != nil {
			t.Fatal(err)
		}
		defer connection.Close()
		destination := receiver.LocalAddr().(*net.UDPAddr).AddrPort()
		writer := connection.(interface {
			WriteToAddrPort([]byte, netip.AddrPort) (int, error)
		})
		const packetCount = 12
		for i := range packetCount {
			if _, err := writer.WriteToAddrPort([]byte{0x80, byte(i)}, destination); err != nil {
				t.Fatal(err)
			}
		}
		if err := receiver.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		packet := make([]byte, 32)
		for i := range packetCount {
			byteCount, _, err := receiver.ReadFromUDPAddrPort(packet)
			if err != nil {
				t.Fatalf("packet %d: %v", i, err)
			}
			if byteCount != 2 || packet[1] != byte(i) {
				t.Fatalf("packet %d arrived as %x", i, packet[:byteCount])
			}
		}
	})
}

// A connected socket from DialUDP, as TURN-S over UDP uses, writes control
// datagrams synchronously and a media burst through the queue, to its peer.
func TestP2pUdpBatchNetWritesOnAConnectedSocket(t *testing.T) {
	forEachIpVersion(t, func(t *testing.T, ipVersion int) {
		standardNet, err := stdnet.NewNet()
		if err != nil {
			t.Fatal(err)
		}
		receiver, err := net.ListenUDP(testUdpNetwork(ipVersion), testLoopbackUdpAddr(ipVersion))
		if err != nil {
			t.Fatal(err)
		}
		defer receiver.Close()
		batchNet := newP2pUdpBatchNet(standardNet, 16, 4, 1<<20)
		connection, err := batchNet.DialUDP(
			testUdpNetwork(ipVersion),
			nil,
			receiver.LocalAddr().(*net.UDPAddr),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer connection.Close()
		control := []byte{0x16, 0xfe, 0xfd, 1}
		if _, err := connection.Write(control); err != nil {
			t.Fatalf("control write: %v", err)
		}
		const packetCount = 12
		for i := range packetCount {
			if _, err := connection.Write([]byte{0x80, byte(i)}); err != nil {
				t.Fatalf("queued write %d: %v", i, err)
			}
		}
		if err := receiver.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		packet := make([]byte, 32)
		byteCount, _, err := receiver.ReadFromUDPAddrPort(packet)
		if err != nil {
			t.Fatalf("control packet: %v", err)
		}
		if !bytes.Equal(packet[:byteCount], control) {
			t.Fatalf("control packet arrived as %x", packet[:byteCount])
		}
		for i := range packetCount {
			byteCount, _, err := receiver.ReadFromUDPAddrPort(packet)
			if err != nil {
				t.Fatalf("packet %d: %v", i, err)
			}
			if byteCount != 2 || packet[1] != byte(i) {
				t.Fatalf("packet %d arrived as %x", i, packet[:byteCount])
			}
		}
		batchConnection, ok := connection.(*p2pUdpBatchConn)
		if !ok {
			t.Fatalf("connection = %T", connection)
		}
		select {
		case <-batchConnection.ctx.Done():
			t.Fatalf("the connected socket ended: %v", batchConnection.writeError)
		default:
		}
	})
}

// Batching is off by default, since only the fast path sends what it queues.
// The socket buffers stay sized either way.
func TestP2pUdpSocketNetSelection(t *testing.T) {
	standardNet, err := stdnet.NewNet()
	if err != nil {
		t.Fatal(err)
	}
	settings := DefaultWebRtcSettings()
	if _, ok := newP2pUdpSocketStack(standardNet, settings).(*p2pUdpSocketNet); !ok {
		t.Fatalf("default network = %T, want the buffer sizing one", newP2pUdpSocketStack(standardNet, settings))
	}
	settings.UdpSocketBufferByteCount = 0
	if selected := newP2pUdpSocketStack(standardNet, settings); selected != standardNet {
		t.Fatalf("network without buffers or batching = %T", selected)
	}
	settings.DatagramFastPathWriteQueueSize = 16
	settings.DatagramFastPathWriteBatchSize = 4
	if _, ok := newP2pUdpSocketStack(standardNet, settings).(*p2pUdpBatchNet); !ok {
		t.Fatalf("batching network = %T", newP2pUdpSocketStack(standardNet, settings))
	}
}

// A peer connection still connects and carries data with every ICE socket
// behind the batch network, and it does use that network.
func TestWebRtcRoundTripWithUdpBatching(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	settings := func() *WebRtcSettings {
		settings := DefaultWebRtcSettings()
		// loopback only, and no public STUN server: nothing leaves the host
		settings.UseLoopbackOnlyIceInterfaces = true
		settings.IceServerUrls = nil
		settings.IceServerPoolUrls = nil
		settings.DatagramFastPathWriteQueueSize = 16
		settings.DatagramFastPathWriteBatchSize = 4
		return settings
	}
	signalPipeA := newSignalPipe(nil)
	signalPipeB := newSignalPipe(nil)
	managerA := NewWebRtcManager(ctx, signalPipeA, settings())
	managerB := NewWebRtcManager(ctx, signalPipeB, settings())
	signalPipeA.signalReceiver = managerB
	signalPipeB.signalReceiver = managerA

	peerIdA := NewId()
	peerIdB := NewId()
	streamId := NewId()
	connA, err := managerA.NewP2pConnActive(ctx, NewTransferPath(peerIdA, peerIdB, streamId))
	if err != nil {
		t.Fatal(err)
	}
	defer connA.Close()
	connB, err := managerB.NewP2pConnPassive(ctx, NewTransferPath(peerIdB, peerIdA, streamId))
	if err != nil {
		t.Fatal(err)
	}
	defer connB.Close()

	received := make(chan string, 1)
	readErr := make(chan error, 1)
	go func() {
		buffer := make([]byte, 64)
		byteCount, err := connB.Read(buffer)
		if err != nil {
			readErr <- err
			return
		}
		received <- string(buffer[:byteCount])
	}()
	if _, err := connA.Write([]byte("batched")); err != nil {
		t.Fatal(err)
	}
	select {
	case message := <-received:
		if message != "batched" {
			t.Fatalf("received %q", message)
		}
	case err := <-readErr:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal("no message")
	}

	stacks := &bytes.Buffer{}
	if err := pprof.Lookup("goroutine").WriteTo(stacks, 2); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(stacks.Bytes(), []byte("(*p2pUdpBatchConn).run")) {
		t.Fatal("the connected peers have no batch socket worker")
	}
}
