package connect

import (
	"context"
	"encoding/binary"
	"errors"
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
	// set before Run: the error after the segments, and the error of a write
	readErr  error
	writeErr error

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
	if self.readErr != nil {
		return 0, self.readErr
	}
	if self.eof {
		return 0, io.EOF
	}
	<-self.closed
	return 0, net.ErrClosed
}

func (self *returnRefusedConn) Write(b []byte) (int, error) {
	if self.writeErr != nil {
		return 0, self.writeErr
	}
	return len(b), nil
}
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

	stateLock sync.Mutex
	// when a return of any flow last came back from the provider
	lastReturnTime time.Time
	// configures the next flow's origin before it runs
	origin     func(*returnRefusedConn)
	zeroBuffer bool
	bufferSize int
}

// A real TCP flow that returns through a real provider to a client that has no
// transport yet, so the provider's send queue fills and refuses.
func newReturnRefusedFixture(t *testing.T, ctx context.Context, eof bool, origin ...func(*returnRefusedConn)) *returnRefusedFixture {
	clientSettings := DefaultClientSettings()
	clientSettings.EncryptionSettings.Mode = EncryptionModeOff
	clientSettings.SendBufferSettings.SequenceBufferSize = 1
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), clientSettings)
	destination := NewId()
	client.ContractManager().AddNoContractPeer(destination)

	// not registered with the process-wide dead client sweeper, whose
	// goroutine would outlive the bubble
	provider := newReturnRefusedProvider(client)
	f := &returnRefusedFixture{
		client:      client,
		provider:    provider,
		destination: destination,
	}
	for _, o := range origin {
		f.origin = o
	}
	f.start(t, ctx, 40000, eof)
	return f
}

func newReturnRefusedProvider(client *Client) *RemoteUserNatProvider {
	provider := &RemoteUserNatProvider{
		client:            client,
		settings:          DefaultRemoteUserNatProviderSettings(),
		clientUnsub:       func() {},
		localUserNatUnsub: func() {},
	}
	provider.returnCtx, provider.returnCancel = context.WithCancel(client.Ctx())
	return provider
}

// Runs one more flow of the client and sends its SYN.
func (self *returnRefusedFixture) start(t *testing.T, ctx context.Context, sourcePort int, eof bool) {
	conn := &returnRefusedConn{count: 16, eof: eof, closed: make(chan struct{})}
	if self.origin != nil {
		self.origin(conn)
	}
	settings := DefaultTcpBufferSettings()
	if self.zeroBuffer {
		settings.SequenceBufferSize = 0
	} else if self.bufferSize > 0 {
		settings.SequenceBufferSize = self.bufferSize
	}
	settings.Log = NewNoopLogger()
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return conn, nil },
	}
	seq := NewTcpSequence(ctx, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {},
		SourceId(self.destination), protocol.ProvideMode_Network, 4,
		net.IPv4(203, 0, 113, 1).To4(), TCPPort(sourcePort), net.IPv4(203, 0, 113, 2).To4(), TCPPort(443), settings)
	seq.receiveTransferCallback = func(retryCtx context.Context, source TransferPath, transferKey TransferKey, provideMode protocol.ProvideMode, ipPath *IpPath, packet []byte) {
		self.provider.receiveTransfer(retryCtx, source, transferKey, provideMode, ipPath, packet)
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.lastReturnTime = time.Now()
	}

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

// Sends one packet of the source, which follows its SYN.
func (self *returnRefusedFixture) sendSource(t *testing.T, tcp *parsedTcp) {
	tcp.seq, tcp.ack, tcp.windowSize = 1, true, 65535
	if ok, err := self.seq.send(&TcpSendItem{tcp: tcp, ipPacket: MessagePoolGet(64)}, -1); !ok || err != nil {
		t.Fatalf("send: %v %v", ok, err)
	}
}

