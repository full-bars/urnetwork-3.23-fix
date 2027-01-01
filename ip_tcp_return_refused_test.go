package connect

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// An origin that answers with a fixed number of numbered segments, then holds
// the connection open, or with eof set ends it.
type returnRefusedConn struct {
	net.Conn

	stateLock sync.Mutex
	next      int
	count     int
	eof       bool

	closeOnce sync.Once
	closed    chan struct{}
}

const returnRefusedSegmentByteCount = 512

func (self *returnRefusedConn) Read(b []byte) (int, error) {
	self.stateLock.Lock()
	i := self.next
	if i < self.count {
		self.next++
	}
	self.stateLock.Unlock()
	if i < self.count {
		for j := range returnRefusedSegmentByteCount {
			b[j] = byte(i)
		}
		return returnRefusedSegmentByteCount, nil
	}
	if self.eof {
		return 0, io.EOF
	}
	<-self.closed
	return 0, net.ErrClosed
}

func (self *returnRefusedConn) Write(b []byte) (int, error) { return len(b), nil }
func (self *returnRefusedConn) Close() error {
	self.closeOnce.Do(func() { close(self.closed) })
	return nil
}
func (self *returnRefusedConn) SetReadDeadline(time.Time) error  { return nil }
func (self *returnRefusedConn) SetWriteDeadline(time.Time) error { return nil }

type returnRefusedFixture struct {
	client      *Client
	provider    *RemoteUserNatProvider
	destination Id
	seq         *TcpSequence
	conn        *returnRefusedConn
	done        chan struct{}
}

// A real TCP flow that returns through a real provider to a client that has no
// transport yet, so the provider's send queue fills and refuses.
func newReturnRefusedFixture(t *testing.T, ctx context.Context, eof bool) *returnRefusedFixture {
	clientSettings := DefaultClientSettings()
	clientSettings.EncryptionSettings.Mode = EncryptionModeOff
	clientSettings.SendBufferSettings.SequenceBufferSize = 1
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), clientSettings)
	destination := NewId()
	client.ContractManager().AddNoContractPeer(destination)

	// not registered with the process-wide dead client sweeper, whose
	// goroutine would outlive the bubble
	provider := &RemoteUserNatProvider{
		client:   client,
		settings: DefaultRemoteUserNatProviderSettings(),
	}
	f := &returnRefusedFixture{
		client:      client,
		provider:    provider,
		destination: destination,
	}
	f.start(t, ctx, 40000, eof)
	return f
}

// Runs one more flow of the client and sends its SYN.
func (self *returnRefusedFixture) start(t *testing.T, ctx context.Context, sourcePort int, eof bool) {
	conn := &returnRefusedConn{count: 16, eof: eof, closed: make(chan struct{})}
	settings := DefaultTcpBufferSettings()
	settings.Log = NewNoopLogger()
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return conn, nil },
	}
	seq := NewTcpSequence(ctx, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {},
		SourceId(self.destination), protocol.ProvideMode_Network, 4,
		net.IPv4(203, 0, 113, 1).To4(), TCPPort(sourcePort), net.IPv4(203, 0, 113, 2).To4(), TCPPort(443), settings)
	seq.receiveTransferCallback = self.provider.receiveTransfer

	done := make(chan struct{})
	self.seq, self.conn, self.done = seq, conn, done
	go func() {
		defer close(done)
		seq.Run()
	}()
	syn := &parsedTcp{syn: true, enableWindowScale: true, windowScale: 7, windowSize: 65535}
	if ok, err := seq.send(&TcpSendItem{tcp: syn, ipPacket: MessagePoolGet(64)}, -1); !ok || err != nil {
		t.Fatalf("send: %v %v", ok, err)
	}
}

// Gives the client a transport and reports which of the origin's segments reach
// it, and whether the FIN did.
func (self *returnRefusedFixture) deliver(ctx context.Context) (segments map[byte]bool, fin bool) {
	route := make(chan []byte)
	self.client.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{route})

	segments = map[byte]bool{}
	end := time.After(time.Minute)
	for {
		select {
		case <-end:
			return
		case <-ctx.Done():
			return
		case transferFrameBytes := <-route:
			for _, packet := range returnRefusedPackets(transferFrameBytes) {
				ihl := int(packet[0]&0x0f) * 4
				if packet[ihl+13]&0x01 != 0 {
					fin = true
				}
				if payload := packet[ihl+int(packet[ihl+12]>>4)*4:]; 0 < len(payload) {
					segments[payload[0]] = true
				}
			}
		}
	}
}

// The returned IP packets of one transfer frame.
func returnRefusedPackets(transferFrameBytes []byte) (packets [][]byte) {
	var transferFrame protocol.TransferFrame
	if err := ProtoUnmarshal(transferFrameBytes, &transferFrame); err != nil {
		return
	}
	pack := transferFrame.GetPack()
	if pack == nil {
		pack = &protocol.Pack{}
		if err := ProtoUnmarshal(transferFrame.GetFrame().GetMessageBytes(), pack); err != nil {
			return
		}
	}
	for _, frame := range pack.GetFrames() {
		if frame.GetMessageType() != protocol.MessageType_IpIpPacketFromProvider {
			continue
		}
		if message, err := FromFrame(frame); err == nil {
			packets = append(packets, message.(*protocol.IpPacketFromProvider).IpPacket.PacketBytes)
		}
	}
	return
}

func (self *returnRefusedFixture) close() {
	self.seq.Cancel()
	self.conn.Close()
	<-self.done
}

// A return the send queue refuses after the write timeout must be offered again:
// the nat's TCP never resends, so one lost segment stalls the download.
func TestTcpReturnRefusedIsRetried(t *testing.T) {
	for name, eof := range map[string]bool{"open": false, "origin closed": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				f := newReturnRefusedFixture(t, ctx, eof)
				defer f.client.Cancel()
				defer f.close()

				// past two write timeouts with nothing taking the returns
				time.Sleep(2*f.provider.settings.WriteTimeout + 5*time.Second)

				segments, fin := f.deliver(ctx)
				for i := range f.conn.count {
					if !segments[byte(i)] {
						t.Errorf("segment %d of %d lost", i, f.conn.count)
					}
				}
				if fin != eof {
					t.Errorf("fin = %v, want %v", fin, eof)
				}
			})
		})
	}
}

// The SYN+ACK is also sent once by this TCP: a refused one leaves the source's
// connect to time out, because the nat drops its repeated SYN.
func TestTcpReturnRefusedSynAckIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f := newReturnRefusedFixture(t, ctx, false)
		defer f.client.Cancel()
		first := *f
		defer first.close()
		synctest.Wait()

		// the second flow of the client finds the send queue full
		f.start(t, ctx, 40001, false)
		defer f.close()
		time.Sleep(2*f.provider.settings.WriteTimeout + 5*time.Second)

		route := make(chan []byte)
		f.client.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{route})
		synAckPorts := map[int]bool{}
		for end := time.After(time.Minute); len(synAckPorts) < 2; {
			select {
			case <-end:
				t.Fatalf("syn+ack seen for source ports %v", synAckPorts)
			case transferFrameBytes := <-route:
				for _, packet := range returnRefusedPackets(transferFrameBytes) {
					ihl := int(packet[0]&0x0f) * 4
					if packet[ihl+13]&0x02 != 0 {
						synAckPorts[int(binary.BigEndian.Uint16(packet[ihl+2:]))] = true
					}
				}
			}
		}
	})
}

// A client that takes nothing and sends nothing must not hold a flow: its idle
// timeout ends the flow and with it the retries, also once the origin closed.
// synctest fails the test when a goroutine of the flow remains.
func TestTcpReturnRetryEndsWithFlow(t *testing.T) {
	cases := map[string]struct {
		eof bool
		end func(f *returnRefusedFixture)
	}{
		"idle": {end: func(f *returnRefusedFixture) {
			time.Sleep(f.seq.tcpBufferSettings.IdleTimeout)
		}},
		"idle after origin closed": {eof: true, end: func(f *returnRefusedFixture) {
			time.Sleep(f.seq.tcpBufferSettings.IdleTimeout)
		}},
		"canceled": {end: func(f *returnRefusedFixture) {
			f.seq.Cancel()
		}},
		"client closed": {end: func(f *returnRefusedFixture) {
			f.client.Cancel()
			f.seq.Cancel()
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				f := newReturnRefusedFixture(t, ctx, c.eof)
				defer f.client.Cancel()
				defer f.close()
				time.Sleep(f.provider.settings.WriteTimeout + 5*time.Second)

				c.end(f)
				select {
				case <-f.done:
				case <-time.After(5 * time.Minute):
					t.Fatal("the flow did not end")
				}
				// the sender drains what it holds, one refused send each
				time.Sleep(time.Duration(f.conn.count+2) * f.provider.settings.WriteTimeout)
				synctest.Wait()
			})
		})
	}
}