// Gives the client a transport and reports which of the origin's segments reach
// it, and whether a FIN and a reset did.
func (self *returnRefusedFixture) deliver(ctx context.Context) (segments map[byte]bool, fin bool, rst bool) {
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
				if packet[ihl+13]&0x04 != 0 {
					rst = true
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
	cases := map[string]struct {
		eof     bool
		readErr error
	}{
		"open":          {},
		"origin closed": {eof: true},
		"origin reset":  {readErr: errors.New("connection reset by peer")},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				f := newReturnRefusedFixture(t, ctx, c.eof, func(conn *returnRefusedConn) {
					conn.readErr = c.readErr
				})
				defer f.client.Cancel()
				defer f.close()

				// past two write timeouts with nothing taking the returns
				time.Sleep(2*f.provider.settings.WriteTimeout + 5*time.Second)

				segments, fin, rst := f.deliver(ctx)
				for i := range f.conn.count {
					if !segments[byte(i)] {
						t.Errorf("segment %d of %d lost", i, f.conn.count)
					}
				}
				if fin != c.eof {
					t.Errorf("fin = %v, want %v", fin, c.eof)
				}
				if rst != (c.readErr != nil) {
					t.Errorf("rst = %v, want %v", rst, c.readErr != nil)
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
		firstSeq, firstConn, firstDone := f.seq, f.conn, f.done
		defer func() {
			firstSeq.Cancel()
			firstConn.Close()
			<-firstDone
		}()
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
// What a flow still holds when it ends must not cost a write timeout a packet.
func TestTcpReturnRetryEndsWithFlow(t *testing.T) {
	cases := map[string]struct {
		eof bool
		end func(t *testing.T, f *returnRefusedFixture)
	}{
		"idle": {end: func(t *testing.T, f *returnRefusedFixture) {
			time.Sleep(f.seq.tcpBufferSettings.IdleTimeout)
		}},
		"idle after origin closed": {eof: true, end: func(t *testing.T, f *returnRefusedFixture) {
			time.Sleep(f.seq.tcpBufferSettings.IdleTimeout)
		}},
		"canceled": {end: func(t *testing.T, f *returnRefusedFixture) {
			f.seq.Cancel()
		}},
		"client closed": {end: func(t *testing.T, f *returnRefusedFixture) {
			f.client.Cancel()
			f.seq.Cancel()
		}},
		"source fin": {end: func(t *testing.T, f *returnRefusedFixture) {
			f.sendSource(t, &parsedTcp{fin: true})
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

				c.end(t, f)
				select {
				case <-f.done:
				case <-time.After(5 * time.Minute):
					t.Fatal("the flow did not end")
				}
				endTime := time.Now()
				time.Sleep(time.Duration(f.conn.count+4) * f.provider.settings.WriteTimeout)
				synctest.Wait()

				f.stateLock.Lock()
				defer f.stateLock.Unlock()
				if held := f.lastReturnTime.Sub(endTime); 2*f.provider.settings.WriteTimeout < held {
					t.Errorf("returns ran %s past the end of the flow", held)
				}
			})
		})
	}
}

// A flow ended from outside sends no reset, as upstream: the source is gone or
// was reset already, and a send would only hold the flow's packets.
func TestTcpReturnCanceledFlowSendsNoReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f := newReturnRefusedFixture(t, ctx, false)
		defer f.client.Cancel()
		defer f.close()
		go func() {
			time.Sleep(time.Second)
			f.seq.Cancel()
		}()

		if _, _, rst := f.deliver(ctx); rst {
			t.Error("a canceled flow sent a reset")
		}
	})
}

// A flow that its upload side ends still owes the source a reset, after what the
// origin had already sent. The nat drops later packets of a gone flow without
// an answer.
func TestTcpReturnUploadEndSendsReset(t *testing.T) {
	cases := map[string]struct {
		writeErr error
		tcp      parsedTcp
	}{
		"source fin":   {tcp: parsedTcp{fin: true}},
		"origin write": {writeErr: errors.New("broken pipe"), tcp: parsedTcp{payload: []byte("x")}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				f := newReturnRefusedFixture(t, ctx, false, func(conn *returnRefusedConn) {
					conn.writeErr = c.writeErr
				})
				defer f.client.Cancel()
				defer f.close()
				// the returns are queued behind a full send queue
				synctest.Wait()
				tcp := c.tcp
				f.sendSource(t, &tcp)
				synctest.Wait()

				segments, _, rst := f.deliver(ctx)
				if !rst {
					t.Error("no reset")
				}
				// the packet that was being retried when the flow ended is lost
				if len(segments) < f.conn.count-1 {
					t.Errorf("%d of %d segments", len(segments), f.conn.count)
				}
			})
		})
	}
}

// Close ends the retries, also when the pacing floor has already passed, which
// is the case after an attempt that blocked for its write timeout.
func TestTcpReturnRetryEndsWithProviderClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), DefaultClientSettings())
		defer client.Cancel()

		// the two ready channels of the old loop were picked at random
		for range 64 {
			provider := newReturnRefusedProvider(client)
			attempts := 0
			send := func() bool {
				attempts++
				time.Sleep(provider.settings.WriteTimeout)
				provider.Close()
				return false
			}
			if provider.retryReturnSend(ctx, send) || attempts != 1 {
				t.Fatalf("close during an attempt: %d attempts", attempts)
			}
			// a callback that was already dispatched as Close ran
			if provider.retryReturnSend(ctx, send) || provider.retryReturnSend(nil, send) || attempts != 1 {
				t.Fatalf("after close: %d attempts", attempts)
			}
		}
	})
}
